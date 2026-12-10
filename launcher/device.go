package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// PlatformService manages device hardware discovery and audio controls.
// Battery, backlight, suspend and the lid live in power.go; display probing
// moves to the video domain in a later step.
type PlatformService struct {
	mu           sync.RWMutex
	volume       int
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
		volume: 100,
	}

	if runtime.GOOS != "linux" {
		return ps
	}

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
	return ps.volume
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
	v := ps.volume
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
	ps.volume = val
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
					ps.volume = val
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
