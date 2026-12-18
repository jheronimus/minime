package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/hajimehoshi/ebiten/v2"
)

// Frame contains a 32-bit RGBA pixel buffer ready for screen presentation.
type Frame struct {
	Width  int
	Height int
	RGBA   []byte
	// FlipY marks the rows as stored bottom-up, which is what a GL readback
	// hands back. The presenter folds it into the draw transform, so nothing on
	// the CPU ever has to reverse them; the consumers that need a top-down image
	// (screenshots, thumbnails) call orientedRGBA instead.
	FlipY bool
}

// orientedRGBA returns pixels in top-down row order. A frame the presenter took
// straight from the GPU is only flipped by the geometry, so the copy is owed to
// whoever needs real rows. Frames already top-down are returned as-is.
func (f Frame) orientedRGBA() []byte {
	if !f.FlipY {
		return f.RGBA
	}
	stride := f.Width * 4
	out := make([]byte, f.Width*f.Height*4)
	for y := range f.Height {
		copy(out[y*stride:(y+1)*stride], f.RGBA[(f.Height-1-y)*stride:(f.Height-y)*stride])
	}
	return out
}

// convertFrame expands a raw Libretro framebuffer into an RGBA frame in dst,
// which must hold width*height*4 bytes.
//
// Cores hand us 16-bit or 32-bit pixels; Ebiten only accepts 8-bit RGBA, so a
// conversion is unavoidable (minarch and Ludo avoid it by uploading the native
// format to GL). The tables turn the 16-bit expand into one lookup and one
// 32-bit store per pixel; the previous per-channel bit-twiddling cost ~2.3 ms
// per frame on the handheld, which was a sixth of the frame budget.
func convertFrame(dest []byte, frameData unsafe.Pointer, width, height, pitch int, pixelFormat uint32) Frame {
	if frameData == nil || width <= 0 || height <= 0 || pitch <= 0 {
		return Frame{}
	}

	sourceBytes := unsafe.Slice((*byte)(frameData), height*pitch)

	switch pixelFormat {
	case PixelFormatRGB565:
		lutOnce.Do(buildRGBATables)
		convert16Bit(dest, sourceBytes, width, height, pitch, &rgba565)
	case PixelFormatXRGB8888:
		convertXRGB8888(dest, sourceBytes, width, height, pitch)
	case PixelFormat0RGB1555:
		lutOnce.Do(buildRGBATables)
		convert16Bit(dest, sourceBytes, width, height, pitch, &rgba1555)
	}

	return Frame{Width: width, Height: height, RGBA: dest[:width*height*4]}
}

var (
	lutOnce  sync.Once
	rgba565  [65536]uint32 // RGB565 -> RGBA8
	rgba1555 [65536]uint32 // 0RGB1555 -> RGBA8
)

func expand5(v uint32) uint32 { return v<<3 | v>>2 }
func expand6(v uint32) uint32 { return v<<2 | v>>4 }

func buildRGBATables() {
	for v := range 65536 {
		r := uint32(v>>11) & 0x1F
		g := uint32(v>>5) & 0x3F
		b := uint32(v) & 0x1F
		rgba565[v] = expand5(r) | expand6(g)<<8 | expand5(b)<<16 | 0xFF000000

		r = uint32(v>>10) & 0x1F
		g = uint32(v>>5) & 0x1F
		b = uint32(v) & 0x1F
		rgba1555[v] = expand5(r) | expand5(g)<<8 | expand5(b)<<16 | 0xFF000000
	}
}

// convert16Bit expands 16-bit pixels through a precomputed RGBA table. The tight row path reads and writes 32 bits at a time, so each pixel is one load, one table lookup and one store.
func convert16Bit(dest, sourceBytes []byte, width, height, pitch int, table *[65536]uint32) {
	out := unsafe.Slice((*uint32)(unsafe.Pointer(&dest[0])), width*height)
	if pitch == width*2 {
		in := unsafe.Slice((*uint16)(unsafe.Pointer(&sourceBytes[0])), width*height)
		for i, v := range in {
			out[i] = table[v]
		}
		return
	}
	for y := range height {
		row := sourceBytes[y*pitch:]
		base := y * width
		for x := range width {
			o := x * 2
			out[base+x] = table[uint16(row[o])|uint16(row[o+1])<<8]
		}
	}
}

// convertXRGB8888 rotates each XRGB word into RGBA in place: the core writes B,G,R,X and Ebiten wants R,G,B,A.
func convertXRGB8888(dest, sourceBytes []byte, width, height, pitch int) {
	out := unsafe.Slice((*uint32)(unsafe.Pointer(&dest[0])), width*height)
	for y := range height {
		row := sourceBytes[y*pitch:]
		base := y * width
		if pitch == width*4 {
			in := unsafe.Slice((*uint32)(unsafe.Pointer(&row[0])), width)
			for x, v := range in {
				out[base+x] = 0xFF000000 | (v&0xFF)<<16 | (v & 0xFF00) | (v>>16)&0xFF
			}
			continue
		}
		for x := range width {
			v := *(*uint32)(unsafe.Pointer(&row[x*4]))
			out[base+x] = 0xFF000000 | (v&0xFF)<<16 | (v & 0xFF00) | (v>>16)&0xFF
		}
	}
}

// frameBuffer takes converted frames from the emulation goroutine to the
// presenter. Three scratch slots cover the three states a frame can be in:
// being filled, waiting for the presenter, and referenced by the frame the
// presenter shows. begin never hands out a slot pending or frame still
// references, so a conversion can never tear a thumbnail or screenshot taken
// from them.
//
// The producer never waits: a frame the display has not collected yet is
// overwritten, so the presenter always shows the newest image and one slow core
// frame costs a repeated picture instead of a stall.
type frameBuffer struct {
	mu          sync.Mutex
	pending     Frame // newest complete frame, waiting for the presenter
	frame       Frame // the frame the presenter currently shows
	pendingSlot int   // scratch index pending aliases, 0 = none (slots are 1-based)
	frameSlot   int   // scratch index frame aliases, 0 = none
	writeSlot   int   // scratch index the producer is filling, 0 = none
	scratch     [3]Frame
	next        int // next scratch candidate, 0-based
}

// begin returns the producer's buffer for a width×height frame. The slot it
// picks is recorded so end can publish the right one; only the producer calls
// begin/end, always paired on the emulation goroutine.
func (b *frameBuffer) begin(width, height int) []byte {
	need := width * height * 4
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.scratch {
		idx := (b.next + i) % len(b.scratch)
		slot := idx + 1
		if slot == b.pendingSlot || slot == b.frameSlot {
			continue
		}
		b.writeSlot = slot
		b.next = (idx + 1) % len(b.scratch)
		if cap(b.scratch[idx].RGBA) < need {
			b.scratch[idx].RGBA = make([]byte, need)
		}
		return b.scratch[idx].RGBA[:need]
	}
	// Unreachable: three slots, at most two referenced. Fall back to the next
	// candidate rather than stall the core.
	idx := b.next
	b.writeSlot = idx + 1
	b.next = (idx + 1) % len(b.scratch)
	if cap(b.scratch[idx].RGBA) < need {
		b.scratch[idx].RGBA = make([]byte, need)
	}
	return b.scratch[idx].RGBA[:need]
}

// end publishes the frame the producer just converted.
func (b *frameBuffer) end(f Frame) {
	b.mu.Lock()
	b.pending = f
	b.pendingSlot = b.writeSlot
	b.writeSlot = 0
	b.mu.Unlock()
}

// take hands the newest frame to the presenter and releases the previous one.
func (b *frameBuffer) take() (Frame, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending.RGBA == nil {
		return Frame{}, false
	}
	b.frame, b.frameSlot = b.pending, b.pendingSlot
	b.pending, b.pendingSlot = Frame{}, 0
	return b.frame, true
}

// shown returns the frame the presenter is showing.
func (b *frameBuffer) shown() Frame {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.frame
}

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
	Notify func(NoticeOptions)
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

	// canvas is the 640x480 logical surface the UI is composed into before it
	// is scaled to a TV output. Launcher-only: it lives here because the
	// display domain owns every output decision, including this one.
	canvas *ebiten.Image
}

// UIPresent composes the launcher UI and puts it on screen for the current
// output. On the handheld the UI draws straight to the screen at its native
// size; on a TV it is composed into a fixed logical canvas and scaled up, so
// the launcher keeps its proportions while a running game stays at the core's
// resolution behind the overlay layers.
func (v *Video) UIPresent(screen *ebiten.Image, draw func(*ebiten.Image)) {
	if !v.HDMI() {
		draw(screen)
		return
	}
	if v.canvas == nil {
		v.canvas = ebiten.NewImage(defaultWidth, defaultHeight)
	}
	v.canvas.Clear()
	draw(v.canvas)

	scale, ox, oy := fitRect(defaultWidth, defaultHeight,
		screen.Bounds().Dx(), screen.Bounds().Dy(), fitContain)
	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
	opts.GeoM.Scale(scale, scale)
	opts.GeoM.Translate(float64(ox), float64(oy))
	screen.DrawImage(v.canvas, opts)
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
			v.deps.Notify(NoticeOptions{Icon: IconCheck, Title: "HDMI connected",
				Subtitle: "720p · Internal screen off", Placement: noticeTopLeft})
		} else {
			v.deps.Notify(NoticeOptions{Title: "HDMI disconnected", Placement: noticeTopLeft})
		}
	}
	if v.deps.Reexec != nil {
		v.deps.Reexec()
	}
}

// SetHDMIMode switches the launcher between the handheld layout and the scaled TV layout and asks the window for the matching output size.
func (v *Video) SetHDMIMode(on bool) {
	if on {
		ebiten.SetWindowSize(hdmiWidth, hdmiHeight)
	} else {
		v.mu.RLock()
		w, h := v.panelW, v.panelH
		v.mu.RUnlock()
		if w <= 0 || h <= 0 {
			w, h = defaultWidth, defaultHeight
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
	return defaultWidth, defaultHeight
}

// probePanelMode reads the first connected DRM connector's preferred mode.
func probePanelMode() (int, int) {
	drmDirs, err := filepath.Glob("/sys/class/drm/card*-*")
	if err != nil {
		return 0, 0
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
		if status, err := readTrimmed(path); err == nil && status == "connected" {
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

// setInternalDPMS powers the internal panel off while HDMI is the display and back on afterwards, leaving the HDMI connector alone.
func (v *Video) setInternalDPMS(on bool) {
	value := "off\n"
	if on {
		value = "on\n"
	}
	for _, path := range internalConnectorStatuses() {
		status, err := readTrimmed(path)
		if err != nil || status != "connected" {
			continue
		}
		_ = os.WriteFile(filepath.Join(filepath.Dir(path), "dpms"), []byte(value), 0644)
	}
}

// prepareDisplayOutput makes Ebiten's GBM backend choose the TV when HDMI is present. Ebiten opens the first connected DRM connector, and the internal panel is always connector 0. This kernel exposes a writable connector status ("off"/"detect"), so the internal connector can be hidden from the backend without patching Ebiten. It is also called on the re-exec after a hotplug.
func prepareDisplayOutput() {
	hdmi := detectHDMI()
	for _, path := range internalConnectorStatuses() {
		base := filepath.Base(filepath.Dir(path))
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
