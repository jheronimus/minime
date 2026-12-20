// video.go is the display domain: the panel's DRM mode, HDMI presence and
// hotplug policy, internal-panel DPMS, the TV layout, and the re-exec request.
package platform

import (
	"fmt"
	"image"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
)

// --- Display domain ---
//
// Video owns every display output decision: the panel's DRM mode, HDMI
// presence, the internal-panel DPMS and the TV layout. HDMI transitions are
// polled here on the same one-second cadence the monitor loop used; nobody
// else reads /sys/class/drm.

// VideoDeps carries the narrow outputs the display domain needs from the app:
// video owns when, the app owns how. Every field is optional.
type VideoDeps struct {
	// OnLayout applies the browser and canvas consequences of a mode switch.
	OnLayout func(on bool)
	// Reexec requests the re-exec that lets Ebiten's GBM backend pick the
	// new connector. Only called on Linux.
	Reexec func()
	// Notify shows an OSD notice.
	Notify func(Notice)
	// PanelOn switches the internal panel's backlight with the connector, so a
	// TV output leaves the handheld dark instead of lit behind a blanked LCD.
	PanelOn func(on bool)
}

// Video holds the display domain's state and runs the HDMI poll loop.
type Video struct {
	mu     sync.RWMutex
	hdmi   bool
	panelW int
	panelH int

	deps      VideoDeps
	stopCh    chan struct{}
	closeOnce sync.Once

	// canvas is the logical surface the UI is composed into before it is scaled
	// to a TV output. Launcher-only: it lives here because the display domain
	// owns every output decision, including this one.
	canvas *ebiten.Image
}

// UIPresent composes the launcher UI and puts it on screen for the current
// output. On the handheld the UI draws straight to the screen at its native
// size; on a TV it is composed into a logical canvas shaped like the output and
// scaled up uniformly, so the launcher fills the frame whatever the display's
// aspect is and a running game stays at the core's resolution behind the
// overlay layers.
func (v *Video) UIPresent(screen *ebiten.Image, draw func(*ebiten.Image)) {
	if !v.HDMI() {
		draw(screen)
		return
	}
	out := screen.Bounds()
	cw, ch := canvasSize(out)
	if v.canvas == nil || v.canvas.Bounds().Dx() != cw || v.canvas.Bounds().Dy() != ch {
		if v.canvas != nil {
			v.canvas.Deallocate()
		}
		v.canvas = ebiten.NewImage(cw, ch)
	}
	v.canvas.Clear()
	draw(v.canvas)

	scale := float64(out.Dy()) / float64(ch)
	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
	opts.GeoM.Scale(scale, scale)
	screen.DrawImage(v.canvas, opts)
}

// canvasSize is the logical surface the launcher UI is composed into for a TV
// output: DefaultHeight tall, with the output's aspect ratio. Matching the
// output means the scale is uniform with no bars around it, and the layout sees
// the shape the display actually has, so a 3:2 or 16:9 panel needs no special
// case. The width rounds up so the canvas' linear-scaled edge cannot fall a
// fraction of a pixel short and leave the previous frame showing through.
func canvasSize(out image.Rectangle) (int, int) {
	if out.Dx() <= 0 || out.Dy() <= 0 {
		return DefaultWidth, DefaultHeight
	}
	h := DefaultHeight
	w := (out.Dx()*h + out.Dy() - 1) / out.Dy()
	if w < 1 {
		return DefaultWidth, DefaultHeight
	}
	return w, h
}

// NewVideo probes the panel mode and HDMI presence, applies the boot-time DPMS and window layout, and starts the HDMI poll loop.
func NewVideo(deps VideoDeps) *Video {
	v := &Video{deps: deps, stopCh: make(chan struct{})}
	v.panelW, v.panelH = probePanelMode()
	v.hdmi = detectHDMI()
	v.setInternalDPMS(!v.hdmi)
	v.SetHDMIMode(v.hdmi)
	go v.loop()
	return v
}

// Close stops the HDMI poll loop and releases the TV canvas.
func (v *Video) Close() {
	v.closeOnce.Do(func() { close(v.stopCh) })
	if v.canvas != nil {
		v.canvas.Deallocate()
		v.canvas = nil
	}
}

// HDMI reports whether a TV/monitor is connected.
func (v *Video) HDMI() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.hdmi
}

// loop polls HDMI presence once a second and applies each transition.
func (v *Video) loop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-v.stopCh:
			return
		case <-ticker.C:
			v.pollHDMI()
		}
	}
}

// pollHDMI applies a hotplug transition: DPMS on the internal panel, the TV layout, the toast, and the re-exec that makes Ebiten rescan connectors.
func (v *Video) pollHDMI() {
	next := detectHDMI()
	v.mu.Lock()
	if next == v.hdmi {
		v.mu.Unlock()
		return
	}
	v.hdmi = next
	v.mu.Unlock()

	v.setInternalDPMS(!next)
	v.SetHDMIMode(next)
	if v.deps.Notify != nil {
		if next {
			v.deps.Notify(Notice{Icon: IconCheck, Title: "HDMI connected",
				Subtitle: "720p · Internal screen off", Placement: PlacementTopLeft})
		} else {
			v.deps.Notify(Notice{Title: "HDMI disconnected", Placement: PlacementTopLeft})
		}
	}
	if v.deps.Reexec != nil {
		v.deps.Reexec()
	}
}

// SetHDMIMode switches the launcher between the handheld layout and the scaled TV layout and asks the window for the matching output size.
func (v *Video) SetHDMIMode(on bool) {
	if on {
		ebiten.SetWindowSize(HDMIWidth, HDMIHeight)
	} else {
		v.mu.RLock()
		w, h := v.panelW, v.panelH
		v.mu.RUnlock()
		if w <= 0 || h <= 0 {
			w, h = DefaultWidth, DefaultHeight
		}
		ebiten.SetWindowSize(w, h)
	}
	if v.deps.OnLayout != nil {
		v.deps.OnLayout(on)
	}
}

// PanelSize returns the panel's native DRM mode, or the launcher default if no connected connector reported one.
func (v *Video) PanelSize() (int, int) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.panelW > 0 && v.panelH > 0 {
		return v.panelW, v.panelH
	}
	return DefaultWidth, DefaultHeight
}

// probePanelMode reads the first connected DRM connector's preferred mode.
func probePanelMode() (int, int) {
	drmDirs, err := filepath.Glob("/sys/class/drm/card*-*")
	if err != nil {
		return 0, 0
	}

	for _, dir := range drmDirs {
		status, _ := ReadTrimmed(filepath.Join(dir, "status"))
		if status != "connected" {
			continue
		}
		if modeStr, err := ReadTrimmed(filepath.Join(dir, "modes")); err == nil && modeStr != "" {
			firstMode, _, _ := strings.Cut(modeStr, "\n")
			if wStr, hStr, ok := strings.Cut(firstMode, "x"); ok {
				w, _ := strconv.Atoi(wStr)
				h, _ := strconv.Atoi(hStr)
				if w > 0 && h > 0 {
					return w, h
				}
			}
		}
		break
	}
	return 0, 0
}

// detectHDMI reports whether any DRM connector named HDMI is connected.
func detectHDMI() bool {
	matches, _ := filepath.Glob("/sys/class/drm/card*-*/status")
	for _, path := range matches {
		base := filepath.Base(filepath.Dir(path))
		if !strings.Contains(strings.ToUpper(base), "HDMI") {
			continue
		}
		if status, err := ReadTrimmed(path); err == nil && status == "connected" {
			return true
		}
	}
	return false
}

// internalConnectorStatuses returns the sysfs status paths of the DRM
// connectors that are not HDMI, i.e. the handheld's internal panels.
func internalConnectorStatuses() []string {
	matches, _ := filepath.Glob("/sys/class/drm/card*-*/status")
	var out []string
	for _, path := range matches {
		base := filepath.Base(filepath.Dir(path))
		if !strings.Contains(strings.ToUpper(base), "HDMI") {
			out = append(out, path)
		}
	}
	return out
}

// setInternalDPMS powers the internal panel off while HDMI is the display and
// back on afterwards, leaving the HDMI connector alone. Blanking the connector
// also has to switch the backlight off: a connector at dpms=off still leaves
// its backlight lit, and a lit backlight behind a blanked LCD reads as a full
// white screen. The backlight belongs to the power domain, so it is reached
// through the dep rather than written here.
func (v *Video) setInternalDPMS(on bool) {
	value := "off\n"
	if on {
		value = "on\n"
	}
	for _, path := range internalConnectorStatuses() {
		status, err := ReadTrimmed(path)
		if err != nil || status != "connected" {
			continue
		}
		_ = os.WriteFile(filepath.Join(filepath.Dir(path), "dpms"), []byte(value), 0644)
	}
	if v.deps.PanelOn != nil {
		v.deps.PanelOn(on)
	}
}

// prepareDisplayOutput makes Ebiten's GBM backend choose the TV when HDMI is present. Ebiten opens the first connected DRM connector, and the internal panel is always connector 0. This kernel exposes a writable connector status ("off"/"detect"), so the internal connector can be hidden from the backend without patching Ebiten. It is also called on the re-exec after a hotplug.
func PrepareDisplayOutput() {
	hdmi := detectHDMI()
	for _, path := range internalConnectorStatuses() {
		base := filepath.Base(filepath.Dir(path))
		status, err := ReadTrimmed(path)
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

// Default window size used when the display cannot be probed and no game
// session overrides the layout.
const (
	// DefaultWidth/DefaultHeight is the handheld panel the launcher assumes
	// when the display cannot be probed.
	DefaultWidth  = 640
	DefaultHeight = 480
	// HDMIWidth/HDMIHeight is the TV output the launcher asks for. The logical
	// UI canvas is shaped like whatever the output turns out to be (see
	// canvasSize), so these only set the window request and the splash cap, while
	// gameplay keeps the core's own resolution.
	HDMIWidth  = 1280
	HDMIHeight = 720
)
