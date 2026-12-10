package main

import (
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// monitor.go is the launcher's single hardware event listener. One poll loop
// watches every hotpluggable surface — SD cards, the 3.5mm jack, Bluetooth
// devices, HDMI and the lid — and dispatches transitions to main.go.
// Subsystems only expose state: cards/bluetooth do not decide what happens
// when something connects, and the audio route is owned by the audio domain.
// The notice wording each transition produces is part of this domain too.

// Controller describes one externally connected gamepad. Port is the libretro
// player port: external pads fill ports from 0 upward and displace the built-in
// handheld controls, which only supply port 0 when no pad is connected.
type Controller struct {
	Name     string
	Port     int
	Scheme   InputScheme
	Wireless bool
}

// MonitorEventKind identifies one hotplug transition.
type MonitorEventKind int

const (
	EventControllerConnected MonitorEventKind = iota
	EventControllerDisconnected
	EventLidClosed
	EventLidOpened
	EventSDCardMounted
	EventSDCardRemoved
	EventSDCardNeedsFormat
)

// MonitorEvent is one notification. Only the fields relevant to Kind are set.
type MonitorEvent struct {
	Kind MonitorEventKind

	Controller Controller
	// Device is the block device of an SD card transition.
	Device string
}

// Notice is the on-screen notice for the transition, false when the event has
// no toast of its own. Device wording lives here, with the device domain.
func (ev MonitorEvent) Notice() (NoticeOptions, bool) {
	switch ev.Kind {
	case EventControllerConnected:
		return NoticeOptions{
			Icon: IconBluetoothConnected, Tint: noticeNeutral, Title: "Controller Connected",
			Subtitle: fmt.Sprintf("%s · Player %d", ev.Controller.Name, ev.Controller.Port+1), Placement: noticeTopLeft,
		}, true
	case EventControllerDisconnected:
		return NoticeOptions{Icon: IconBluetoothOff, Tint: noticeNeutral, Title: "Controller Disconnected", Subtitle: ev.Controller.Name, Placement: noticeTopLeft}, true
	case EventSDCardMounted:
		return NoticeOptions{Icon: IconCheck, Title: "SD Card Mounted", Subtitle: ev.Device, Placement: noticeTopLeft}, true
	case EventSDCardRemoved:
		return NoticeOptions{Title: "SD Card Removed", Placement: noticeTopLeft}, true
	}
	return NoticeOptions{}, false
}

// MonitorState is a consistent snapshot of every external device decision.
type MonitorState struct {
	Headphones     bool
	BluetoothAudio bool
	LidClosed      bool
	Controllers    []Controller

	SDCard   dataCardState
	SDDevice string
}

// MonitorService polls the hotpluggable hardware and applies the resulting
// policy. Every subsystem that reacts to a device change consumes Events, and
// UI code reads State.
type MonitorService struct {
	video *Video
	input *InputService
	bt    BluetoothBackend
	cards *CardManager
	audio *Audio

	mu    sync.RWMutex
	state MonitorState
	// btAudioAddress is the sink address the PipeWire route should target.
	btAudioAddress string

	// cardPolling lets main suspend SD work while a game owns the cards.
	cardPolling atomic.Bool

	// Switch signals from evdev. -1 means "not reported", so the ALSA jack
	// probe supplies the initial value on boards whose jack is a mixer switch.
	lidSignal atomic.Int32
	hpSignal  atomic.Int32
	// jackUnsupported is set once to stop re-running amixer on boards whose
	// codec exposes no headphone jack control at all.
	jackUnsupported atomic.Bool

	events    chan MonitorEvent
	wake      chan struct{}
	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewMonitorService constructs the service and applies the initial audio
// route without emitting synthetic audio/HDMI events. The polling loop starts
// immediately. A card already mounted at boot still produces one SD event so
// the launcher can offer to restore its settings.
func NewMonitorService(audio *Audio, video *Video, input *InputService, bt BluetoothBackend, cards *CardManager) *MonitorService {
	s := &MonitorService{
		video:     video,
		input:     input,
		bt:        bt,
		cards:     cards,
		audio:     audio,
		events:    make(chan MonitorEvent, 32),
		wake:      make(chan struct{}, 1),
		stopCh:    make(chan struct{}),
		lidSignal: atomic.Int32{},
		hpSignal:  atomic.Int32{},
	}
	s.lidSignal.Store(-1)
	s.hpSignal.Store(-1)
	s.cardPolling.Store(true)

	if input != nil {
		input.SetSwitchHandler(s.onSwitch)
	}
	s.poll(false)

	if runtime.GOOS == "linux" {
		s.wg.Go(s.loop)
	}
	return s
}

// State returns a snapshot safe to read from the UI goroutine.
func (s *MonitorService) State() MonitorState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := s.state
	st.Controllers = append([]Controller(nil), s.state.Controllers...)
	return st
}

// Events returns the receive-only hotplug channel.
func (s *MonitorService) Events() <-chan MonitorEvent { return s.events }

// SetCardPolling enables or disables SD probing. Main turns it off while a game
// or splash owns the cards, matching the old launcher policy that cards never
// mount or unmount under a running game.
func (s *MonitorService) SetCardPolling(on bool) { s.cardPolling.Store(on) }

// Close stops the polling loop. Safe to call more than once.
func (s *MonitorService) Close() error {
	s.closeOnce.Do(func() { close(s.stopCh) })
	s.wg.Wait()
	return nil
}

// onSwitch receives lid and headphone-jack switches from the input listeners.
func (s *MonitorService) onSwitch(code uint16, value int32) {
	switch code {
	case swLid:
		s.lidSignal.Store(value)
	case swHeadphoneInsert:
		s.hpSignal.Store(value)
	default:
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// loop re-probes once a second, and immediately on a switch event.
func (s *MonitorService) loop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
		case <-s.wake:
		}
		s.poll(true)
	}
}

// poll takes a fresh snapshot and dispatches the differences. emit is false
// for the initial application at startup.
func (s *MonitorService) poll(emit bool) {
	if s.input != nil && runtime.GOOS == "linux" {
		s.input.Rescan()
	}
	if s.cards != nil && s.cardPolling.Load() {
		s.cards.ProbeAsync()
	}

	old := s.State()
	next := MonitorState{
		LidClosed:  s.lidClosed(),
		Headphones: s.headphones(),
	}
	if s.cards != nil {
		next.SDCard, next.SDDevice = s.cards.State()
	}
	if s.bt != nil {
		for _, d := range s.bt.State().Devices {
			if d.Connected && d.Kind == BTKindAudio && !next.BluetoothAudio {
				next.BluetoothAudio = true
				s.mu.Lock()
				s.btAudioAddress = d.Address
				s.mu.Unlock()
			}
		}
	}
	if s.input != nil {
		next.Controllers = s.input.ExternalControllers()
	}

	s.mu.Lock()
	s.state = next
	addr := s.btAudioAddress
	s.mu.Unlock()

	if s.audio != nil {
		s.audio.Route(next.Headphones, next.BluetoothAudio, addr, s.video.HDMI())
	}
	if !emit {
		// Surface a card present at boot: the launcher should still offer its
		// settings replica and show the library.
		switch next.SDCard {
		case dataCardMounted:
			s.emit(MonitorEvent{Kind: EventSDCardMounted, Device: next.SDDevice})
		case dataCardNeedsFormat:
			s.emit(MonitorEvent{Kind: EventSDCardNeedsFormat, Device: next.SDDevice})
		}
		return
	}

	if next.LidClosed != old.LidClosed {
		if next.LidClosed {
			s.emit(MonitorEvent{Kind: EventLidClosed})
		} else {
			s.emit(MonitorEvent{Kind: EventLidOpened})
		}
	}
	if next.SDCard != old.SDCard || next.SDDevice != old.SDDevice {
		switch next.SDCard {
		case dataCardMounted:
			s.emit(MonitorEvent{Kind: EventSDCardMounted, Device: next.SDDevice})
		case dataCardNeedsFormat:
			s.emit(MonitorEvent{Kind: EventSDCardNeedsFormat, Device: next.SDDevice})
		default:
			s.emit(MonitorEvent{Kind: EventSDCardRemoved, Device: old.SDDevice})
		}
	}
	for _, c := range next.Controllers {
		if !containsController(old.Controllers, c) {
			s.emit(MonitorEvent{Kind: EventControllerConnected, Controller: c})
		}
	}
	for _, c := range old.Controllers {
		if !containsController(next.Controllers, c) {
			s.emit(MonitorEvent{Kind: EventControllerDisconnected, Controller: c})
		}
	}
}

func (s *MonitorService) emit(ev MonitorEvent) {
	// Never drop a transition: a lost event means the launcher keeps the old
	// audio route, display mode or controller port until something else
	// changes. The consumer drains this channel every frame, and Close
	// unblocks a send during shutdown.
	select {
	case s.events <- ev:
	case <-s.stopCh:
	}
}

func containsController(list []Controller, c Controller) bool {
	for _, other := range list {
		if other.Port == c.Port && other.Name == c.Name {
			return true
		}
	}
	return false
}

// --- Hardware probing ---

// lidClosed prefers the evdev switch, falling back to no lid at all.
func (s *MonitorService) lidClosed() bool {
	return s.lidSignal.Load() == 1
}

// headphones prefers the evdev jack switch and otherwise reads the ALSA jack
// control, which is how these codecs expose the 3.5mm socket.
func (s *MonitorService) headphones() bool {
	if v := s.hpSignal.Load(); v >= 0 {
		return v == 1
	}
	if s.jackUnsupported.Load() {
		return false
	}
	card, _ := soundCards()
	if card < 0 {
		return false
	}
	out, err := exec.Command("amixer", "-c", strconv.Itoa(card), "contents").Output()
	if err != nil {
		return false
	}
	for block := range strings.SplitSeq(string(out), "numid=") {
		low := strings.ToLower(block)
		isJack := strings.Contains(low, "jack") &&
			(strings.Contains(low, "headphone") || strings.Contains(low, "hp"))
		if !isJack {
			continue
		}
		switch {
		case strings.Contains(low, "values=on"):
			return true
		case strings.Contains(low, "values=off"):
			return false
		}
	}
	// No jack control exists on this codec; stop probing it every second.
	s.jackUnsupported.Store(true)
	return false
}
