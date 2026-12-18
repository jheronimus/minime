package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ebitengine/oto/v3"
	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"
)

const (
	outputSampleRate = 48000
	// 170ms capacity buffer at 48kHz stereo 16-bit. A power of two so the ring
	// index is a mask, and large enough to ride out a rewind capture or a
	// dropped frame without an audible gap.
	audioBufferCapacity = 32768
	audioRingMask       = audioBufferCapacity - 1
	// Target watermark is 64ms of latency at 48kHz stereo.
	targetWatermark = 12288
	// Jitter buffer each core's oto player requests, in milliseconds.
	audioPlayerBufferMS = 60
)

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

// chooseAudioRoute applies the fixed output priority.
func chooseAudioRoute(headphones, bluetooth, hdmi bool) AudioRoute {
	switch {
	case headphones:
		return AudioRouteHeadphones
	case bluetooth:
		return AudioRouteBluetooth
	case hdmi:
		return AudioRouteHDMI
	default:
		return AudioRouteSpeakers
	}
}

// Audio owns the process's single oto context (48 kHz 16-bit stereo), the ALSA
// mixer volume and the output route. On handhelds it runs through PipeWire's
// Pulse compatibility layer, so the graph can move the stream between the
// codec, HDMI and Bluetooth without recreating the context.
type Audio struct {
	ctx *oto.Context

	mu           sync.RWMutex
	volumeLevel  int
	mixerControl string
	settings     *SettingsStore
	stopCh       chan struct{}
	closeOnce    sync.Once
	volCh        chan int
	wg           sync.WaitGroup
	// codecMuted keeps the codec path silent while Bluetooth or HDMI owns the
	// output, so volume changes never unmute a route that is not audible.
	codecMuted atomic.Bool

	// Route state. notify is wired once the app shell exists; route toasts
	// then fire from the loop goroutine.
	notify       func(NoticeOptions)
	appliedRoute AudioRoute
	appliedBT    string
	hasApplied   bool

	// Route inputs, wired by main before Watch starts: the Bluetooth audio
	// devices from the link domain and HDMI presence from the video domain.
	bt   BluetoothBackend
	hdmi func() bool

	// Jack state. The evdev switch wins once it reports; until then the ALSA
	// jack control is probed every tick, which is how codecs without an evdev
	// headphone switch expose the 3.5mm socket. jackUnsupported stops that
	// probe on codecs with no jack control at all.
	hpSignal        atomic.Int32
	hpProbe         atomic.Bool
	jackUnsupported atomic.Bool

	// wake pokes the loop for an immediate re-route on a jack switch.
	wake chan struct{}

	// pulse is the sound server connection: sink volume, the route's sink and
	// this process's stream moves. It dials lazily and degrades to no-ops, so
	// a launcher that starts before PipeWire still comes up.
	pulse pulseServer
}

// NewAudio initializes the audio output device, the mixer and the persisted volume level. The launcher may start before PipeWire, so callers retry when this fails instead of failing the whole boot.
func NewAudio(settings *SettingsStore, notify func(NoticeOptions)) (*Audio, error) {
	a := &Audio{
		stopCh:      make(chan struct{}),
		volCh:       make(chan int, 1),
		wake:        make(chan struct{}, 1),
		volumeLevel: 100,
		notify:      notify,
		settings:    settings,
	}
	ctx, err := openAudioContext()
	if err != nil {
		return nil, err
	}
	a.ctx = ctx
	// -1 means the evdev jack switch has not reported yet, so the ALSA probe
	// supplies the initial jack state.
	a.hpSignal.Store(-1)

	a.probeAudioMixer()
	if a.mixerControl != "" {
		a.wg.Go(a.volumeWorker)
	}
	if hotkeyLog() {
		fmt.Fprintf(os.Stderr, "audio: mixerControl=%q\n", a.mixerControl)
		if a.mixerControl == "" {
			fmt.Fprintln(os.Stderr, "audio: no mixer control found — volume keys will not change audio")
		}
	}
	// PipeWire's UCM route leaves the Speaker DAPM switch off on this
	// codec; re-enable it before the first interface sound, then make the
	// launcher's saved level authoritative over PipeWire's own restore.
	unmuteCodecOutputs()
	a.applySavedSinkVolume()
	a.restoreVolume()
	return a, nil
}

// Close terminates the volume worker and drops the sound server connection. Safe to call more than once.
func (a *Audio) Close() error {
	a.closeOnce.Do(func() {
		close(a.stopCh)
		a.pulse.close()
	})
	a.wg.Wait()
	return nil
}

// SetNotify wires the OSD hook for route-change toasts. It runs before the monitor starts, so Route never races it.
func (a *Audio) SetNotify(f func(NoticeOptions)) { a.notify = f }

// restoreVolume applies the persisted mixer level over the hardware default.
func (a *Audio) restoreVolume() {
	if a.settings == nil {
		return
	}
	if v := a.settings.Snapshot().Volume; v != nil {
		a.setVolume(*v, false)
	}
}

// openAudioContext creates the process's single oto context. The application name is how the PipeWire routing code finds this process's sink inputs.
func openAudioContext() (*oto.Context, error) {
	bootProfile("audio.context.begin")
	ctx, ready, err := oto.NewContext(&oto.NewContextOptions{
		SampleRate:      outputSampleRate,
		ChannelCount:    2,
		Format:          oto.FormatSignedInt16LE,
		ApplicationName: "minime",
	})
	if err != nil {
		return nil, err
	}
	bootProfile("audio.context.created")
	<-ready
	bootProfile("audio.context.ready")
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ctx, nil
}

// NewPlayer creates an audio player configured with a 60ms jitter buffer.
func (a *Audio) NewPlayer(r io.Reader) *oto.Player {
	if a == nil || a.ctx == nil {
		return nil
	}
	p := a.ctx.NewPlayer(r)
	p.SetBufferSize(outputSampleRate * 4 * audioPlayerBufferMS / 1000)
	return p
}

// --- Mixer volume ---

// volume returns the audio volume percentage (0-100).
func (a *Audio) volume() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.volumeLevel
}

// VolumeLevel reports the volume on the 0-10 scale the menus use.
func (a *Audio) VolumeLevel() int { return min(10, (a.volume()+5)/10) }

// AddVolume moves the volume by delta percent, clamped to 0-100, and shows the
// volume pill when the level actually moved. It reports whether it did.
func (a *Audio) AddVolume(delta int) bool { return a.setVolume(a.volume()+delta, true) }

// setVolume applies val (0-100) to the mixer and the saved settings. Only a
// user-facing move shows the pill: boot restore and route changes stay silent,
// so they never flash an OSD the player did not ask for.
func (a *Audio) setVolume(val int, announce bool) bool {
	val = max(0, min(100, val))

	a.mu.Lock()
	changed := a.volumeLevel != val
	a.volumeLevel = val
	ctrl := a.mixerControl
	settings := a.settings
	if ctrl != "" {
		// Coalesce pending updates so rapid key presses apply only the latest level in order.
		select {
		case <-a.volCh:
		default:
		}
		a.volCh <- val
	}
	a.mu.Unlock()

	if settings != nil {
		_ = settings.Update(func(s *Settings) {
			s.Volume = new(val)
		})
	}
	if announce && changed && a.notify != nil {
		a.notify(HardwareNotice(IconVolume, "Volume", val, 100))
	}
	return changed
}

// setCodecMuted keeps the codec path silent while Bluetooth or HDMI is the
// active output, even if the volume rocker runs while they are connected.
func (a *Audio) setCodecMuted(on bool) { a.codecMuted.Store(on) }

// volumeWorker applies coalesced volume levels to the mixer. It reads a.mixerControl without the mutex: probeAudioMixer sets it once during initialization, before the worker starts, and it is never written again.
func (a *Audio) volumeWorker() {
	for {
		select {
		case <-a.stopCh:
			return
		case v := <-a.volCh:
			if a.codecMuted.Load() {
				continue
			}
			a.applyMixerVolume(v)
		}
	}
}

// applyMixerVolume applies one level to the audible output. PipeWire owns the hardware volume while its Pulse server is up — the raw mixer controls it exposes either do not track the sink or are overwritten — so the sink gets the level first; the raw mixer writes stay as the fallback for setups without the Pulse compatibility layer. They must name the codec card explicitly: the default control device is PipeWire's own ctl, which only exposes its virtual Master and would swallow every hardware write.
func (a *Audio) applyMixerVolume(v int) {
	codec, _ := soundCards()
	if v > 0 {
		// The sound server is authoritative when it is up; the amixer writes
		// below stay as the fallback, so a server error is not fatal here.
		_ = a.pulse.setVolume(v)
		amixer(codec, "sset", a.mixerControl, strconv.Itoa(v)+"%", "unmute")
		// DAC is a fixed upstream stage the probed level control does not
		// cover: UCM only maps Line Out/Master to the sink volume, so the DAC
		// gain would otherwise sit at its kernel default and quietly cap the
		// whole output. Pin it to max; level 0 still drives it down below.
		amixer(codec, "sset", "DAC", "100%", "unmute")
		amixer(codec, "sset", "Speaker", "unmute")
		return
	}
	// Zero means silence, not merely a muted main control: the codec path can
	// still pass audio through DAC and Speaker at their last gain, which is
	// the audible residue at level 0. Drive every stage down and switch it
	// off.
	_ = a.pulse.setMuted(true)
	amixer(codec, "sset", a.mixerControl, "0%")
	amixer(codec, "sset", a.mixerControl, "mute")
	amixer(codec, "sset", "DAC", "0%")
	amixer(codec, "sset", "DAC", "mute")
	amixer(codec, "sset", "Speaker", "mute")
	amixer(codec, "sset", "Speaker Amp", "mute")
}

// probeAudioMixer discovers the mixer control via amixer on the codec card — the default control device is PipeWire's ctl and only knows its virtual Master. The card layout differs between the supported SoCs (Line Out on H700, Master on RK3566), so try the known controls in order rather than pinning one per board. The audible level comes from the Pulse sink when it is up; the raw control's percentage is the fallback.
func (a *Audio) probeAudioMixer() {
	if out, err := amixerQuery("scontrols"); err == nil {
		str := string(out)
		for _, candidate := range []string{"Line Out", "Master", "Playback", "Speaker"} {
			if strings.Contains(str, "'"+candidate+"'") {
				a.mixerControl = candidate
				break
			}
		}
	}
	if v, ok := a.pulse.volume(); ok {
		a.mu.Lock()
		a.volumeLevel = v
		a.mu.Unlock()
		return
	}
	if a.mixerControl != "" {
		if out, err := amixerQuery("sget", a.mixerControl); err == nil {
			if v, ok := parseAmixerPercent(string(out)); ok {
				a.mu.Lock()
				a.volumeLevel = v
				a.mu.Unlock()
			}
		}
	}
}

// parseAmixerPercent reads the leading "[NN%]" of an amixer volume line.
func parseAmixerPercent(out string) (int, bool) {
	_, rest, ok := strings.Cut(out, "[")
	pct, _, found := strings.Cut(rest, "%]")
	if !ok || !found {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(pct))
	if err != nil {
		return 0, false
	}
	return v, true
}

// amixerQuery runs a read-only amixer command against the codec card.
func amixerQuery(args ...string) ([]byte, error) {
	if codec, _ := soundCards(); codec >= 0 {
		args = append([]string{"-c", strconv.Itoa(codec)}, args...)
	}
	return exec.Command("amixer", args...).Output()
}

// unmuteCodecOutputs switches the codec's output stages on after the audio server has configured the card. PipeWire's UCM route writes the Speaker DAPM switch off while it probes the device, which leaves the sink running with no audible output; the init script's earlier amixer call runs before that and is overwritten. The codec card is named explicitly because the default control device is PipeWire's ctl, which has no hardware switches.
func unmuteCodecOutputs() {
	codec, _ := soundCards()
	for _, s := range []string{"Speaker", "DAC", "Line Out"} {
		amixer(codec, "sset", s, "on")
	}
}

// applySavedSinkVolume makes the launcher's saved volume authoritative after PipeWire has restored its own sink level. PipeWire owns the hardware volume control, so writing amixer before it starts is overwritten.
func (a *Audio) applySavedSinkVolume() {
	vol := 100
	if a.settings != nil {
		if v := a.settings.Snapshot().Volume; v != nil {
			vol = max(0, min(100, *v))
		}
	}
	if vol == 0 {
		_ = a.pulse.setMuted(true)
		return
	}
	_ = a.pulse.setVolume(vol)
}

// --- Output route ---

// SetRouteInputs wires the route's peripheral sources: the Bluetooth audio devices from the link domain and HDMI presence from the video domain. It runs before Watch starts, so the loop goroutine never races it.
func (a *Audio) SetRouteInputs(bt BluetoothBackend, hdmi func() bool) {
	a.mu.Lock()
	a.bt, a.hdmi = bt, hdmi
	a.mu.Unlock()
}

// SetHeadphones records a jack switch transition from the input listeners and requests an immediate re-route.
func (a *Audio) SetHeadphones(on bool) {
	if on {
		a.hpSignal.Store(1)
	} else {
		a.hpSignal.Store(0)
	}
	kick(a.wake)
}

// Watch applies the boot route immediately and then re-applies it once a second and on jack switches: the periodic re-run retries a failed sink move and follows the switchless boards' ALSA jack state.
func (a *Audio) Watch() {
	a.probeJack()
	a.applyRoute()
	a.wg.Go(a.loop)
}

func (a *Audio) loop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-a.stopCh:
			return
		case <-ticker.C:
		case <-a.wake:
		}
		a.probeJack()
		a.applyRoute()
	}
}

// probeJack reads the ALSA jack control for boards that report the 3.5mm socket only as a mixer switch. A codec with no jack control sets jackUnsupported once so the probe stops running every second.
func (a *Audio) probeJack() {
	if a.hpSignal.Load() >= 0 || a.jackUnsupported.Load() {
		return
	}
	card, _ := soundCards()
	if card < 0 {
		return
	}
	out, err := exec.Command("amixer", "-c", strconv.Itoa(card), "contents").Output()
	if err != nil {
		return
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
			a.hpProbe.Store(true)
			return
		case strings.Contains(low, "values=off"):
			a.hpProbe.Store(false)
			return
		}
	}
	// No jack control exists on this codec.
	a.jackUnsupported.Store(true)
}

func (a *Audio) headphones() bool {
	if v := a.hpSignal.Load(); v >= 0 {
		return v == 1
	}
	return a.hpProbe.Load()
}

// applyRoute applies the audio output for the current peripherals: it picks the route from the jack state, the Bluetooth audio devices and HDMI, then switches the codec path and moves Minime's Pulse streams to the matching sink, toasting a completed change. The audio context never changes: PipeWire moves existing streams, so a running game keeps playing. A failed sink move clears hasApplied so the next tick retries instead of leaving the route unapplied until the device reconnects.
func (a *Audio) applyRoute() {
	a.mu.Lock()
	bt, hdmiFn := a.bt, a.hdmi
	a.mu.Unlock()

	btAudio := false
	btAddr := ""
	if bt != nil {
		for _, d := range bt.State().Devices {
			if d.Connected && d.Kind == BTKindAudio && !btAudio {
				btAudio = true
				btAddr = d.Address
			}
		}
	}
	route := chooseAudioRoute(a.headphones(), btAudio, hdmiFn != nil && hdmiFn())

	a.mu.Lock()
	if a.hasApplied && route == a.appliedRoute && btAddr == a.appliedBT {
		a.mu.Unlock()
		return
	}
	toast := a.hasApplied && route != a.appliedRoute
	a.appliedRoute, a.appliedBT, a.hasApplied = route, btAddr, true
	a.mu.Unlock()

	codec, _ := soundCards()
	for _, s := range codecOutputs[route] {
		amixer(codec, "sset", s[0], s[1])
	}
	a.setCodecMuted(route == AudioRouteBluetooth || route == AudioRouteHDMI)
	if route == AudioRouteSpeakers || route == AudioRouteHeadphones {
		// Re-apply the user's level to the codec path that just resumed:
		// setting it again is all a "reapply" ever was.
		a.setVolume(a.volume(), false)
	}

	if err := a.pulse.route(route, btAddr); err != nil {
		fmt.Fprintf(os.Stderr, "audio: route to %s: %v\n", route, err)
		a.mu.Lock()
		a.hasApplied = false
		a.mu.Unlock()
	}
	if toast && a.notify != nil {
		a.notify(NoticeOptions{Icon: IconVolume, Title: "Audio output", Subtitle: route.String(), Placement: noticeTopLeft})
	}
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

// amixer runs one mixer command against the codec card. A negative card index falls back to ALSA's default control device.
func amixer(card int, args ...string) {
	argv := []string{"-q"}
	if card >= 0 {
		argv = append(argv, "-c", strconv.Itoa(card))
	}
	argv = append(argv, args...)
	_ = exec.Command("amixer", argv...).Run()
}

// codecOutputs maps each output route to the codec mixer settings that
// realize it: every path switches off the stages it does not use, and the
// Bluetooth/HDMI routes leave the codec silent.
var codecOutputs = map[AudioRoute][][2]string{
	AudioRouteSpeakers: {
		{"Internal Speakers", "on"},
		{"Internal Speakers", "unmute"},
		{"Speaker", "unmute"},
		{"Speaker Amp", "unmute"},
		{"Playback Path", "SPK"},
		{"Playback Mux", "HP"},
	},
	AudioRouteHeadphones: {
		{"Internal Speakers", "off"},
		{"Internal Speakers", "mute"},
		{"Speaker", "mute"},
		{"Speaker Amp", "mute"},
		{"Headphone", "unmute"},
		{"Playback Path", "HP_NO_MIC"},
	},
	AudioRouteBluetooth: codecMuted,
	AudioRouteHDMI:      codecMuted,
}

var codecMuted = [][2]string{
	{"Internal Speakers", "off"},
	{"Internal Speakers", "mute"},
	{"Speaker", "mute"},
	{"Speaker Amp", "mute"},
	{"Headphone", "mute"},
}

// --- Sound server (PipeWire/PulseAudio) ---
//
// The audio domain needs four things from the sound server — the default
// sink's volume, the sink for a route, moving our own streams onto it, and
// muting — and all four are method calls on the same server oto already plays
// through. Talking to it directly keeps the hot volume path off fork+exec: a
// held volume key repeats every 60ms, and each `pactl` invocation is a process
// spawn on a Cortex-A53.

// pulseServer lazily holds the connection to the sound server. The launcher may
// start before PipeWire, so a failed connect is retried on the next call rather
// than failing boot; every method degrades to "no sound server" instead of
// aborting the caller.
type pulseServer struct {
	mu     sync.Mutex
	client *pulse.Client
	closed bool
}

// conn returns the live client, dialing on first use.
func (p *pulseServer) conn() (*pulse.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("pulse: closed")
	}
	if p.client != nil {
		return p.client, nil
	}
	c, err := pulse.NewClient(pulse.ClientApplicationName("minime"))
	if err != nil {
		return nil, err
	}
	p.client = c
	return c, nil
}

// close drops the connection; later calls report a closed server.
func (p *pulseServer) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.client != nil {
		p.client.Close()
		p.client = nil
	}
}

// setVolume sets the default sink's volume to a 0-100 level and unmutes it.
func (p *pulseServer) setVolume(level int) error {
	c, err := p.conn()
	if err != nil {
		return err
	}
	sink, err := defaultSinkInfo(c)
	if err != nil {
		return err
	}
	vols := make(proto.ChannelVolumes, len(sink.ChannelMap))
	v := proto.LinearVolume(float64(level) / 100)
	for i := range vols {
		vols[i] = v
	}
	if err := c.RawRequest(&proto.SetSinkMute{SinkIndex: sink.SinkIndex, Mute: false}, nil); err != nil {
		return fmt.Errorf("unmute sink: %w", err)
	}
	return c.RawRequest(&proto.SetSinkVolume{SinkIndex: sink.SinkIndex, ChannelVolumes: vols}, nil)
}

// setMuted mutes or unmutes the default sink, used for level zero where the
// codec path would otherwise still pass audio at its last gain.
func (p *pulseServer) setMuted(muted bool) error {
	c, err := p.conn()
	if err != nil {
		return err
	}
	sink, err := defaultSinkInfo(c)
	if err != nil {
		return err
	}
	return c.RawRequest(&proto.SetSinkMute{SinkIndex: sink.SinkIndex, Mute: muted}, nil)
}

// volume reports the default sink's average volume as a 0-100 level.
func (p *pulseServer) volume() (int, bool) {
	c, err := p.conn()
	if err != nil {
		return 0, false
	}
	sink, err := defaultSinkInfo(c)
	if err != nil {
		return 0, false
	}
	return sinkVolumePercent(sink.ChannelVolumes)
}

// defaultSinkInfo asks the server for its default sink, which carries the
// channel volumes the routing and volume paths need.
func defaultSinkInfo(c *pulse.Client) (*proto.GetSinkInfoReply, error) {
	var info proto.GetSinkInfoReply
	if err := c.RawRequest(&proto.GetSinkInfo{SinkIndex: proto.Undefined}, &info); err != nil {
		return nil, fmt.Errorf("default sink: %w", err)
	}
	return &info, nil
}

// route makes the sink matching the route the default and moves this process's
// streams onto it. PipeWire owns the graph, so this is the whole route change
// as far as the sound server is concerned; the codec switches are above.
func (p *pulseServer) route(route AudioRoute, btAddr string) error {
	c, err := p.conn()
	if err != nil {
		return err
	}
	var sinks proto.GetSinkInfoListReply
	if err := c.RawRequest(&proto.GetSinkInfoList{}, &sinks); err != nil {
		return fmt.Errorf("list sinks: %w", err)
	}
	names := make([]string, len(sinks))
	indexes := make(map[string]uint32, len(sinks))
	for i, s := range sinks {
		names[i] = s.SinkName
		indexes[s.SinkName] = s.SinkIndex
	}
	name := chooseSink(names, route, btAddr)
	if name == "" {
		return fmt.Errorf("no %s sink", route)
	}
	if err := c.RawRequest(&proto.SetDefaultSink{SinkName: name}, nil); err != nil {
		return fmt.Errorf("set default sink %q: %w", name, err)
	}
	var inputs proto.GetSinkInputInfoListReply
	if err := c.RawRequest(&proto.GetSinkInputInfoList{}, &inputs); err != nil {
		return fmt.Errorf("list sink inputs: %w", err)
	}
	for _, in := range inputs {
		if !ownedSinkInput(in.Properties) {
			continue
		}
		if err := c.RawRequest(&proto.MoveSinkInput{
			SinkInputIndex: in.SinkInputIndex,
			DeviceIndex:    indexes[name],
		}, nil); err != nil {
			return fmt.Errorf("move sink input %d: %w", in.SinkInputIndex, err)
		}
	}
	return nil
}

// sinkVolumePercent converts the server's channel volumes to the 0-100 scale
// the menus and the OSD pill use.
func sinkVolumePercent(vols proto.ChannelVolumes) (int, bool) {
	if len(vols) == 0 {
		return 0, false
	}
	return int(vols.Avg().Linear()*100 + 0.5), true
}

// ownedSinkInput reports whether a stream belongs to this launcher, so a route
// change moves the game and the interface sounds together and leaves every
// other application alone. The process id is the reliable half; the
// application name covers streams the server reports without a pid.
func ownedSinkInput(props proto.PropList) bool {
	if entry, ok := props["application.process.id"]; ok && entry.String() == strconv.Itoa(os.Getpid()) {
		return true
	}
	if entry, ok := props["application.name"]; ok && entry.String() == "minime" {
		return true
	}
	return false
}

// chooseSink picks the sink name that matches the route. Bluetooth sinks are
// named bluez_output.<address with underscores>.<profile>; HDMI and analog
// sinks carry those words in their ALSA-derived names.
func chooseSink(names []string, route AudioRoute, btAddr string) string {
	var bluezFallback string
	addrPrefix := "bluez_output." + strings.ToLower(strings.ReplaceAll(btAddr, ":", "_"))
	for _, name := range names {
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

// AudioBuffer provides a thread-safe ring buffer feeding the audio output
// with 4-point Cubic Hermite resampling and Dynamic Rate Control (DRC).
type AudioBuffer struct {
	mutex sync.Mutex
	// ready is a capacity-1 wakeup for Read, signaled on every mutation. It
	// coalesces bursts: one pending token is enough because Read re-checks
	// the ring under the mutex.
	ready chan struct{}
	data  []byte
	head  int
	tail  int
	size  int
	// closed ends Read with io.EOF once the ring drains; it is set by Close
	// so a parked reader never outlives the session that owns the buffer.
	closed bool

	rateIn  int
	rateOut int

	// Cubic Hermite history (4 samples for Left and Right channels).
	histL [4]float64
	histR [4]float64
	phase float64
}

// NewAudioBuffer initializes an audio ring buffer configured for outputSampleRate.
func NewAudioBuffer() *AudioBuffer {
	return &AudioBuffer{
		ready:   make(chan struct{}, 1),
		data:    make([]byte, audioBufferCapacity),
		rateOut: outputSampleRate,
	}
}

// SetRates configures input (core) and output sample rates.
func (ab *AudioBuffer) SetRates(rateIn, rateOut int) {
	ab.mutex.Lock()
	defer ab.mutex.Unlock()

	ab.rateIn = rateIn
	ab.rateOut = rateOut
	ab.phase = 0
	ab.histL = [4]float64{}
	ab.histR = [4]float64{}
}

// audioReadIdlePoll bounds how long Read parks on an empty ring. The oto
// mixer serves every player from one goroutine, so an unbounded wait would
// starve the other players (menu sound effects) for as long as the game
// core is silent; the timeout keeps the stall at a few milliseconds while
// still replacing the old once-a-millisecond empty-read polling.
const audioReadIdlePoll = 10 * time.Millisecond

// signal wakes a parked Read. It never blocks: a pending token already
// guarantees the next Read re-checks the ring.
func (ab *AudioBuffer) signal() {
	kick(ab.ready)
}

// Reset discards all buffered samples and resets interpolation history, so audio held during fast-forward or rewind never plays stale sound.
func (ab *AudioBuffer) Reset() {
	ab.mutex.Lock()
	defer func() {
		ab.mutex.Unlock()
		ab.signal()
	}()

	ab.head, ab.tail, ab.size = 0, 0, 0
	ab.phase = 0
	ab.histL = [4]float64{}
	ab.histR = [4]float64{}
}

// Close ends the buffer: Read drains what remains, then returns io.EOF. It
// unblocks a reader parked on an empty ring so session shutdown never waits
// on a producer that has stopped.
func (ab *AudioBuffer) Close() {
	ab.mutex.Lock()
	defer func() {
		ab.mutex.Unlock()
		ab.signal()
	}()
	ab.closed = true
}

// WriteSamples receives interleaved stereo 16-bit PCM from the emulation core, resamples to outputSampleRate with Dynamic Rate Control, and pushes to the ring buffer.
func (ab *AudioBuffer) WriteSamples(samples []int16) {
	frames := len(samples) / 2
	if frames == 0 {
		return
	}

	ab.mutex.Lock()
	defer func() {
		ab.mutex.Unlock()
		ab.signal()
	}()

	// Direct pass-through if rates match or rates are unconfigured
	if ab.rateIn <= 0 || ab.rateOut <= 0 || ab.rateIn == ab.rateOut {
		for f := range frames {
			ab.pushFrame(samples[f*2], samples[f*2+1])
		}
		return
	}

	// Dynamic Rate Control (DRC):
	// Modulate input consumption step by ±0.75% based on buffer fullness relative to target watermark.
	// If buffer is filling up (>50%), consume input slightly faster (advance phase faster).
	// If buffer is draining (<50%), consume input slightly slower.
	fillDiff := float64(ab.size-targetWatermark) / float64(targetWatermark)
	drcFactor := 1.0 + 0.0075*min(1, max(-1, fillDiff))
	step := (float64(ab.rateIn) / float64(ab.rateOut)) * drcFactor

	for f := range frames {
		newL := float64(samples[f*2])
		newR := float64(samples[f*2+1])

		// Shift 4-point history window: p0, p1, p2, p3
		ab.histL[0], ab.histL[1], ab.histL[2], ab.histL[3] = ab.histL[1], ab.histL[2], ab.histL[3], newL
		ab.histR[0], ab.histR[1], ab.histR[2], ab.histR[3] = ab.histR[1], ab.histR[2], ab.histR[3], newR

		// Interpolate and produce output samples while phase < 1.0
		for ab.phase < 1.0 {
			outL := hermiteInterpolation(ab.histL[0], ab.histL[1], ab.histL[2], ab.histL[3], ab.phase)
			outR := hermiteInterpolation(ab.histR[0], ab.histR[1], ab.histR[2], ab.histR[3], ab.phase)

			ab.pushFrame(clampInt16(outL), clampInt16(outR))
			ab.phase += step
		}

		ab.phase -= 1.0
	}
}

// pushFrame appends a single 16-bit stereo frame (4 bytes) to the circular buffer with one 32-bit store. If the buffer is full, it drops the oldest frame to preserve bounded audio latency.
func (ab *AudioBuffer) pushFrame(left, right int16) {
	if ab.size+4 > audioBufferCapacity {
		ab.head = (ab.head + 4) & audioRingMask
		ab.size -= 4
	}

	frame := uint32(uint16(left)) | uint32(uint16(right))<<16
	idx := ab.tail & audioRingMask
	binary.LittleEndian.PutUint32(ab.data[idx:idx+4], frame)

	ab.tail = (ab.tail + 4) & audioRingMask
	ab.size += 4
}

// Fill reports ring occupancy as a percentage of capacity, for the perf report.
func (ab *AudioBuffer) Fill() int {
	ab.mutex.Lock()
	defer ab.mutex.Unlock()
	return ab.size * 100 / len(ab.data)
}

// Read implements io.Reader, supplying PCM bytes to the audio device player. On an empty ring it waits for the next WriteSamples/Close signal, bounded by audioReadIdlePoll; returning (0, nil) unconditionally would make the oto mixer poll the buffer once a millisecond forever. io.EOF is returned only after Close, once the ring has drained.
func (ab *AudioBuffer) Read(dest []byte) (int, error) {
	ab.mutex.Lock()
	defer ab.mutex.Unlock()

	for ab.size == 0 && !ab.closed {
		ab.mutex.Unlock()
		select {
		case <-ab.ready:
		case <-time.After(audioReadIdlePoll):
		}
		ab.mutex.Lock()
	}
	if ab.size == 0 {
		return 0, io.EOF
	}

	toRead := min(len(dest), ab.size)
	first := min(toRead, len(ab.data)-ab.head)
	copy(dest[:first], ab.data[ab.head:ab.head+first])
	if first < toRead {
		copy(dest[first:toRead], ab.data[:toRead-first])
	}
	ab.head = (ab.head + toRead) & audioRingMask
	ab.size -= toRead

	return toRead, nil
}

// hermiteInterpolation computes 4-point cubic Hermite interpolation. t is the fractional phase in [0, 1).
func hermiteInterpolation(p0, p1, p2, p3, t float64) float64 {
	c0 := p1
	c1 := 0.5 * (p2 - p0)
	c2 := p0 - 2.5*p1 + 2.0*p2 - 0.5*p3
	c3 := 0.5*(p3-p0) + 1.5*(p1-p2)
	return ((c3*t+c2)*t+c1)*t + c0
}

func clampInt16(v float64) int16 {
	return int16(min(32767, max(-32768, v)))
}
