package platform

import (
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
	"github.com/jheronimus/minime/launcher/logger"
	"github.com/jheronimus/minime/launcher/settings"
)

const (
	// OutputSampleRate is the LPCM rate the whole pipeline runs at: the core
	// resamples to it and the device opens its context at it.
	OutputSampleRate = 48000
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

// errSinkMissing reports that the selected route has no sink on the server.
// That is a property of the board, not a transient failure: some SoCs expose no
// HDMI audio device, so retrying every tick would only repeat the same error
// and keep the codec muted.
var errSinkMissing = errors.New("sink missing")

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

// audioRouteSpec is one output route's policy: its label, the codec mixer
// settings that realize it, whether the codec path stays silent, the sink level
// it owns, and how it recognizes its Pulse sink. Every route decision reads
// this table, so adding a route is one entry plus its place in the priority
// order.
type audioRouteSpec struct {
	label     string
	codec     [][2]string
	muteCodec bool
	// level returns the sink percentage for a saved user level. nil follows the
	// saved level; a set function means the route owns its volume (the TV is
	// pinned at 100, leaving the saved handheld level untouched).
	level func(user int) int
	// sink ranks a lower-case Pulse sink name: 2 exact match, 1 fallback, 0 none.
	sink func(name, btAddr string) int
}

var audioRouteSpecs = [...]audioRouteSpec{
	AudioRouteSpeakers: {
		label: "Speakers",
		codec: speakerOutputs,
		sink:  analogSink,
	},
	AudioRouteHeadphones: {
		label: "Headphones",
		codec: headphoneOutputs,
		sink:  analogSink,
	},
	AudioRouteBluetooth: {
		label:     "Bluetooth",
		codec:     codecMutedOutputs,
		muteCodec: true,
		sink: func(name, btAddr string) int {
			if btAddr != "" && strings.HasPrefix(name, "bluez_output."+strings.ReplaceAll(strings.ToLower(btAddr), ":", "_")) {
				return 2
			}
			if strings.Contains(name, "bluez_output.") {
				return 1
			}
			return 0
		},
	},
	AudioRouteHDMI: {
		label:     "HDMI",
		codec:     codecMutedOutputs,
		muteCodec: true,
		level:     func(int) int { return 100 },
		sink: func(name, _ string) int {
			if strings.Contains(name, "hdmi") {
				return 2
			}
			return 0
		},
	},
}

// analogSink recognizes the codec speaker/headphone sink: any sink that is not
// a Bluetooth or HDMI output.
func analogSink(name, _ string) int {
	if strings.Contains(name, "bluez") || strings.Contains(name, "hdmi") {
		return 0
	}
	return 2
}

// spec returns the route's policy record.
func (r AudioRoute) spec() *audioRouteSpec { return &audioRouteSpecs[r] }

// String returns a short label for logs and notices.
func (r AudioRoute) String() string { return r.spec().label }

// ownsVolume reports whether volume keys and the menu may change this route's
// level. A route that pins its own level (the TV) stands them down.
func (r AudioRoute) ownsVolume() bool { return r.spec().level == nil }

// sinkLevel returns the sink percentage the route wants for a saved user level.
func (r AudioRoute) sinkLevel(user int) int {
	if l := r.spec().level; l != nil {
		return l(user)
	}
	return user
}

// Audio owns the process's single oto context (48 kHz 16-bit stereo), the ALSA
// mixer volume and the output route. On handhelds it runs through PipeWire's
// Pulse compatibility layer, so the graph can move the stream between the
// codec, HDMI and Bluetooth without recreating the context. WirePlumber's ALSA
// ACP management is disabled, so Minime is the only writer of volume and mute.
type Audio struct {
	ctx *oto.Context

	mu           sync.RWMutex
	volumeLevel  int
	mixerControl string
	settings     *settings.SettingsStore
	stopCh       chan struct{}
	closeOnce    sync.Once
	volCh        chan int
	wg           sync.WaitGroup
	// route is the route actually audible right now (the speakers when the
	// selected route has no sink). The volume worker and the volume keys read
	// its policy without the mutex.
	route atomic.Int32

	// Route state. notify is wired once the app shell exists; route toasts
	// then fire from the loop goroutine. appliedRoute is the selected target,
	// kept even when the sink was missing so the loop does not retry forever.
	notify       func(Notice)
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
func NewAudio(settings *settings.SettingsStore, notify func(Notice)) (*Audio, error) {
	a := &Audio{
		stopCh:      make(chan struct{}),
		volCh:       make(chan int, 1),
		wake:        make(chan struct{}, 1),
		volumeLevel: 100,
		notify:      notify,
		settings:    settings,
	}
	// The playback context is only needed for generated interface sounds. The
	// sink volume runs over its own Pulse client and works whether or not the
	// device ever opens, so a stalled output must not take volume down with it:
	// that turned a TV reconfiguration into a launcher whose volume was dead.
	ctx, err := openAudioContext()
	if err != nil {
		fmt.Fprintf(os.Stderr, "audio: output unavailable, volume only: %v\n", err)
	}
	a.ctx = ctx
	// -1 means the evdev jack switch has not reported yet, so the ALSA probe
	// supplies the initial jack state.
	a.hpSignal.Store(-1)

	a.probeAudioMixer()
	// The worker is what applies levels to the sink, which is the only stage
	// that exists on a Pulse route. Gating it on an amixer control would leave
	// boards without one, and every HDMI route, unable to set a level at all.
	a.wg.Go(a.volumeWorker)
	if HotkeyLog() {
		fmt.Fprintf(os.Stderr, "audio: mixerControl=%q\n", a.mixerControl)
		if a.mixerControl == "" {
			fmt.Fprintln(os.Stderr, "audio: no mixer control found — volume keys will not change audio")
		}
	}
	// Switch the codec's fixed output stages on before the first interface
	// sound. Route application owns the per-route mixer settings and the sink
	// level afterwards.
	unmuteCodecOutputs()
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
func (a *Audio) SetNotify(f func(Notice)) { a.notify = f }

// RestoreVolume applies the persisted level once at boot, leaving the sink
// write to route application. With no saved level the default is 100%. Unlike
// setVolume it writes neither the store nor an OSD: boot restore stays silent.
func (a *Audio) RestoreVolume(level int) {
	a.mu.Lock()
	a.volumeLevel = max(0, min(100, level))
	a.mu.Unlock()
}

// openAudioContext creates the process's single oto context. The application name is how the PipeWire routing code finds this process's sink inputs.
func openAudioContext() (*oto.Context, error) {
	logger.Stage("audio.context.begin")
	ctx, ready, err := oto.NewContext(&oto.NewContextOptions{
		SampleRate:      OutputSampleRate,
		ChannelCount:    2,
		Format:          oto.FormatSignedInt16LE,
		ApplicationName: "minime",
	})
	if err != nil {
		return nil, err
	}
	logger.Stage("audio.context.created")
	// The device can accept the connection and then never finish opening (seen
	// on a TV output when the sink is reconfigured). Waiting is unbounded policy
	// the launcher cannot afford: a bounded wait keeps boot moving and leaves
	// volume control usable.
	select {
	case <-ready:
		logger.Stage("audio.context.ready")
	case <-time.After(5 * time.Second):
		return nil, errors.New("output device did not open")
	}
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
	p.SetBufferSize(OutputSampleRate * 4 * audioPlayerBufferMS / 1000)
	return p
}

// --- Mixer volume ---

// volume returns the audio volume percentage (0-100).
func (a *Audio) volume() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.volumeLevel
}

// AddVolume moves the volume by delta percent, clamped to 0-100, and shows the
// volume pill when the level actually moved. It reports whether it did. A route
// that owns its own level (a TV) ignores the request entirely, so the keys never
// fight the remote.
func (a *Audio) AddVolume(delta int) bool {
	if !AudioRoute(a.route.Load()).ownsVolume() {
		return false
	}
	return a.setVolume(a.volume()+delta, true)
}

// kick delivers a wake token without blocking.
func kick(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// queueLevel coalesces a pending mixer write so only the newest level runs.
func (a *Audio) queueLevel(v int) {
	select {
	case <-a.volCh:
	default:
	}
	select {
	case a.volCh <- v:
	default:
	}
}

// setVolume applies val (0-100) to the mixer and the saved settings. Only a
// user-facing move shows the pill: boot restore and route changes stay silent,
// so they never flash an OSD the player did not ask for.
func (a *Audio) setVolume(val int, announce bool) bool {
	val = max(0, min(100, val))

	a.mu.Lock()
	changed := a.volumeLevel != val
	a.volumeLevel = val
	store := a.settings
	a.queueLevel(val)
	a.mu.Unlock()

	if store != nil {
		_ = store.Update(func(s *settings.Settings) {
			s.Volume = new(val)
		})
	}
	if announce && changed && a.notify != nil {
		a.notify(Hardware(IconVolume, "Volume", val, 100))
	}
	return changed
}

// volumeWorker applies coalesced volume levels to the mixer. It reads a.mixerControl without the mutex: probeAudioMixer sets it once during initialization, before the worker starts, and it is never written again.
func (a *Audio) volumeWorker() {
	for {
		select {
		case <-a.stopCh:
			return
		case v := <-a.volCh:
			a.applyMixerVolume(v)
		}
	}
}

// applyMixerVolume applies one level to the audible output. When PipeWire's
// Pulse server is up it owns the hardware volume, so the sink is the only stage
// this writes: driving the codec's raw controls underneath a running sound
// server takes the card's controls away from PipeWire mid-stream, which is
// audible as a dropout on every step. The raw mixer is the fallback for setups
// without the Pulse compatibility layer, and only then. It names the codec card
// explicitly because the default control device is PipeWire's own ctl, which
// exposes only its virtual Master and would swallow every hardware write.
func (a *Audio) applyMixerVolume(v int) {
	if v > 0 {
		if a.pulse.setVolume(v) == nil {
			return
		}
	} else if a.pulse.setMuted(true) == nil {
		return
	}
	// Only the raw codec path is silenced while another route owns the
	// output: the sink write above is the live route's volume, whatever it is.
	if AudioRoute(a.route.Load()).spec().muteCodec {
		return
	}

	codec := soundCards()
	if v > 0 {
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
	// the audible residue at level 0. Drive every stage down and switch it off.
	amixer(codec, "sset", a.mixerControl, "0%")
	amixer(codec, "sset", a.mixerControl, "mute")
	amixer(codec, "sset", "DAC", "0%")
	amixer(codec, "sset", "DAC", "mute")
	amixer(codec, "sset", "Speaker", "mute")
	amixer(codec, "sset", "Speaker Amp", "mute")
}

// probeAudioMixer discovers the mixer control via amixer on the codec card — the default control device is PipeWire's ctl and only knows its virtual Master. The card layout differs between the supported SoCs (Line Out on H700, Master on RK3566), so try the known controls in order rather than pinning one per board.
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
}

// amixerQuery runs a read-only amixer command against the codec card.
func amixerQuery(args ...string) ([]byte, error) {
	if codec := soundCards(); codec >= 0 {
		args = append([]string{"-c", strconv.Itoa(codec)}, args...)
	}
	return exec.Command("amixer", args...).Output()
}

// unmuteCodecOutputs switches the codec's fixed output stages on at boot.
// Route application owns the per-route path controls (Speaker, Playback Path,
// Headphone) after that. The codec card is named explicitly because the
// default control device is PipeWire's ctl, which has no hardware switches.
func unmuteCodecOutputs() {
	codec := soundCards()
	for _, s := range []string{"Speaker", "DAC", "Line Out"} {
		amixer(codec, "sset", s, "on")
	}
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
	card := soundCards()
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
	hp := a.hpProbe.Load()
	if v := a.hpSignal.Load(); v >= 0 {
		hp = v == 1
	}
	route := chooseAudioRoute(hp, btAudio, hdmiFn != nil && hdmiFn())

	a.mu.Lock()
	if a.hasApplied && route == a.appliedRoute && btAddr == a.appliedBT {
		a.mu.Unlock()
		return
	}
	toast := a.hasApplied && route != a.appliedRoute
	a.appliedRoute, a.appliedBT, a.hasApplied = route, btAddr, true
	a.mu.Unlock()

	// Route the Pulse streams first: the route is only audible once the sink
	// move succeeds. A board with no sink for the requested route falls back to
	// the speakers without retrying every tick.
	effective := route
	switch err := a.pulse.route(route, btAddr); {
	case errors.Is(err, errSinkMissing):
		fmt.Fprintf(os.Stderr, "audio: %s unavailable, using speakers\n", route)
		effective = AudioRouteSpeakers
	case err != nil:
		fmt.Fprintf(os.Stderr, "audio: route to %s: %v\n", route, err)
		a.mu.Lock()
		a.hasApplied = false
		a.mu.Unlock()
		return
	}

	a.route.Store(int32(effective))
	spec := effective.spec()
	codec := soundCards()
	for _, s := range spec.codec {
		amixer(codec, "sset", s[0], s[1])
	}
	// Apply the route's own sink level directly, without touching the saved
	// user level: HDMI pins full scale, every other route follows the saved
	// handheld level, which stays untouched for when the TV comes off.
	a.queueLevel(effective.sinkLevel(a.volume()))
	if toast && a.notify != nil {
		a.notify(Notice{Icon: IconVolume, Title: "Audio output", Subtitle: effective.String(), Placement: PlacementTopLeft})
	}
}

// soundCards returns the codec card index, or -1.
func soundCards() int {
	codec := -1
	data, err := os.ReadFile("/proc/asound/cards")
	if err != nil {
		return -1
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
		if !strings.Contains(strings.ToLower(line), "hdmi") && codec < 0 {
			codec = n
		}
	}
	return codec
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

// Codec mixer settings that realize the wired routes: every path switches off
// the stages it does not use, and the Bluetooth/HDMI routes leave the codec
// silent.
var speakerOutputs = [][2]string{
	{"Internal Speakers", "on"},
	{"Internal Speakers", "unmute"},
	{"Speaker", "unmute"},
	{"Speaker Amp", "unmute"},
	{"Playback Path", "SPK"},
	{"Playback Mux", "HP"},
}

var headphoneOutputs = [][2]string{
	{"Internal Speakers", "off"},
	{"Internal Speakers", "mute"},
	{"Speaker", "mute"},
	{"Speaker Amp", "mute"},
	{"Headphone", "unmute"},
	{"Playback Path", "HP_NO_MIC"},
}

var codecMutedOutputs = [][2]string{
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
		return fmt.Errorf("no %s sink: %w", route, errSinkMissing)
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

// chooseSink picks the sink name that matches the route: the route's own
// matcher ranks an exact match over a fallback (Bluetooth by address over any
// bluez sink).
func chooseSink(names []string, route AudioRoute, btAddr string) string {
	match := route.spec().sink
	var fallback string
	for _, name := range names {
		switch match(strings.ToLower(name), btAddr) {
		case 2:
			return name
		case 1:
			if fallback == "" {
				fallback = name
			}
		}
	}
	return fallback
}
