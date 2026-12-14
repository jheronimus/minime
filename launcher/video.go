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
}

// VideoConverter converts raw Libretro framebuffers into RGBA frames.
//
// Cores hand us 16-bit or 32-bit pixels; Ebiten only accepts 8-bit RGBA, so a
// conversion is unavoidable (minarch and Ludo avoid it by uploading the native
// format to GL). The tables turn the 16-bit expand into one lookup and one
// 32-bit store per pixel; the previous per-channel bit-twiddling cost ~2.3 ms
// per frame on the handheld, which was a sixth of the frame budget.
type VideoConverter struct {
	rgba []byte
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

// Convert converts raw core framebuffer data into standard 32-bit RGBA format, reusing the converter's scratch buffer. The result is only valid until the next conversion; callers that hand the pixels across goroutines use convertInto with a buffer they own.
func (vc *VideoConverter) Convert(frameData unsafe.Pointer, width, height, pitch int, pixelFormat uint32) Frame {
	if frameData == nil || width <= 0 || height <= 0 || pitch <= 0 {
		return Frame{}
	}

	neededBytes := width * height * 4
	if len(vc.rgba) < neededBytes {
		vc.rgba = make([]byte, neededBytes)
	}
	return vc.convertInto(vc.rgba[:neededBytes], frameData, width, height, pitch, pixelFormat)
}

// convertInto converts into dst, which must hold width*height*4 bytes.
func (vc *VideoConverter) convertInto(dest []byte, frameData unsafe.Pointer, width, height, pitch int, pixelFormat uint32) Frame {
	if frameData == nil || width <= 0 || height <= 0 || pitch <= 0 {
		return Frame{}
	}

	sourceBytes := unsafe.Slice((*byte)(frameData), height*pitch)

	if pixelFormat == PixelFormatRGB565 || pixelFormat == PixelFormat0RGB1555 {
		lutOnce.Do(buildRGBATables)
	}

	switch pixelFormat {
	case PixelFormatRGB565:
		convert16Bit(dest, sourceBytes, width, height, pitch, &rgba565)
	case PixelFormatXRGB8888:
		convertXRGB8888(dest, sourceBytes, width, height, pitch)
	case PixelFormat0RGB1555:
		convert16Bit(dest, sourceBytes, width, height, pitch, &rgba1555)
	}

	return Frame{
		Width:  width,
		Height: height,
		RGBA:   dest[:width*height*4],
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

// frameQueue hands converted frames from the emulation goroutine to the
// presenter without sharing a buffer. Three slots cover the three states a
// frame can be in: being filled, waiting for the display, and referenced by a
// GPU upload that completes at the end of the frame.
//
// The producer never waits: when the display falls behind, the waiting
// frame is replaced by the newer one, so the presenter always shows the newest
// image and one slow core frame costs a repeated picture instead of a stall.
type frameQueue struct {
	mu    sync.Mutex
	slots [3]Frame
	write int // slot being filled by the producer, -1 when idle
	ready int // newest complete frame, -1 when none
	held  int // slot the presenter is showing, -1 when none
}

func newFrameQueue() *frameQueue {
	return &frameQueue{write: -1, ready: -1, held: -1}
}

// Begin reserves a buffer of at least width*height*4 bytes and returns its slot.
func (q *frameQueue) Begin(width, height int) (int, []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()

	slot := -1
	for i := range q.slots {
		if i != q.held && i != q.write && i != q.ready {
			slot = i
			break
		}
	}
	if slot < 0 {
		// The presenter has not collected the previous frame yet: replace it
		// rather than waiting for the display.
		for i := range q.slots {
			if i != q.held && i != q.write {
				slot = i
				break
			}
		}
	}
	if slot < 0 {
		return -1, nil
	}

	need := width * height * 4
	if cap(q.slots[slot].RGBA) < need {
		q.slots[slot].RGBA = make([]byte, need)
	} else {
		q.slots[slot].RGBA = q.slots[slot].RGBA[:need]
	}
	q.write = slot
	return slot, q.slots[slot].RGBA
}

// End publishes the frame filled into slot.
func (q *frameQueue) End(slot, width, height int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if slot < 0 || q.write != slot {
		return
	}
	q.slots[slot].Width = width
	q.slots[slot].Height = height
	q.ready = slot
	q.write = -1
}

// Take returns the newest complete frame and releases the one previously shown.
func (q *frameQueue) Take() (Frame, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ready < 0 {
		return Frame{}, false
	}
	q.held = q.ready
	q.ready = -1
	return q.slots[q.held], true
}

// Bytes reports the total RGBA capacity held by the queue's slots, for the perf report.
func (q *frameQueue) Bytes() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for i := range q.slots {
		n += cap(q.slots[i].RGBA)
	}
	return n
}

// Capture returns a private copy of the frame the presenter is showing. Used by the screenshot action, which must not race the producer reusing a slot.
func (q *frameQueue) Capture() (Frame, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.held < 0 {
		return Frame{}, false
	}
	f := q.slots[q.held]
	n := f.Width * f.Height * 4
	if f.Width <= 0 || f.Height <= 0 || len(f.RGBA) < n {
		return Frame{}, false
	}
	return Frame{Width: f.Width, Height: f.Height, RGBA: append([]byte(nil), f.RGBA[:n]...)}, true
}

// FrameRenderer handles drawing video frames to the Ebitengine screen. The
// session attaches its Effects, which own the scaling mode, overlays and bezel.
type FrameRenderer struct {
	cachedImage *ebiten.Image
	prof        *frameProfiler
	effects     *Effects
}

// Upload copies a converted frame into the GPU-side image.
func (r *FrameRenderer) Upload(frame Frame) {
	if frame.Width <= 0 || frame.Height <= 0 || len(frame.RGBA) < frame.Width*frame.Height*4 {
		return
	}
	if r.cachedImage == nil || r.cachedImage.Bounds().Dx() != frame.Width || r.cachedImage.Bounds().Dy() != frame.Height {
		r.cachedImage = ebiten.NewImage(frame.Width, frame.Height)
	}
	start := r.prof.now()
	r.cachedImage.WritePixels(frame.RGBA)
	r.prof.record(&r.prof.upload, start)
}

// Present draws the uploaded frame through the session's effects. A renderer without effects falls back to plain aspect-fit scaling.
func (r *FrameRenderer) Present(screen *ebiten.Image, aspectRatio float64) {
	if r.cachedImage == nil {
		return
	}

	start := r.prof.now()
	if r.effects != nil {
		r.effects.Draw(screen, r.cachedImage, aspectRatio)
		r.prof.record(&r.prof.present, start)
		return
	}

	sb := screen.Bounds()
	cw, ch := float64(r.cachedImage.Bounds().Dx()), float64(r.cachedImage.Bounds().Dy())

	ar := aspectRatio
	if ar <= 0 {
		ar = cw / ch
	}

	// The aspect override reshapes the effective source size; fitRect finds
	// the letterboxed box, and the real frame stretches over it.
	effW := int(ch*ar + 0.5)
	scale, ox, oy := fitRect(effW, int(ch), sb.Dx(), sb.Dy(), fitContain)
	boxW, boxH := float64(effW)*scale, ch*scale

	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterNearest}
	opts.GeoM.Scale(boxW/cw, boxH/ch)
	opts.GeoM.Translate(float64(sb.Min.X)+float64(ox), float64(sb.Min.Y)+float64(oy))

	screen.DrawImage(r.cachedImage, opts)
	r.prof.record(&r.prof.present, start)
}

// HasFrame reports whether an upload has happened.
func (r *FrameRenderer) HasFrame() bool { return r.cachedImage != nil }

// Bytes reports the cached GPU image's pixel storage in bytes, for the perf report.
func (r *FrameRenderer) Bytes() int {
	if r.cachedImage == nil {
		return 0
	}
	b := r.cachedImage.Bounds()
	return b.Dx() * b.Dy() * 4
}

// Close releases the GPU texture backing the cached frame.
func (r *FrameRenderer) Close() {
	if r.cachedImage != nil {
		r.cachedImage.Deallocate()
		r.cachedImage = nil
	}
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

// Close stops the HDMI poll loop.
func (v *Video) Close() {
	v.closeOnce.Do(func() { close(v.stopCh) })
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
			v.deps.Notify(NoticeOptions{Icon: IconCheck, Title: "HDMI Connected",
				Subtitle: "720p · Internal screen off", Placement: noticeTopLeft})
		} else {
			v.deps.Notify(NoticeOptions{Title: "HDMI Disconnected", Placement: noticeTopLeft})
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
