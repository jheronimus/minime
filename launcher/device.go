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

	"github.com/hajimehoshi/ebiten/v2"
)

// SystemState holds a snapshot of detected hardware capabilities.
type SystemState struct {
	DisplayWidth  int
	DisplayHeight int
	Volume        int // 0-100
}

// PlatformService manages device hardware discovery and audio controls.
// Battery, backlight, suspend and the lid live in power.go; display probing
// moves to the video domain in a later step.
type PlatformService struct {
	mu           sync.RWMutex
	state        SystemState
	mixerControl string
	settings     *SettingsStore
	stopCh       chan struct{}
	closeOnce    sync.Once
	volCh        chan int
	wg           sync.WaitGroup

	// codecMuted is set by the device service while Bluetooth or HDMI owns
	// the output, so volume changes never unmute the silent codec path.
	codecMuted atomic.Bool
}

// NewPlatformService initializes hardware discovery and background monitoring.
func NewPlatformService() *PlatformService {
	ps := &PlatformService{
		stopCh: make(chan struct{}),
		volCh:  make(chan int, 1),
		state: SystemState{
			DisplayWidth:  640,
			DisplayHeight: 480,
			Volume:        100,
		},
	}

	if runtime.GOOS != "linux" {
		return ps
	}

	ps.probeDisplay()
	ps.probeAudioMixer()

	if ps.mixerControl != "" {
		ps.wg.Go(ps.volumeWorker)
	}

	if hotkeyLog() {
		fmt.Fprintf(os.Stderr, "device: mixerControl=%q\n", ps.mixerControl)
		if ps.mixerControl == "" {
			fmt.Fprintln(os.Stderr, "device: no mixer control found — volume keys will not change audio")
		}
	}

	return ps
}

// State returns a consistent snapshot of the current hardware status.
func (ps *PlatformService) State() SystemState {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.state
}

// Close terminates background sysfs polling and volume workers.
func (ps *PlatformService) Close() error {
	ps.closeOnce.Do(func() {
		close(ps.stopCh)
	})
	ps.wg.Wait()
	return nil
}

// Volume returns the audio volume percentage (0-100).
func (ps *PlatformService) Volume() int {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.state.Volume
}

// BindSettings restores the persisted volume (if set) and saves future changes.
func (ps *PlatformService) BindSettings(s *SettingsStore) {
	if s == nil {
		return
	}
	if v := s.Snapshot().Volume; v != nil {
		ps.SetVolume(*v)
	}
	ps.mu.Lock()
	ps.settings = s
	ps.mu.Unlock()
}

// SetCodecMuted keeps the codec path silent while Bluetooth or HDMI is the
// active output, even if the volume rocker runs while they are connected.
func (ps *PlatformService) SetCodecMuted(on bool) {
	ps.codecMuted.Store(on)
}

// ReapplyVolume pushes the current level back to the mixer, used after the
// codec path is re-enabled following a Bluetooth/HDMI route.
func (ps *PlatformService) ReapplyVolume() {
	ps.mu.Lock()
	ctrl := ps.mixerControl
	v := ps.state.Volume
	if runtime.GOOS == "linux" && ctrl != "" {
		select {
		case <-ps.volCh:
		default:
		}
		ps.volCh <- v
	}
	ps.mu.Unlock()
}

// SetVolume updates the audio volume (0-100) and synchronizes with the ALSA mixer.
func (ps *PlatformService) SetVolume(val int) {
	val = max(0, min(100, val))

	ps.mu.Lock()
	ps.state.Volume = val
	ctrl := ps.mixerControl
	settings := ps.settings
	if runtime.GOOS == "linux" && ctrl != "" {
		// Coalesce pending updates so rapid key presses apply only the latest level in order.
		select {
		case <-ps.volCh:
		default:
		}
		ps.volCh <- val
	}
	ps.mu.Unlock()

	if settings != nil {
		_ = settings.Update(func(s *Settings) {
			s.Volume = new(val)
		})
	}
}

// volumeWorker applies coalesced volume levels to the mixer. It reads
// ps.mixerControl without the mutex: probeAudioMixer sets it once during
// initialization, before the worker starts, and it is never written again.
func (ps *PlatformService) volumeWorker() {
	for {
		select {
		case <-ps.stopCh:
			return
		case v := <-ps.volCh:
			if ps.codecMuted.Load() {
				continue
			}
			if v > 0 {
				_ = exec.Command("amixer", "-q", "sset", ps.mixerControl, strconv.Itoa(v)+"%", "unmute").Run()
				_ = exec.Command("amixer", "-q", "sset", "DAC", "unmute").Run()
				_ = exec.Command("amixer", "-q", "sset", "Speaker", "unmute").Run()
				continue
			}
			// Zero means silence, not merely a muted main control: the codec
			// path can still pass audio through DAC and Speaker at their last
			// gain, which is the audible residue at level 0. Drive every stage
			// down and switch it off.
			_ = exec.Command("amixer", "-q", "sset", ps.mixerControl, "0%").Run()
			_ = exec.Command("amixer", "-q", "sset", ps.mixerControl, "mute").Run()
			_ = exec.Command("amixer", "-q", "sset", "DAC", "0%").Run()
			_ = exec.Command("amixer", "-q", "sset", "DAC", "mute").Run()
			_ = exec.Command("amixer", "-q", "sset", "Speaker", "mute").Run()
			_ = exec.Command("amixer", "-q", "sset", "Speaker Amp", "mute").Run()
		}
	}
}

// VolumeLevel reports the volume on the 0-10 scale the menus use.
func (ps *PlatformService) VolumeLevel() int {
	return min(10, (ps.Volume()+5)/10)
}

// SetVolumeLevel sets the volume from the 0-10 menu scale.
func (ps *PlatformService) SetVolumeLevel(level int) {
	ps.SetVolume(max(0, min(10, level)) * 10)
}

// AdjustVolume steps the audio volume up or down by 5%.
func (ps *PlatformService) AdjustVolume(increase bool) {
	step := 5
	if !increase {
		step = -5
	}
	ps.SetVolume(ps.Volume() + step)
}

// unmuteCodecOutputs switches the codec's output stages on after the audio
// server has configured the card. PipeWire's UCM route writes the Speaker
// DAPM switch off while it probes the device, which leaves the sink running
// with no audible output; the init script's earlier amixer call runs before
// that and is overwritten. Both the default card and card 0 are tried because
// the UCM and direct ALSA control namespaces differ.
func unmuteCodecOutputs() {
	if runtime.GOOS != "linux" {
		return
	}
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

// applyPulseSinkVolume makes the launcher's saved volume authoritative after
// PipeWire has restored its own sink level. PipeWire owns the hardware volume
// control, so writing amixer before it starts is overwritten.
func applyPulseSinkVolume(settings *SettingsStore) {
	if runtime.GOOS != "linux" {
		return
	}
	vol := 100
	if settings != nil {
		if v := settings.Snapshot().Volume; v != nil {
			vol = max(0, min(100, *v))
		}
	}
	_ = exec.Command("pactl", "set-sink-mute", "@DEFAULT_SINK@", "0").Run()
	_ = exec.Command("pactl", "set-sink-volume", "@DEFAULT_SINK@", fmt.Sprintf("%d%%", vol)).Run()
}

// Sysfs probing and monitoring

func (ps *PlatformService) probeDisplay() {
	drmDirs, err := filepath.Glob("/sys/class/drm/card*-*")
	if err != nil || len(drmDirs) == 0 {
		return
	}

	for _, dir := range drmDirs {
		status, _ := readTrimmed(filepath.Join(dir, "status"))
		if status != "connected" {
			continue
		}

		if modeStr, err := readTrimmed(filepath.Join(dir, "modes")); err == nil && modeStr != "" {
			firstMode, _, _ := strings.Cut(modeStr, "\n")
			if wStr, hStr, ok := strings.Cut(firstMode, "x"); ok {
				w, _ := strconv.Atoi(wStr)
				h, _ := strconv.Atoi(hStr)
				if w > 0 && h > 0 {
					ps.mu.Lock()
					ps.state.DisplayWidth = w
					ps.state.DisplayHeight = h
					ps.mu.Unlock()
				}
			}
		}
		break
	}
}

func (ps *PlatformService) probeAudioMixer() {
	// Discover the mixer control via amixer. The card layout differs between
	// the supported SoCs (Line Out on H700, Master on RK3566), so try the known
	// controls in order rather than pinning one per board.
	if out, err := exec.Command("amixer", "scontrols").Output(); err == nil {
		str := string(out)
		for _, candidate := range []string{"Line Out", "Master", "Playback", "Speaker"} {
			if strings.Contains(str, "'"+candidate+"'") {
				ps.mixerControl = candidate
				break
			}
		}
	}

	// 3. Query initial volume percentage
	if ps.mixerControl != "" {
		if out, err := exec.Command("amixer", "sget", ps.mixerControl).Output(); err == nil {
			_, rest, ok := strings.Cut(string(out), "[")
			pct, _, found := strings.Cut(rest, "%]")
			if ok && found {
				if val, err := strconv.Atoi(strings.TrimSpace(pct)); err == nil {
					ps.mu.Lock()
					ps.state.Volume = val
					ps.mu.Unlock()
				}
			}
		}
	}
}

func readTrimmed(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// prepareDisplayOutput makes Ebiten's GBM backend choose the TV when HDMI is
// present. Ebiten opens the first connected DRM connector, and the internal
// panel is always connector 0. This kernel exposes a writable connector status
// ("off"/"detect"), so the internal connector can be hidden from the backend
// without patching Ebiten. It is also called on the re-exec after a hotplug.
func prepareDisplayOutput() {
	if runtime.GOOS != "linux" {
		return
	}
	hdmi := detectHDMI()
	matches, _ := filepath.Glob("/sys/class/drm/card*-*/status")
	for _, path := range matches {
		base := filepath.Base(filepath.Dir(path))
		if strings.Contains(strings.ToUpper(base), "HDMI") {
			continue
		}
		status, err := readTrimmed(path)
		if err != nil {
			continue
		}
		dpms := filepath.Join(filepath.Dir(path), "dpms")
		switch {
		case hdmi && status == "connected":
			// Hide the internal panel from Ebiten's connector scan.
			if err := os.WriteFile(path, []byte("off\n"), 0644); err != nil {
				fmt.Fprintf(os.Stderr, "display: hide %s: %v\n", base, err)
			}
			_ = os.WriteFile(dpms, []byte("off\n"), 0644)
		case !hdmi:
			// Restore normal detection and power so the handheld works again
			// after a TV was unplugged and the launcher re-executed.
			if err := os.WriteFile(path, []byte("detect\n"), 0644); err != nil {
				fmt.Fprintf(os.Stderr, "display: restore %s: %v\n", base, err)
			}
			_ = os.WriteFile(dpms, []byte("on\n"), 0644)
		}
	}
}

// setHDMIMode switches the launcher between the handheld layout and the
// scaled TV layout and asks the window for 720p output.
func (a *app) setHDMIMode(on bool) {
	if a.browser != nil {
		a.browser.SetHDMIMode(on)
	}
	if on {
		ebiten.SetWindowSize(hdmiWidth, hdmiHeight)
		return
	}
	w, h := defaultWidth, defaultHeight
	if a.platform != nil {
		st := a.platform.State()
		if st.DisplayWidth > 0 && st.DisplayHeight > 0 {
			w, h = st.DisplayWidth, st.DisplayHeight
		}
	}
	ebiten.SetWindowSize(w, h)
}
