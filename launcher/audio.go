package main

import (
	"encoding/binary"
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
	volume       int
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
}

// NewAudio initializes the audio output device, the mixer and the persisted volume level. The launcher may start before PipeWire, so callers retry when this fails instead of failing the whole boot.
func NewAudio(settings *SettingsStore, notify func(NoticeOptions)) (*Audio, error) {
	a := &Audio{
		stopCh:   make(chan struct{}),
		volCh:    make(chan int, 1),
		wake:     make(chan struct{}, 1),
		volume:   100,
		notify:   notify,
		settings: settings,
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
	applyPulseSinkVolume(settings)
	a.restoreVolume()
	return a, nil
}

// Close terminates the volume worker. Safe to call more than once.
func (a *Audio) Close() error {
	a.closeOnce.Do(func() { close(a.stopCh) })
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
		a.SetVolume(*v)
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

// Volume returns the audio volume percentage (0-100).
func (a *Audio) Volume() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.volume
}

// SetCodecMuted keeps the codec path silent while Bluetooth or HDMI is the active output, even if the volume rocker runs while they are connected.
func (a *Audio) SetCodecMuted(on bool) { a.codecMuted.Store(on) }

// ReapplyVolume pushes the current level back to the mixer, used after the codec path is re-enabled following a Bluetooth/HDMI route.
func (a *Audio) ReapplyVolume() {
	a.mu.Lock()
	ctrl := a.mixerControl
	v := a.volume
	if ctrl != "" {
		select {
		case <-a.volCh:
		default:
		}
		a.volCh <- v
	}
	a.mu.Unlock()
}

// SetVolume updates the audio volume (0-100) and synchronizes with the ALSA mixer.
func (a *Audio) SetVolume(val int) {
	val = max(0, min(100, val))

	a.mu.Lock()
	a.volume = val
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
}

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

// applyMixerVolume applies one level to the audible output. PipeWire owns the hardware volume while its Pulse server is up — the raw mixer controls it exposes either do not track the sink or are overwritten — so the sink gets the level first; the raw mixer writes stay as the fallback for setups without the Pulse compatibility layer.
func (a *Audio) applyMixerVolume(v int) {
	if v > 0 {
		_ = exec.Command("pactl", "set-sink-mute", "@DEFAULT_SINK@", "0").Run()
		_ = exec.Command("pactl", "set-sink-volume", "@DEFAULT_SINK@", strconv.Itoa(v)+"%").Run()
		_ = exec.Command("amixer", "-q", "sset", a.mixerControl, strconv.Itoa(v)+"%", "unmute").Run()
		_ = exec.Command("amixer", "-q", "sset", "DAC", "unmute").Run()
		_ = exec.Command("amixer", "-q", "sset", "Speaker", "unmute").Run()
		return
	}
	// Zero means silence, not merely a muted main control: the codec path can
	// still pass audio through DAC and Speaker at their last gain, which is
	// the audible residue at level 0. Drive every stage down and switch it
	// off.
	_ = exec.Command("pactl", "set-sink-mute", "@DEFAULT_SINK@", "1").Run()
	_ = exec.Command("amixer", "-q", "sset", a.mixerControl, "0%").Run()
	_ = exec.Command("amixer", "-q", "sset", a.mixerControl, "mute").Run()
	_ = exec.Command("amixer", "-q", "sset", "DAC", "0%").Run()
	_ = exec.Command("amixer", "-q", "sset", "DAC", "mute").Run()
	_ = exec.Command("amixer", "-q", "sset", "Speaker", "mute").Run()
	_ = exec.Command("amixer", "-q", "sset", "Speaker Amp", "mute").Run()
}

// VolumeLevel reports the volume on the 0-10 scale the menus use.
func (a *Audio) VolumeLevel() int {
	return min(10, (a.Volume()+5)/10)
}

// SetVolumeLevel sets the volume from the 0-10 menu scale and shows the volume pill.
func (a *Audio) SetVolumeLevel(level int) {
	a.SetVolume(max(0, min(10, level)) * 10)
	a.notifyVolume()
}

// AdjustVolume steps the audio volume up or down by 5% and shows the volume pill.
func (a *Audio) AdjustVolume(increase bool) {
	step := 5
	if !increase {
		step = -5
	}
	a.SetVolume(a.Volume() + step)
	a.notifyVolume()
}

// notifyVolume shows the volume OSD pill. Only the user-facing mutators above
// call it; SetVolume stays silent so boot restore and route changes do not
// flash the pill.
func (a *Audio) notifyVolume() {
	if a.notify != nil {
		a.notify(NoticeOptions{
			Icon:      IconVolume,
			Title:     "Volume",
			Value:     a.Volume(),
			Max:       100,
			Placement: noticeTopLeft,
		})
	}
}

// probeAudioMixer discovers the mixer control via amixer. The card layout differs between the supported SoCs (Line Out on H700, Master on RK3566), so try the known controls in order rather than pinning one per board. The audible level comes from the Pulse sink when it is up; the raw control's percentage is the fallback.
func (a *Audio) probeAudioMixer() {
	if out, err := exec.Command("amixer", "scontrols").Output(); err == nil {
		str := string(out)
		for _, candidate := range []string{"Line Out", "Master", "Playback", "Speaker"} {
			if strings.Contains(str, "'"+candidate+"'") {
				a.mixerControl = candidate
				break
			}
		}
	}
	if v, ok := pulseSinkVolume(); ok {
		a.mu.Lock()
		a.volume = v
		a.mu.Unlock()
		return
	}
	if a.mixerControl != "" {
		if out, err := exec.Command("amixer", "sget", a.mixerControl).Output(); err == nil {
			if v, ok := parseAmixerPercent(string(out)); ok {
				a.mu.Lock()
				a.volume = v
				a.mu.Unlock()
			}
		}
	}
}

// pulseSinkVolume reports the default sink's volume percentage, or ok=false when the Pulse server is unreachable.
func pulseSinkVolume() (int, bool) {
	out, err := exec.Command("pactl", "get-sink-volume", "@DEFAULT_SINK@").Output()
	if err != nil {
		return 0, false
	}
	return parseAmixerPercent(string(out))
}

// parseAmixerPercent reads the leading "[NN%]" of an amixer/pactl volume line.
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

// unmuteCodecOutputs switches the codec's output stages on after the audio server has configured the card. PipeWire's UCM route writes the Speaker DAPM switch off while it probes the device, which leaves the sink running with no audible output; the init script's earlier amixer call runs before that and is overwritten. Both the default card and card 0 are tried because the UCM and direct ALSA control namespaces differ.
func unmuteCodecOutputs() {
	for _, args := range [][]string{
		{"-q", "sset", "Speaker", "on"},
		{"-q", "sset", "DAC", "on"},
		{"-q", "sset", "Line Out", "on"},
		{"-q", "-c", "0", "sset", "Speaker", "on"},
		{"-q", "-c", "0", "sset", "DAC", "on"},
		{"-q", "-c", "0", "sset", "Line Out", "on"},
	} {
		_ = exec.Command("amixer", args...).Run()
	}
}

// applyPulseSinkVolume makes the launcher's saved volume authoritative after PipeWire has restored its own sink level. PipeWire owns the hardware volume control, so writing amixer before it starts is overwritten.
func applyPulseSinkVolume(settings *SettingsStore) {
	vol := 100
	if settings != nil {
		if v := settings.Snapshot().Volume; v != nil {
			vol = max(0, min(100, *v))
		}
	}
	_ = exec.Command("pactl", "set-sink-mute", "@DEFAULT_SINK@", "0").Run()
	_ = exec.Command("pactl", "set-sink-volume", "@DEFAULT_SINK@", fmt.Sprintf("%d%%", vol)).Run()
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
	select {
	case a.wake <- struct{}{}:
	default:
	}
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
	switch route {
	case AudioRouteSpeakers:
		applySpeakerPath(codec)
	case AudioRouteHeadphones:
		applyHeadphonePath(codec)
	default:
		// Bluetooth and HDMI leave the codec silent.
		muteCodec(codec)
	}
	a.SetCodecMuted(route == AudioRouteBluetooth || route == AudioRouteHDMI)
	if route == AudioRouteSpeakers || route == AudioRouteHeadphones {
		// Re-apply the user's level to the codec path that just resumed.
		a.ReapplyVolume()
	}

	if err := routePipeWireAudio(route, btAddr); err != nil {
		fmt.Fprintf(os.Stderr, "audio: route to %s: %v\n", route, err)
		a.mu.Lock()
		a.hasApplied = false
		a.mu.Unlock()
	}
	if toast && a.notify != nil {
		a.notify(NoticeOptions{Icon: IconVolume, Title: "Audio Output", Subtitle: route.String(), Placement: noticeTopLeft})
	}
}

// routePipeWireAudio makes the selected sink the default and moves Minime's existing Pulse streams onto it. PipeWire owns the hardware graph, so this is the only operation needed when the output route changes.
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

// choosePipeWireSink picks the PipeWire sink that matches the route. Bluetooth sinks are named bluez_output.<address with underscores>.<profile>; HDMI and analog sinks carry those words in their ALSA-derived names.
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

// minimeSinkInputs lists PipeWire's Pulse sink-input indexes owned by this process, so a route change moves the game and interface sounds together.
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

func applySpeakerPath(card int) {
	amixer(card, "sset", "Internal Speakers", "on")
	amixer(card, "sset", "Internal Speakers", "unmute")
	amixer(card, "sset", "Speaker", "unmute")
	amixer(card, "sset", "Speaker Amp", "unmute")
	amixer(card, "sset", "Playback Path", "SPK")
	amixer(card, "sset", "Playback Mux", "HP")
}

func applyHeadphonePath(card int) {
	amixer(card, "sset", "Internal Speakers", "off")
	amixer(card, "sset", "Internal Speakers", "mute")
	amixer(card, "sset", "Speaker", "mute")
	amixer(card, "sset", "Speaker Amp", "mute")
	amixer(card, "sset", "Headphone", "unmute")
	amixer(card, "sset", "Playback Path", "HP_NO_MIC")
}

func muteCodec(card int) {
	amixer(card, "sset", "Internal Speakers", "off")
	amixer(card, "sset", "Internal Speakers", "mute")
	amixer(card, "sset", "Speaker", "mute")
	amixer(card, "sset", "Speaker Amp", "mute")
	amixer(card, "sset", "Headphone", "mute")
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
	select {
	case ab.ready <- struct{}{}:
	default:
	}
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
