package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// monitor.go is the launcher's single hardware event listener. One poll loop
// watches every hotpluggable surface — SD cards, the 3.5mm jack, Bluetooth
// devices, Wi-Fi connectivity, HDMI and the lid — and dispatches transitions to
// main.go. Subsystems only expose state: cards/bluetooth/wifi do not decide
// what happens when something connects, and the audio route is owned here. The
// notice wording each transition produces is part of this domain too.

// AudioRoute is the active audio output. Wired headphones outrank Bluetooth,
// which outranks HDMI; the onboard speakers are the fallback.
type AudioRoute int

const (
	AudioRouteSpeakers AudioRoute = iota
	AudioRouteHeadphones
	AudioRouteBluetooth
	AudioRouteHDMI
)

// String returns a short label for logs and notices.
func (r AudioRoute) String() string {
	switch r {
	case AudioRouteHeadphones:
		return "Headphones"
	case AudioRouteBluetooth:
		return "Bluetooth"
	case AudioRouteHDMI:
		return "HDMI"
	default:
		return "Speakers"
	}
}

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
	EventHDMIConnected MonitorEventKind = iota
	EventHDMIDisconnected
	EventControllerConnected
	EventControllerDisconnected
	EventAudioRouteChanged
	EventLidClosed
	EventLidOpened
	EventSDCardMounted
	EventSDCardRemoved
	EventSDCardNeedsFormat
	EventWiFiConnected
	EventWiFiDisconnected
	EventBTDeviceConnected
	EventBTDeviceDisconnected
)

// MonitorEvent is one notification. Only the fields relevant to Kind are set.
type MonitorEvent struct {
	Kind MonitorEventKind

	Route      AudioRoute
	Controller Controller

	// Name/BTKind describe a Bluetooth device transition.
	Name   string
	BTKind BluetoothKind
	// SSID describes a Wi-Fi transition.
	SSID string
	// Device is the block device of an SD card transition.
	Device string
}

// Notice is the on-screen notice for the transition, false when the event has
// no toast of its own. Device wording lives here, with the device domain.
func (ev MonitorEvent) Notice() (NoticeOptions, bool) {
	switch ev.Kind {
	case EventHDMIConnected:
		return NoticeOptions{Icon: IconCheck, Title: "HDMI Connected", Subtitle: "720p · Internal screen off", Placement: noticeTopLeft}, true
	case EventHDMIDisconnected:
		return NoticeOptions{Title: "HDMI Disconnected", Placement: noticeTopLeft}, true
	case EventAudioRouteChanged:
		return NoticeOptions{Icon: IconVolume, Title: "Audio Output", Subtitle: ev.Route.String(), Placement: noticeTopLeft}, true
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
	case EventWiFiConnected:
		return NoticeOptions{Icon: IconWifi, Title: "Wi-Fi Connected", Subtitle: ev.SSID, Placement: noticeTopLeft}, true
	case EventWiFiDisconnected:
		return NoticeOptions{Icon: IconWifiOff, Title: "Wi-Fi Disconnected", Subtitle: ev.SSID, Placement: noticeTopLeft}, true
	case EventBTDeviceConnected, EventBTDeviceDisconnected:
		// Gamepads already get a controller toast with their player port.
		if ev.BTKind == BTKindGamepad {
			return NoticeOptions{}, false
		}
		if ev.Kind == EventBTDeviceConnected {
			return NoticeOptions{
				Icon: IconBluetoothConnected, Tint: noticeNeutral, Title: "Bluetooth Connected",
				Subtitle: fmt.Sprintf("%s · %s", ev.Name, ev.BTKind.String()), Placement: noticeTopLeft,
			}, true
		}
		return NoticeOptions{Icon: IconBluetoothOff, Tint: noticeNeutral, Title: "Bluetooth Disconnected", Subtitle: ev.Name, Placement: noticeTopLeft}, true
	}
	return NoticeOptions{}, false
}

// MonitorState is a consistent snapshot of every external device decision.
type MonitorState struct {
	HDMI           bool
	Headphones     bool
	BluetoothAudio bool
	LidClosed      bool
	Route          AudioRoute
	Controllers    []Controller

	WiFiSSID  string
	SDCard    dataCardState
	SDDevice  string
	Bluetooth []BluetoothDevice // currently connected
}

// MonitorService polls the hotpluggable hardware and applies the resulting
// policy. Every subsystem that reacts to a device change consumes Events, and
// UI code reads State.
type MonitorService struct {
	platform *PlatformService
	input    *InputService
	wifi     WiFiBackend
	bt       BluetoothBackend
	cards    *CardManager
	audio    *AudioService

	mu    sync.RWMutex
	state MonitorState
	// btAudioAddress is the sink address the PipeWire route should target.
	btAudioAddress string
	// appliedRoute/appliedBT let poll re-run every second without re-issuing
	// mixer commands for an unchanged route.
	appliedRoute AudioRoute
	appliedBT    string
	hasApplied   bool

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
func NewMonitorService(platform *PlatformService, input *InputService, wifi WiFiBackend, bt BluetoothBackend, cards *CardManager, audio *AudioService) *MonitorService {
	s := &MonitorService{
		platform:  platform,
		input:     input,
		wifi:      wifi,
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
		s.setInternalDPMS(!s.HDMI())
	}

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
	st.Bluetooth = append([]BluetoothDevice(nil), s.state.Bluetooth...)
	return st
}

// HDMI reports whether a TV/monitor is connected.
func (s *MonitorService) HDMI() bool { return s.State().HDMI }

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
		HDMI:       detectHDMI(),
		LidClosed:  s.lidClosed(),
		Headphones: s.headphones(),
	}
	if s.cards != nil {
		next.SDCard, next.SDDevice = s.cards.State()
	}
	if s.wifi != nil {
		next.WiFiSSID = s.wifi.State().ConnectedSSID
	}

	if s.bt != nil {
		for _, d := range s.bt.State().Devices {
			if !d.Connected {
				continue
			}
			next.Bluetooth = append(next.Bluetooth, d)
			if d.Kind == BTKindAudio && !next.BluetoothAudio {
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
	next.Route = chooseAudioRoute(next)

	s.mu.Lock()
	s.state = next
	addr := s.btAudioAddress
	s.mu.Unlock()

	s.applyAudio(next.Route, addr)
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

	if next.HDMI != old.HDMI {
		s.setInternalDPMS(!next.HDMI)
		if next.HDMI {
			s.emit(MonitorEvent{Kind: EventHDMIConnected, Route: next.Route})
		} else {
			s.emit(MonitorEvent{Kind: EventHDMIDisconnected, Route: next.Route})
		}
	}
	if next.LidClosed != old.LidClosed {
		if next.LidClosed {
			s.emit(MonitorEvent{Kind: EventLidClosed})
		} else {
			s.emit(MonitorEvent{Kind: EventLidOpened})
		}
	}
	if next.Route != old.Route {
		s.emit(MonitorEvent{Kind: EventAudioRouteChanged, Route: next.Route})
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
	if next.WiFiSSID != old.WiFiSSID {
		if next.WiFiSSID != "" {
			s.emit(MonitorEvent{Kind: EventWiFiConnected, SSID: next.WiFiSSID})
		} else {
			s.emit(MonitorEvent{Kind: EventWiFiDisconnected, SSID: old.WiFiSSID})
		}
	}
	emitBluetoothDiff(s, old.Bluetooth, next.Bluetooth)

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

// emitBluetoothDiff dispatches per-device connect/disconnect transitions.
func emitBluetoothDiff(s *MonitorService, old, next []BluetoothDevice) {
	key := func(d BluetoothDevice) string {
		if d.Address != "" {
			return d.Address
		}
		return d.Name
	}
	oldKeys := make(map[string]bool, len(old))
	for _, d := range old {
		oldKeys[key(d)] = true
	}
	nextKeys := make(map[string]bool, len(next))
	for _, d := range next {
		nextKeys[key(d)] = true
	}
	for _, d := range next {
		if oldKeys[key(d)] {
			continue
		}
		s.emit(MonitorEvent{Kind: EventBTDeviceConnected, Name: d.Name, BTKind: d.Kind})
	}
	for _, d := range old {
		if nextKeys[key(d)] {
			continue
		}
		s.emit(MonitorEvent{Kind: EventBTDeviceDisconnected, Name: d.Name, BTKind: d.Kind})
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

// chooseAudioRoute applies the fixed output priority.
func chooseAudioRoute(st MonitorState) AudioRoute {
	switch {
	case st.Headphones:
		return AudioRouteHeadphones
	case st.BluetoothAudio:
		return AudioRouteBluetooth
	case st.HDMI:
		return AudioRouteHDMI
	default:
		return AudioRouteSpeakers
	}
}

// --- Hardware probing ---

// detectHDMI reports whether any DRM connector named HDMI is connected.
func detectHDMI() bool {
	matches, _ := filepath.Glob("/sys/class/drm/card*-*/status")
	for _, path := range matches {
		base := filepath.Base(filepath.Dir(path))
		if !strings.Contains(strings.ToUpper(base), "HDMI") {
			continue
		}
		if status, err := readTrimmed(path); err == nil && status == "connected" {
			return true
		}
	}
	return false
}

// setInternalDPMS powers the internal panel off while HDMI is the display and
// back on afterwards, leaving the HDMI connector alone.
func (s *MonitorService) setInternalDPMS(on bool) {
	if runtime.GOOS != "linux" {
		return
	}
	matches, _ := filepath.Glob("/sys/class/drm/card*-*/status")
	value := "off\n"
	if on {
		value = "on\n"
	}
	for _, path := range matches {
		base := filepath.Base(filepath.Dir(path))
		if strings.Contains(strings.ToUpper(base), "HDMI") {
			continue
		}
		status, err := readTrimmed(path)
		if err != nil || status != "connected" {
			continue
		}
		_ = os.WriteFile(filepath.Join(filepath.Dir(path), "dpms"), []byte(value), 0644)
	}
}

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

// soundCards returns the codec card index and the HDMI card index, or -1.
func soundCards() (codec, hdmi int) {
	codec, hdmi = -1, -1
	data, err := os.ReadFile("/proc/asound/cards")
	if err != nil {
		return -1, -1
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] < '0' || line[0] > '9' {
			continue
		}
		idx, _, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(idx)
		if err != nil {
			continue
		}
		name := strings.ToLower(line)
		if strings.Contains(name, "hdmi") {
			if hdmi < 0 {
				hdmi = n
			}
			continue
		}
		if codec < 0 {
			codec = n
		}
	}
	return codec, hdmi
}

// --- Audio routing ---

// applyAudio switches the codec path for wired output and tells PipeWire which
// sink should receive Minime's streams. The audio context never changes: the
// PipeWire graph moves existing streams, so a running game keeps playing.
func (s *MonitorService) applyAudio(route AudioRoute, btAddr string) {
	if runtime.GOOS != "linux" {
		return
	}
	if s.hasApplied && route == s.appliedRoute && btAddr == s.appliedBT {
		return
	}
	s.appliedRoute, s.appliedBT, s.hasApplied = route, btAddr, true
	codec, _ := soundCards()

	switch route {
	case AudioRouteSpeakers:
		s.applySpeakerPath(codec)
	case AudioRouteHeadphones:
		s.applyHeadphonePath(codec)
	default:
		// Bluetooth and HDMI leave the codec silent.
		s.muteCodec(codec)
	}
	if s.platform != nil {
		s.platform.SetCodecMuted(route == AudioRouteBluetooth || route == AudioRouteHDMI)
		if route == AudioRouteSpeakers || route == AudioRouteHeadphones {
			// Re-apply the user's level to the codec path that just resumed.
			s.platform.ReapplyVolume()
		}
	}

	if err := routePipeWireAudio(route, btAddr); err != nil {
		fmt.Fprintf(os.Stderr, "monitor: audio route to %s: %v\n", route, err)
		// PipeWire may still be creating the new sink. Retry on the next poll
		// instead of leaving the route unapplied until the device reconnects.
		s.hasApplied = false
	}
}

// routePipeWireAudio makes the selected sink the default and moves Minime's
// existing Pulse streams onto it. PipeWire owns the hardware graph, so this is
// the only operation needed when the output route changes.
func routePipeWireAudio(route AudioRoute, btAddr string) error {
	if _, err := exec.LookPath("pactl"); err != nil {
		return fmt.Errorf("pactl unavailable: %w", err)
	}
	out, err := exec.Command("pactl", "list", "short", "sinks").Output()
	if err != nil {
		return fmt.Errorf("list sinks: %w", err)
	}
	sink := choosePipeWireSink(string(out), route, btAddr)
	if sink == "" {
		return fmt.Errorf("no %s sink", route)
	}
	if out, err := exec.Command("pactl", "set-default-sink", sink).CombinedOutput(); err != nil {
		return fmt.Errorf("set default sink %q: %w (%s)", sink, err, strings.TrimSpace(string(out)))
	}
	for _, input := range minimeSinkInputs() {
		if out, err := exec.Command("pactl", "move-sink-input", input, sink).CombinedOutput(); err != nil {
			return fmt.Errorf("move sink input %s: %w (%s)", input, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// choosePipeWireSink picks the PipeWire sink that matches the route. Bluetooth
// sinks are named bluez_output.<address with underscores>.<profile>; HDMI and
// analog sinks carry those words in their ALSA-derived names.
func choosePipeWireSink(sinks string, route AudioRoute, btAddr string) string {
	var bluezFallback string
	addrPrefix := "bluez_output." + strings.ToLower(strings.ReplaceAll(btAddr, ":", "_"))
	for line := range strings.SplitSeq(sinks, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := fields[1]
		lower := strings.ToLower(name)
		switch route {
		case AudioRouteBluetooth:
			if btAddr != "" && strings.HasPrefix(lower, addrPrefix) {
				return name
			}
			if bluezFallback == "" && strings.Contains(lower, "bluez_output.") {
				bluezFallback = name
			}
		case AudioRouteHDMI:
			if strings.Contains(lower, "hdmi") {
				return name
			}
		default:
			if strings.Contains(lower, "bluez") || strings.Contains(lower, "hdmi") {
				continue
			}
			return name
		}
	}
	return bluezFallback
}

// minimeSinkInputs lists PipeWire's Pulse sink-input indexes owned by this
// process, so a route change moves the game and interface sounds together.
func minimeSinkInputs() []string {
	out, err := exec.Command("pactl", "list", "sink-inputs").Output()
	if err != nil {
		return nil
	}
	pid := fmt.Sprintf("application.process.id = \"%d\"", os.Getpid())
	app := "application.name = \"minime\""
	var inputs []string
	var current string
	matched := false
	flush := func() {
		if current != "" && matched {
			inputs = append(inputs, current)
		}
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Sink Input #") {
			flush()
			current = strings.TrimSpace(strings.TrimPrefix(line, "Sink Input #"))
			matched = false
			continue
		}
		if strings.Contains(line, pid) || strings.Contains(line, app) {
			matched = true
		}
	}
	flush()
	return inputs
}

// amixer runs one mixer command against the codec card. A negative card index
// falls back to ALSA's default control device.
func (s *MonitorService) amixer(card int, args ...string) {
	argv := []string{"-q"}
	if card >= 0 {
		argv = append(argv, "-c", strconv.Itoa(card))
	}
	argv = append(argv, args...)
	_ = exec.Command("amixer", argv...).Run()
}

func (s *MonitorService) applySpeakerPath(card int) {
	s.amixer(card, "sset", "Internal Speakers", "on")
	s.amixer(card, "sset", "Internal Speakers", "unmute")
	s.amixer(card, "sset", "Speaker", "unmute")
	s.amixer(card, "sset", "Speaker Amp", "unmute")
	s.amixer(card, "sset", "Playback Path", "SPK")
	s.amixer(card, "sset", "Playback Mux", "HP")
}

func (s *MonitorService) applyHeadphonePath(card int) {
	s.amixer(card, "sset", "Internal Speakers", "off")
	s.amixer(card, "sset", "Internal Speakers", "mute")
	s.amixer(card, "sset", "Speaker", "mute")
	s.amixer(card, "sset", "Speaker Amp", "mute")
	s.amixer(card, "sset", "Headphone", "unmute")
	s.amixer(card, "sset", "Playback Path", "HP_NO_MIC")
}

func (s *MonitorService) muteCodec(card int) {
	s.amixer(card, "sset", "Internal Speakers", "off")
	s.amixer(card, "sset", "Internal Speakers", "mute")
	s.amixer(card, "sset", "Speaker", "mute")
	s.amixer(card, "sset", "Speaker Amp", "mute")
	s.amixer(card, "sset", "Headphone", "mute")
}
