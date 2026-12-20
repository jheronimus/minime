// Pre-Ebiten and in-game splash screens: raw display backends (DRM dumb
// buffers, the fbdev console), the CPU font rasterizer that mirrors Ebiten's
// text metrics, the beat-driven scene model shared by every timed screen, and
// the pump drivers that run them. Everything here renders without Ebitengine
// so the boot animation can mask launcher initialization.
package boot

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/shell"
	"github.com/jheronimus/minime/launcher/util"

	"github.com/go-text/typesetting/di"
	gtfont "github.com/go-text/typesetting/font"
	gtopentype "github.com/go-text/typesetting/font/opentype"
	"github.com/go-text/typesetting/shaping"
	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/vector"
	"github.com/srwiley/rasterx"
	"golang.org/x/image/math/fixed"
	"golang.org/x/sys/unix"
)

func withAlpha(c color.RGBA, a float64) color.RGBA {
	c.A = uint8(max(0, min(255, int(float64(c.A)*a))))
	return c
}

// --- Display backends ---

// directDisplay is a raw display target for scene rendering, independent of
// Ebitengine: a DRM dumb-buffer output or the kernel's fbdev console. Any
// image producer that must run before Mesa can use it.
type directDisplay interface {
	present(src *image.RGBA)
	close()
}

const (
	drmIoctlSetMaster       = 0x0000641E
	drmIoctlDropMaster      = 0x0000641F
	drmIoctlModeGetRes      = 0xC04064A0
	drmIoctlModeGetCrtc     = 0xC06864A1
	drmIoctlModeSetCrtc     = 0xC06864A2
	drmIoctlModeGetEncoder  = 0xC01464A6
	drmIoctlModeGetConn     = 0xC05064A7
	drmIoctlModeAddFB       = 0xC01C64AE
	drmIoctlModeRmFB        = 0xC00464AF
	drmIoctlModeCreateDumb  = 0xC02064B2
	drmIoctlModeMapDumb     = 0xC01064B3
	drmIoctlModeDestroyDumb = 0xC00464B4

	drmConnectorConnected = 1
	drmModeTypePreferred  = 1 << 3
)

// The drmMode* structs mirror the kernel's DRM uAPI layouts: fields this
// code does not read or write are still required because the kernel copies
// or reads the struct at fixed offsets.
type drmModeCardRes struct {
	fbIDPtr         uint64
	crtcIDPtr       uint64
	connectorIDPtr  uint64
	encoderIDPtr    uint64
	countFBs        uint32
	countCRTCs      uint32
	countConnectors uint32
	countEncoders   uint32
	minWidth        uint32
	maxWidth        uint32
	minHeight       uint32
	maxHeight       uint32
}

// drmModeModeInfo is drm_mode_modeinfo: the kernel copies the whole 64-byte
// struct per mode, so every field must be present.
type drmModeModeInfo struct {
	clock      uint32
	hdisplay   uint16
	hsyncStart uint16
	hsyncEnd   uint16
	htotal     uint16
	hskew      uint16
	vdisplay   uint16
	vsyncStart uint16
	vsyncEnd   uint16
	vtotal     uint16
	vscan      uint16
	vrefresh   uint32
	flags      uint32
	typ        uint32
	name       [32]byte
}

// drmModeGetConnector is drm_mode_get_connector; the kernel fills the whole
// struct, including fields this path ignores.
type drmModeGetConnector struct {
	encodersPtr   uint64
	modesPtr      uint64
	propsPtr      uint64
	propValuesPtr uint64
	countModes    uint32
	countProps    uint32
	countEncoders uint32
	encoderID     uint32
	connectorID   uint32
	connectorType uint32
	connectorIdx  uint32
	connection    uint32
	mmWidth       uint32
	mmHeight      uint32
	subpixel      uint32
	pad           uint32
}

// drmModeGetEncoder is drm_mode_get_encoder; same full-struct copy-out rule.
type drmModeGetEncoder struct {
	encoderID      uint32
	encoderType    uint32
	crtcID         uint32
	possibleCRTCs  uint32
	possibleClones uint32
}

// drmModeCrtc is drm_mode_crtc; x/y/gammaSize sit before mode in the kernel
// layout and must stay to keep mode at the right offset.
type drmModeCrtc struct {
	setConnectorsPtr uint64
	countConnectors  uint32
	crtcID           uint32
	fbID             uint32
	x                uint32
	y                uint32
	gammaSize        uint32
	modeValid        uint32
	mode             drmModeModeInfo
}

type drmModeFBCmd struct {
	fbID   uint32
	width  uint32
	height uint32
	pitch  uint32
	bpp    uint32
	depth  uint32
	handle uint32
}

// drmModeCreateDumb is drm_mode_create_dumb; flags precedes handle, so it
// cannot be dropped without shifting the fields the kernel reads.
type drmModeCreateDumb struct {
	height uint32
	width  uint32
	bpp    uint32
	flags  uint32
	handle uint32
	pitch  uint32
	size   uint64
}

type drmModeMapDumb struct {
	handle uint32
	pad    uint32
	offset uint64
}

type drmModeDestroyDumb struct {
	handle uint32
}

func drmIoctl(fd uintptr, req uintptr, arg unsafe.Pointer) error {
	for {
		// IoctlSetInt forwards its argument verbatim to ioctl(2), so giving it
		// the pointer's bit pattern hands the kernel the struct pointer the DRM
		// ioctl expects.
		err := unix.IoctlSetInt(int(fd), uint(req), int(uintptr(arg)))
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		return err
	}
}

func findConnectedDRMCard() string {
	matches, _ := filepath.Glob("/sys/class/drm/card*-*/status")
	for _, m := range matches {
		data, err := os.ReadFile(m)
		if err != nil || strings.TrimSpace(string(data)) != "connected" {
			continue
		}
		base := filepath.Base(filepath.Dir(m)) // e.g. card1-DSI-1
		card, _, ok := strings.Cut(base, "-")
		if ok {
			p := filepath.Join("/dev/dri", card)
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	for _, p := range []string{"/dev/dri/card1", "/dev/dri/card0"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

type drmDumbDisplay struct {
	f       *os.File
	fd      uintptr
	w, h    int
	pitch   int
	handle  uint32
	fbID    uint32
	mmapBuf []byte
}

var _ directDisplay = (*drmDumbDisplay)(nil)

func openDRMDumbDisplay() (*drmDumbDisplay, error) {
	cardPath := findConnectedDRMCard()
	if cardPath == "" {
		return nil, errors.New("no DRM card found")
	}
	f, err := os.OpenFile(cardPath, os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", cardPath, err)
	}
	fd := f.Fd()
	if err := drmIoctl(fd, drmIoctlSetMaster, nil); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("acquire DRM master on %s: %w", cardPath, err)
	}

	var res drmModeCardRes
	if err := drmIoctl(fd, drmIoctlModeGetRes, unsafe.Pointer(&res)); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("get DRM resources: %w", err)
	}
	if res.countConnectors == 0 || res.countCRTCs == 0 {
		_ = f.Close()
		return nil, errors.New("no DRM connectors/CRTCs")
	}

	connIDs := make([]uint32, res.countConnectors)
	crtcIDs := make([]uint32, res.countCRTCs)
	res.connectorIDPtr = uint64(uintptr(unsafe.Pointer(&connIDs[0])))
	res.crtcIDPtr = uint64(uintptr(unsafe.Pointer(&crtcIDs[0])))
	// The kernel fills a count's array whenever the count is non-zero, so a
	// count left over from the first call without a matching pointer makes it
	// copy out to a NULL address and the ioctl fails with EFAULT ("bad
	// address"). Clear the arrays this path does not allocate.
	res.fbIDPtr, res.countFBs = 0, 0
	res.encoderIDPtr, res.countEncoders = 0, 0
	if err := drmIoctl(fd, drmIoctlModeGetRes, unsafe.Pointer(&res)); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("get DRM resource IDs: %w", err)
	}
	runtime.KeepAlive(connIDs)
	runtime.KeepAlive(crtcIDs)

	var chosenConn uint32
	var chosenCRTC uint32
	var chosenMode drmModeModeInfo
	var connectorErr error

	for _, cid := range connIDs {
		var conn drmModeGetConnector
		conn.connectorID = cid
		if err := drmIoctl(fd, drmIoctlModeGetConn, unsafe.Pointer(&conn)); err != nil {
			connectorErr = fmt.Errorf("get connector %d: %w", cid, err)
			continue
		}
		if conn.connection != drmConnectorConnected || conn.countModes == 0 {
			continue
		}
		modes := make([]drmModeModeInfo, conn.countModes)
		conn.modesPtr = uint64(uintptr(unsafe.Pointer(&modes[0])))
		// Same rule as in GETRES: a count without a pointer is a NULL copy.
		// Props and encoders are unused here, so drop both count pairs.
		conn.propsPtr, conn.propValuesPtr, conn.countProps = 0, 0, 0
		conn.encodersPtr, conn.countEncoders = 0, 0
		if err := drmIoctl(fd, drmIoctlModeGetConn, unsafe.Pointer(&conn)); err != nil {
			connectorErr = fmt.Errorf("get modes for connector %d: %w", cid, err)
			continue
		}
		runtime.KeepAlive(modes)

		chosenConn = cid
		chosenMode = preferredSplashMode(modes)
		if conn.encoderID != 0 {
			var enc drmModeGetEncoder
			enc.encoderID = conn.encoderID
			if err := drmIoctl(fd, drmIoctlModeGetEncoder, unsafe.Pointer(&enc)); err == nil && enc.crtcID != 0 {
				chosenCRTC = enc.crtcID
			}
		}
		if chosenCRTC == 0 {
			chosenCRTC = crtcIDs[0]
		}
		break
	}

	if chosenConn == 0 || chosenMode.hdisplay == 0 || chosenMode.vdisplay == 0 {
		_ = f.Close()
		if connectorErr != nil {
			return nil, fmt.Errorf("no connected DRM mode: %w", connectorErr)
		}
		return nil, errors.New("no connected DRM mode")
	}

	create := drmModeCreateDumb{
		width:  uint32(chosenMode.hdisplay),
		height: uint32(chosenMode.vdisplay),
		bpp:    32,
	}
	if err := drmIoctl(fd, drmIoctlModeCreateDumb, unsafe.Pointer(&create)); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("create DRM dumb buffer: %w", err)
	}

	fb := drmModeFBCmd{
		width:  create.width,
		height: create.height,
		pitch:  create.pitch,
		bpp:    32,
		depth:  24,
		handle: create.handle,
	}
	if err := drmIoctl(fd, drmIoctlModeAddFB, unsafe.Pointer(&fb)); err != nil {
		dest := drmModeDestroyDumb{handle: create.handle}
		_ = drmIoctl(fd, drmIoctlModeDestroyDumb, unsafe.Pointer(&dest))
		_ = f.Close()
		return nil, fmt.Errorf("add DRM framebuffer: %w", err)
	}

	mapReq := drmModeMapDumb{handle: create.handle}
	if err := drmIoctl(fd, drmIoctlModeMapDumb, unsafe.Pointer(&mapReq)); err != nil {
		dropDRMBuffer(fd, fb.fbID, create.handle, f)
		return nil, fmt.Errorf("map DRM dumb buffer: %w", err)
	}

	mmapBuf, err := unix.Mmap(int(fd), int64(mapReq.offset), int(create.size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		dropDRMBuffer(fd, fb.fbID, create.handle, f)
		return nil, fmt.Errorf("mmap DRM dumb buffer: %w", err)
	}

	// Fill the buffer with the splash background before modesetting so the
	// panel lights up off-white instead of flashing the buffer's initial black.
	for i := 0; i+3 < len(mmapBuf); i += 4 {
		mmapBuf[i+0] = shell.Palette.BG.B
		mmapBuf[i+1] = shell.Palette.BG.G
		mmapBuf[i+2] = shell.Palette.BG.R
		mmapBuf[i+3] = 0xFF
	}

	connPtr := chosenConn
	crtc := drmModeCrtc{
		setConnectorsPtr: uint64(uintptr(unsafe.Pointer(&connPtr))),
		countConnectors:  1,
		crtcID:           chosenCRTC,
		fbID:             fb.fbID,
		modeValid:        1,
		mode:             chosenMode,
	}
	if err := drmIoctl(fd, drmIoctlModeSetCrtc, unsafe.Pointer(&crtc)); err != nil {
		_ = unix.Munmap(mmapBuf)
		dropDRMBuffer(fd, fb.fbID, create.handle, f)
		return nil, fmt.Errorf("set DRM display mode: %w", err)
	}
	runtime.KeepAlive(connPtr)

	return &drmDumbDisplay{
		f:       f,
		fd:      fd,
		w:       int(create.width),
		h:       int(create.height),
		pitch:   int(create.pitch),
		handle:  create.handle,
		fbID:    fb.fbID,
		mmapBuf: mmapBuf,
	}, nil
}

// dropDRMBuffer unwinds a partially set-up dumb buffer on the error paths:
// removes the framebuffer, destroys the dumb object and closes the DRM fd.
func dropDRMBuffer(fd uintptr, fbID, handle uint32, f *os.File) {
	_ = drmIoctl(fd, drmIoctlModeRmFB, unsafe.Pointer(&fbID))
	dest := drmModeDestroyDumb{handle: handle}
	_ = drmIoctl(fd, drmIoctlModeDestroyDumb, unsafe.Pointer(&dest))
	_ = f.Close()
}

func (d *drmDumbDisplay) present(src *image.RGBA) {
	blitRGBA(d.mmapBuf, d.w, d.h, d.pitch, 32, 0, 0, src)
}

func (d *drmDumbDisplay) close() {
	if d == nil {
		return
	}
	_ = unix.Munmap(d.mmapBuf)
	fbID := d.fbID
	_ = drmIoctl(d.fd, drmIoctlModeRmFB, unsafe.Pointer(&fbID))
	dest := drmModeDestroyDumb{handle: d.handle}
	_ = drmIoctl(d.fd, drmIoctlModeDestroyDumb, unsafe.Pointer(&dest))
	_ = drmIoctl(d.fd, drmIoctlDropMaster, nil)
	_ = d.f.Close()
}

// framebufferConsole is the fbdev console the kernel repaints when the DRM
// splash drops master. Mesa/Ebitengine cannot take the display until then, so
// the splash paints its last frame into this buffer to keep the logo on the
// panel until Ebitengine presents its first frame.
type framebufferConsole struct {
	f          *os.File
	buf        []byte
	w, h       int
	stride     int
	bpp        int
	xoff, yoff int
}

var _ directDisplay = (*framebufferConsole)(nil)

// openFramebufferConsole finds the first usable fbdev device and maps it.
func openFramebufferConsole() (*framebufferConsole, error) {
	matches, _ := filepath.Glob("/sys/class/graphics/fb*")
	for _, dir := range matches {
		name := filepath.Base(dir)
		bpp, err := readSysInt(filepath.Join(dir, "bits_per_pixel"))
		if err != nil || (bpp != 16 && bpp != 32) {
			continue
		}
		stride, err := readSysInt(filepath.Join(dir, "stride"))
		if err != nil {
			continue
		}
		virtual, err := os.ReadFile(filepath.Join(dir, "virtual_size"))
		if err != nil {
			continue
		}
		wStr, hStr, ok := strings.Cut(strings.TrimSpace(string(virtual)), ",")
		if !ok {
			continue
		}
		w, errW := strconv.Atoi(strings.TrimSpace(wStr))
		h, errH := strconv.Atoi(strings.TrimSpace(hStr))
		if errW != nil || errH != nil || w <= 0 || h <= 0 {
			continue
		}
		xoff, _ := readSysInt(filepath.Join(dir, "xoffset"))
		yoff, _ := readSysInt(filepath.Join(dir, "yoffset"))
		f, err := os.OpenFile("/dev/"+name, os.O_RDWR, 0)
		if err != nil {
			continue
		}
		buf, err := unix.Mmap(int(f.Fd()), 0, stride*h, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		if err != nil {
			_ = f.Close()
			continue
		}
		return &framebufferConsole{f: f, buf: buf, w: w, h: h, stride: stride, bpp: bpp, xoff: xoff, yoff: yoff}, nil
	}
	return nil, errors.New("no usable framebuffer console")
}

func readSysInt(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(data)))
}

// present copies an RGBA frame into the mapped console buffer.
func (c *framebufferConsole) present(src *image.RGBA) {
	if c == nil {
		return
	}
	blitRGBA(c.buf, c.w-c.xoff, c.h-c.yoff, c.stride, c.bpp, c.xoff, c.yoff, src)
}

// blitRGBA copies an RGBA frame into a mapped display buffer, converting to the
// panel's pixel format. Both direct displays end here: the DRM dumb buffer is a
// 32bpp surface at the origin, and the fbdev console is the same copy into a
// larger buffer, possibly 16bpp and possibly offset inside it.
func blitRGBA(dst []byte, w, h, dstStride, bpp, xoff, yoff int, src *image.RGBA) {
	w = min(w, src.Bounds().Dx())
	h = min(h, src.Bounds().Dy())
	bytesPerPixel := bpp / 8
	for y := range h {
		row := dst[(yoff+y)*dstStride:]
		srcRow := src.Pix[y*src.Stride:]
		for x := range w {
			si := x * 4
			r, g, b := srcRow[si], srcRow[si+1], srcRow[si+2]
			di := (xoff + x) * bytesPerPixel
			switch bpp {
			case 32:
				row[di], row[di+1], row[di+2], row[di+3] = b, g, r, 0xFF
			case 16:
				v := uint16(r>>3)<<11 | uint16(g>>2)<<5 | uint16(b>>3)
				row[di], row[di+1] = byte(v), byte(v>>8)
			}
		}
	}
}

func (c *framebufferConsole) close() {
	if c == nil {
		return
	}
	_ = unix.Munmap(c.buf)
	_ = c.f.Close()
}

const (
	kdSetMode  = 0x4B3A
	kdGraphics = 0x01
)

// setConsoleGraphicsMode pins the active VT out of text mode so fbcon does not repaint the frame painted into its buffer.
func setConsoleGraphicsMode() {
	f, err := os.OpenFile("/dev/tty0", os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_ = unix.IoctlSetInt(int(f.Fd()), kdSetMode, kdGraphics)
}

// --- CPU rasterizer ---

func fillCircleRGBA(dst *image.RGBA, cx, cy, r float64, c color.RGBA) {
	x0 := max(0, int(cx-r-1))
	y0 := max(0, int(cy-r-1))
	x1 := min(dst.Bounds().Dx()-1, int(cx+r+1))
	y1 := min(dst.Bounds().Dy()-1, int(cy+r+1))
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			dx := float64(x) + 0.5 - cx
			dy := float64(y) + 0.5 - cy
			dist := (dx*dx + dy*dy)
			if dist <= r*r {
				dst.SetRGBA(x, y, c)
			}
		}
	}
}

func fillRoundedRectRGBA(dst *image.RGBA, x0, y0, x1, y1, rad int, c color.RGBA) {
	if x1 <= x0 || y1 <= y0 {
		return
	}
	rad = min(rad, (x1-x0)/2, (y1-y0)/2)
	for y := max(0, y0); y < min(dst.Bounds().Dy(), y1); y++ {
		for x := max(0, x0); x < min(dst.Bounds().Dx(), x1); x++ {
			inside := true
			switch {
			case x < x0+rad && y < y0+rad:
				dx, dy := (x0+rad)-x, (y0+rad)-y
				inside = dx*dx+dy*dy <= rad*rad
			case x >= x1-rad && y < y0+rad:
				dx, dy := x-(x1-rad-1), (y0+rad)-y
				inside = dx*dx+dy*dy <= rad*rad
			case x < x0+rad && y >= y1-rad:
				dx, dy := (x0+rad)-x, y-(y1-rad-1)
				inside = dx*dx+dy*dy <= rad*rad
			case x >= x1-rad && y >= y1-rad:
				dx, dy := x-(x1-rad-1), y-(y1-rad-1)
				inside = dx*dx+dy*dy <= rad*rad
			}
			if inside {
				dst.SetRGBA(x, y, c)
			}
		}
	}
}

// cpuFont rasterizes a variable TTF font on the CPU using the same HarfBuzz
// shaper and outline rasterizer as Ebiten's text/v2, so pre-Ebiten splash
// frames match the Ebiten handoff in weight, metrics, and glyph shapes.
type cpuFont struct {
	face   *gtfont.Face
	size   float64
	scale  float64
	ascent float64
	glyphs map[gtfont.GID]cpuGlyph
}

type cpuGlyph struct {
	mask *image.Alpha
	off  image.Point
}

func newCPUFont(ttf []byte, size, weight float64) (*cpuFont, error) {
	face, err := gtfont.ParseTTF(bytes.NewReader(ttf))
	if err != nil {
		return nil, err
	}
	if weight > 0 {
		face.SetVariations([]gtfont.Variation{{Tag: gtopentype.MustNewTag("wght"), Value: float32(weight)}})
	}
	scale := size / float64(face.Upem())
	ext, _ := face.FontHExtents()
	return &cpuFont{
		face:   face,
		size:   size,
		scale:  scale,
		ascent: float64(ext.Ascender) * scale,
		glyphs: make(map[gtfont.GID]cpuGlyph),
	}, nil
}

func (f *cpuFont) shape(s string) shaping.Output {
	runes := []rune(s)
	var shaper shaping.HarfbuzzShaper
	return shaper.Shape(shaping.Input{
		Text:      runes,
		RunStart:  0,
		RunEnd:    len(runes),
		Direction: di.DirectionLTR,
		Face:      f.face,
		Size:      fixed.Int26_6(math.Round(f.size * 64)),
	})
}

func (f *cpuFont) width(s string) float64 {
	return float64(f.shape(s).Advance) / 64
}

func (f *cpuFont) glyphMask(gid gtfont.GID) cpuGlyph {
	if g, ok := f.glyphs[gid]; ok {
		return g
	}
	outline, ok := f.face.GlyphDataOutline(gid)
	if !ok || len(outline.Segments) == 0 {
		f.glyphs[gid] = cpuGlyph{}
		return cpuGlyph{}
	}

	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, seg := range outline.Segments {
		n := 1
		switch seg.Op {
		case gtopentype.SegmentOpQuadTo:
			n = 2
		case gtopentype.SegmentOpCubeTo:
			n = 3
		}
		for i := range n {
			px := float64(seg.Args[i].X) * f.scale
			py := -float64(seg.Args[i].Y) * f.scale
			minX, maxX = min(minX, px), max(maxX, px)
			minY, maxY = min(minY, py), max(maxY, py)
		}
	}

	x0 := int(math.Floor(minX)) - 1
	y0 := int(math.Floor(minY)) - 1
	x1 := int(math.Ceil(maxX)) + 1
	y1 := int(math.Ceil(maxY)) + 1
	w, h := x1-x0, y1-y0
	if w <= 0 || h <= 0 {
		f.glyphs[gid] = cpuGlyph{}
		return cpuGlyph{}
	}

	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	scanner := rasterx.NewScannerGV(w, h, rgba, rgba.Bounds())
	scanner.SetWinding(true)
	scanner.SetColor(color.Opaque)
	filler := rasterx.NewFiller(w, h, scanner)
	toPt := func(p gtopentype.SegmentPoint) fixed.Point26_6 {
		return rasterx.ToFixedP(float64(p.X)*f.scale-float64(x0), -float64(p.Y)*f.scale-float64(y0))
	}
	started := false
	for _, seg := range outline.Segments {
		switch seg.Op {
		case gtopentype.SegmentOpMoveTo:
			if started {
				filler.Stop(true)
			}
			filler.Start(toPt(seg.Args[0]))
			started = true
		case gtopentype.SegmentOpLineTo:
			filler.Line(toPt(seg.Args[0]))
		case gtopentype.SegmentOpQuadTo:
			filler.QuadBezier(toPt(seg.Args[0]), toPt(seg.Args[1]))
		case gtopentype.SegmentOpCubeTo:
			filler.CubeBezier(toPt(seg.Args[0]), toPt(seg.Args[1]), toPt(seg.Args[2]))
		}
	}
	if started {
		filler.Stop(true)
	}
	filler.Draw()

	mask := image.NewAlpha(image.Rect(0, 0, w, h))
	for i := range mask.Pix {
		mask.Pix[i] = rgba.Pix[i*4+3]
	}
	g := cpuGlyph{mask: mask, off: image.Pt(x0, y0)}
	f.glyphs[gid] = g
	return g
}

// draw renders s with its line-box top at yTop and left edge at xTop, matching drawText.
func (f *cpuFont) draw(dst *image.RGBA, s string, xTop, yTop float64, c color.RGBA) {
	out := f.shape(s)
	penX := xTop
	baselineY := yTop + f.ascent
	src := image.NewUniform(c)
	for _, g := range out.Glyphs {
		gm := f.glyphMask(g.GlyphID)
		if gm.mask != nil {
			gx := int(math.Round(penX+float64(g.XOffset)/64)) + gm.off.X
			gy := int(math.Round(baselineY-float64(g.YOffset)/64)) + gm.off.Y
			r := gm.mask.Bounds().Add(image.Pt(gx, gy))
			draw.DrawMask(dst, r, src, image.Point{}, gm.mask, image.Point{}, draw.Over)
		}
		penX += float64(g.Advance) / 64
	}
}

// cpuFonts caches cpuFont instances per size+weight for the direct-display
// scene renderer, so every element in a style shares one glyph cache.
type cpuFonts struct {
	ttf   []byte
	cache map[[2]float64]*cpuFont
}

func newCPUFonts(ttf []byte) *cpuFonts {
	return &cpuFonts{ttf: ttf, cache: make(map[[2]float64]*cpuFont)}
}

func (f *cpuFonts) get(size, weight float64) *cpuFont {
	key := [2]float64{size, weight}
	if face, ok := f.cache[key]; ok {
		return face
	}
	face, err := newCPUFont(f.ttf, size, weight)
	if err != nil {
		f.cache[key] = nil
		return nil
	}
	f.cache[key] = face
	return face
}

// --- Scene model ---

// easeFunc is a normalized [0,1]->[0,1] animation curve.
type easeFunc func(float64) float64

type primKind uint8

const (
	primDot primKind = iota
	primWord
	primBar
	primHopDot
)

// dotStop is one scheduled position of a hopDot.
type dotStop struct {
	at float64
	x  float64
}

// prim is one element of a scene: a dot, a word, the macron bar or the
// charging dot-hop. Its animation is described declaratively; draw
// rasterizes it through a primCanvas, the Ebiten and CPU backends being the
// two implementations.
type prim struct {
	kind primKind

	// Animation, all relative to the beat's `at`.
	dur          float64  // progress duration; 0 = instant
	delay        float64  // extra offset before dur starts (the bar grows after its word lands)
	ease         easeFunc // progress curve; nil = util.EaseOutCubic
	fade         float64  // alpha ramp-in seconds
	rise         float64  // px the element offsets while animating (signed)
	until        float64  // hard visibility end; 0 = hold
	outAt        float64  // dot: start of the fade-out
	outDur       float64
	outEase      easeFunc
	alphaFollows bool // dot: alpha tracks the appear progress
	sceneFade    bool // multiply alpha by the scene's global fade-out

	// dot / hopDot geometry.
	cx, cy, r float64
	stops     []dotStop

	// word / bar.
	text         string
	x, y         float64 // word: left, line-box top; bar: left, top
	x1           float64 // bar: right edge before growth
	h, rad       float64 // bar: height, corner radius
	size, weight float64
	color        color.RGBA
	host         *prim // bar: the word it underlines (same beat)
}

// prog returns the eased progress of the prim's grow-in animation.
func (p *prim) prog(t, at float64) float64 {
	if p.dur <= 0 {
		return 1
	}
	e := p.ease
	if e == nil {
		e = util.EaseOutCubic
	}
	return e((t - at - p.delay) / p.dur)
}

// state returns the prim's alpha multiplier and vertical offset at time t.
func (p *prim) state(t, at float64) (alpha, off float64, ok bool) {
	if t < at || (p.until > 0 && t >= p.until) {
		return 0, 0, false
	}
	alpha = 1
	if p.fade > 0 {
		alpha = min(1, (t-at)/p.fade)
	}
	if p.dur > 0 {
		e := p.ease
		if e == nil {
			e = util.EaseOutCubic
		}
		off = (1 - e((t-at)/p.dur)) * p.rise
	}
	return alpha, off, true
}

// hop returns the charging dot's position, hop arc and alpha at time t.
func (p *prim) hop(t float64) (x, hop, alpha float64, ok bool) {
	if len(p.stops) == 0 || t < p.stops[0].at {
		return 0, 0, 0, false
	}
	fade := p.fade
	if fade <= 0 {
		fade = 0.10
	}
	alpha = min(1, (t-p.stops[0].at)/fade)
	x = p.stops[0].x
	for i := 1; i < len(p.stops); i++ {
		from, to := p.stops[i-1], p.stops[i]
		if t < to.at {
			if t <= to.at-0.20 {
				x = from.x
				break
			}
			pr := util.EaseOutCubic((t - (to.at - 0.20)) / 0.20)
			x = from.x + (to.x-from.x)*pr
			hop = -6 * math.Sin(math.Pi*pr)
			break
		}
		x = to.x
	}
	return x, hop, alpha, true
}

// primCanvas is the rasterization target for prims: ebitenCanvas draws
// through Ebiten's vector and text pipeline, cpuCanvas through the CPU
// scanline renderer used on the direct-DRM path.
type primCanvas interface {
	circle(x, y, r float64, c color.RGBA)
	word(text string, x, y, size, weight float64, c color.RGBA)
	bar(x, y, w, h, rad float64, c color.RGBA)
}

type ebitenCanvas struct{ dst *ebiten.Image }

func (c ebitenCanvas) circle(x, y, r float64, col color.RGBA) {
	vector.FillCircle(c.dst, float32(x), float32(y), float32(r), col, true)
}

func (c ebitenCanvas) word(text string, x, y, size, weight float64, col color.RGBA) {
	shell.DrawText(c.dst, text, x, y, shell.TextOptions{Size: size, Weight: weight, Color: col})
}

func (c ebitenCanvas) bar(x, y, w, h, rad float64, col color.RGBA) {
	by := int(y)
	shell.DrawSurface(c.dst, image.Rect(int(x), by, int(x+w), by+int(h)), shell.SurfaceOptions{
		Radius: float32(rad),
		Fill:   col,
	})
}

type cpuCanvas struct {
	dst   *image.RGBA
	fonts *cpuFonts
}

func (c cpuCanvas) circle(x, y, r float64, col color.RGBA) {
	fillCircleRGBA(c.dst, x, y, r, col)
}

func (c cpuCanvas) word(text string, x, y, size, weight float64, col color.RGBA) {
	if face := c.fonts.get(size, weight); face != nil {
		face.draw(c.dst, text, x, y, col)
	}
}

func (c cpuCanvas) bar(x, y, w, h, rad float64, col color.RGBA) {
	by := int(y)
	fillRoundedRectRGBA(c.dst, int(x), by, int(x+w), by+int(h), int(rad), col)
}

// draw resolves the prim's geometry and alpha at time t and rasterizes it
// through c. sFade is the scene's global fade-out multiplier.
func (p *prim) draw(c primCanvas, t, at, sFade float64) {
	switch p.kind {
	case primDot:
		if t < at || (p.until > 0 && t >= p.until) {
			return
		}
		dp := p.prog(t, at)
		if p.outAt > 0 && t >= p.outAt {
			oe := p.outEase
			if oe == nil {
				oe = util.EaseInCubic
			}
			dp *= max(0, 1-oe((t-p.outAt)/p.outDur))
		}
		a := 1.0
		if p.alphaFollows {
			a = dp
		}
		if p.fade > 0 {
			a *= min(1, (t-at)/p.fade)
		}
		if p.sceneFade {
			a *= sFade
		}
		c.circle(p.cx, p.cy, max(1, p.r*dp), withAlpha(p.color, a))
	case primHopDot:
		x, hop, a, ok := p.hop(t)
		if !ok {
			return
		}
		if p.sceneFade {
			a *= sFade
		}
		c.circle(x, p.cy+hop, p.r, withAlpha(p.color, a))
	case primWord:
		alpha, off, ok := p.state(t, at)
		if !ok {
			return
		}
		if p.sceneFade {
			alpha *= sFade
		}
		c.word(p.text, p.x, p.y+off, p.size, p.weight, withAlpha(p.color, alpha))
	case primBar:
		ha, hoff, ok := p.host.state(t, at)
		if !ok {
			return
		}
		if p.sceneFade {
			ha *= sFade
		}
		w := max(6, (p.x1-p.x)*p.prog(t, at))
		c.bar(p.x, p.y+hoff, w, p.h, p.rad, withAlpha(p.color, ha))
	}
}

// step is one beat of a scene: at `at` its note sounds and its prims draw.
// A step may be silent (note zero) or purely visual.
type step struct {
	at    float64
	note  shell.Note
	prims []*prim
}

// scene is a timed sequence of beats plus an optional global fade-out.
type scene struct {
	steps   []step
	fadeAt  float64
	fadeDur float64
}

// fade returns the scene's global fade-out factor at time t.
func (s *scene) fade(t float64) float64 {
	if s.fadeAt <= 0 || t < s.fadeAt {
		return 1
	}
	return max(0, 1-util.EaseInCubic((t-s.fadeAt)/s.fadeDur))
}

// Sound renders the scene's notes into a playable sequence, timing each
// note to its beat.
func (s *scene) Sound() shell.Sound {
	var out shell.Sound
	for _, st := range s.steps {
		if st.note.Dur <= 0 {
			continue
		}
		n := st.note
		n.Start = st.at
		out = append(out, n)
	}
	return out
}

func (s *scene) draw(c primCanvas, t float64) {
	sf := s.fade(t)
	for _, st := range s.steps {
		if t < st.at {
			continue
		}
		for _, p := range st.prims {
			p.draw(c, t, st.at, sf)
		}
	}
}

// --- Scenes ---

// The notes are the beats' Sound; their start times come from the step, so
// the picture and the jingle share one schedule.
// The jingle notes' shared waveform mix.
const (
	jinglePulse = 0.35
	jingleTri   = 0.45
	jingleSine  = 0.20
)

var (
	// v1_gba_chime: mi-ni-mē (G4 · A4 · C#5->D5)
	noteBootMi = shell.Note{Dur: 0.12, F0: 392.00, F1: 392.00, Amp: 0.25, Attack: 0.010, Decay: 2, Tail: 4, Glide: 0.12, Pulse: jinglePulse, Tri: jingleTri, Sine: jingleSine}
	noteBootNi = shell.Note{Dur: 0.12, F0: 440.00, F1: 440.00, Amp: 0.27, Attack: 0.010, Decay: 2, Tail: 4, Glide: 0.12, Pulse: jinglePulse, Tri: jingleTri, Sine: jingleSine}
	noteBootMe = shell.Note{Dur: 0.60, F0: 554.37, F1: 587.33, Amp: 0.32, Attack: 0.010, Decay: 3.2, Glide: 0.12, Pulse: jinglePulse, Tri: jingleTri, Sine: jingleSine}

	// Down-tempo descending good-byē (D5 · A4->G4)
	noteShutdownGood = shell.Note{Dur: 0.24, F0: 587.33, F1: 587.33, Amp: 0.26, Attack: 0.010, Decay: 2, Tail: 4, Glide: 0.30, Pulse: jinglePulse, Tri: jingleTri, Sine: jingleSine}
	noteShutdownBye  = shell.Note{Dur: 0.95, F0: 440.00, F1: 392.00, Amp: 0.30, Attack: 0.010, Decay: 3.0, Glide: 0.30, Pulse: jinglePulse, Tri: jingleTri, Sine: jingleSine}
)

// bootJingle and shutdownJingle are the scenes' scores rendered for the
// audio engine. Sound has no layout, so the scenes are built without a
// screen size and only their notes are kept. They are functions rather than
// vars so the embedded font is guaranteed to be initialized first.
func BootJingle() shell.Sound     { return bootScene(0, 0).Sound() }
func ShutdownJingle() shell.Sound { return shutdownScene(0, 0).Sound() }

// bootScene lays out the "minimē" boot score for a w×h screen.
func bootScene(w, h int) *scene {
	const logoSize = 68.0
	yLogo := float64(h)/2 - 54

	wMi := shell.TextWidth("mi", logoSize, shell.WeightBold)
	wNi := shell.TextWidth("ni", logoSize, shell.WeightBold)
	wMe := shell.TextWidth("me", logoSize, shell.WeightBold)
	wM := shell.TextWidth("m", logoSize, shell.WeightBold)
	totalW := wMi + wNi + wMe
	xStart := (float64(w) - totalW) / 2
	xEStart := xStart + wMi + wNi + wM + 3
	xEEnd := xStart + totalW - 3

	word := func(text string, x float64, dur, fade float64) *prim {
		return &prim{kind: primWord, dur: dur, ease: util.EaseOutBack, fade: fade, rise: 14, text: text, x: x, y: yLogo, size: logoSize, weight: shell.WeightBold, color: shell.Palette.Text}
	}
	me := word("me", xStart+wMi+wNi, 0.22, 0.10)

	return &scene{steps: []step{
		// The opening dot is also the idle frame shown while audio warms up.
		{at: 0, prims: []*prim{{kind: primDot, dur: 0.25, ease: util.EaseOutBack, r: 5, cx: float64(w) / 2, cy: yLogo + 46, until: 0.30, color: shell.Palette.Accent}}},
		// mi-ni-mē, each note timed to the word it belongs to.
		{at: 0.30, note: noteBootMi, prims: []*prim{word("mi", xStart, 0.16, 0.08)}},
		{at: 0.48, note: noteBootNi, prims: []*prim{word("ni", xStart+wMi, 0.16, 0.08)}},
		{at: 0.68, note: noteBootMe, prims: []*prim{
			me,
			// The macron grows under "me" a beat after the word lands.
			{kind: primBar, delay: 0.04, dur: 0.40, x: xEStart, x1: xEEnd, y: yLogo + 21, h: 7, rad: 3, color: shell.Palette.Accent, host: me},
		}},
	}}
}

// shutdownScene lays out the "goodbyē" score for a w×h screen.
func shutdownScene(w, h int) *scene {
	const logoSize = 68.0
	yLogo := float64(h)/2 - 54

	wGood := shell.TextWidth("good", logoSize, shell.WeightBold)
	wBye := shell.TextWidth("bye", logoSize, shell.WeightBold)
	wBy := shell.TextWidth("by", logoSize, shell.WeightBold)
	totalW := wGood + wBye
	xStart := (float64(w) - totalW) / 2
	xEStart := xStart + wGood + wBy + 3
	xEEnd := xStart + totalW - 3

	word := func(text string, x float64, dur, fade float64) *prim {
		return &prim{kind: primWord, dur: dur, ease: util.EaseOutCubic, fade: fade, rise: -8, text: text, x: x, y: yLogo, size: logoSize, weight: shell.WeightBold, color: shell.Palette.Text, sceneFade: true}
	}
	good := word("good", xStart, 0.22, 0.14)
	bye := word("bye", xStart+wGood, 0.26, 0.16)

	return &scene{fadeAt: 2.00, fadeDur: 0.55, steps: []step{
		{at: 0.25, note: noteShutdownGood, prims: []*prim{good}},
		{at: 0.55, note: noteShutdownBye, prims: []*prim{
			bye,
			{kind: primBar, delay: 0.05, dur: 0.45, x: xEStart, x1: xEEnd, y: yLogo + 21, h: 7, rad: 3, color: shell.Palette.Accent, host: bye, sceneFade: true},
		}},
		// Closing dot bookend mirroring the opening dot of minimē.
		{at: 2.40, prims: []*prim{{kind: primDot, dur: 0.20, outAt: 2.60, outDur: 0.30, outEase: util.EaseInCubic, alphaFollows: true, r: 5, cx: float64(w) / 2, cy: yLogo + 46, color: shell.Palette.Accent}}},
	}}
}

// chargingScene lays out the charger-idle screen for a w×h screen.
func chargingScene(w, h int) *scene {
	const (
		titleSize = 58.0
		hintSize  = 13.0
	)
	// Dotless ı: the accent dot is the only dot in the word, and it is what animates.
	title := "chargıng"
	tw := shell.TextWidth(title, titleSize, shell.WeightBold)
	x := (float64(w) - tw) / 2
	y := float64(h)/2 - 40

	hint := "Press POWER to start"
	hw := shell.TextWidth(hint, hintSize, shell.WeightBold)

	letter := func(prefix, glyph string) float64 {
		return x + shell.TextWidth(prefix, titleSize, shell.WeightBold) + shell.TextWidth(glyph, titleSize, shell.WeightBold)/2
	}
	stops := []dotStop{
		{at: 0.30, x: letter("ch", "a")},
		{at: 0.95, x: letter("cha", "r")},
		{at: 1.60, x: letter("charg", "g")},
		{at: 2.25, x: letter("charg", "ı")},
	}

	return &scene{steps: []step{
		{at: 0, prims: []*prim{
			{kind: primWord, text: title, x: x, y: y, size: titleSize, weight: shell.WeightBold, color: shell.Palette.Text},
			{kind: primWord, text: hint, x: (float64(w) - hw) / 2, y: float64(h - 64), size: hintSize, weight: shell.WeightBold, color: shell.Palette.TextMuted},
			{kind: primHopDot, cy: y + 12, r: 4, color: shell.Palette.Accent, stops: stops},
		}},
	}}
}

// --- Splash state ---

// splashFIFOPath returns the optional status FIFO path for boot progress.
func SplashFIFOPath() string {
	if p := os.Getenv("MINIME_SPLASH_FIFO"); p != "" {
		return p
	}
	return "/run/minime-splash.fifo"
}

// SplashState drives a scene's clock, its optional boot jingle and the
// progress pill fed by the status FIFO. The same state is shared by every
// renderer (pre-Ebiten DRM/fbdev, the status and charging screens, and the
// Ebiten boot splash), so the clock never restarts at a handoff.
type SplashState struct {
	build func(w, h int) *scene

	scMu sync.Mutex
	sc   *scene
	sw   int
	sh   int

	mu        sync.Mutex
	started   bool
	start     time.Time
	hasStatus bool
	statusMsg string
	statusPct float64
	stopCh    chan struct{}

	audioReady func() (*shell.SoundEffects, bool)
	jingle     func(*shell.SoundEffects)
	doneAt     float64
	holdStatus bool
}

// scene returns the built scene for a screen size, rebuilding if it changed.
func (s *SplashState) scene(w, h int) *scene {
	s.scMu.Lock()
	defer s.scMu.Unlock()
	if s.sc == nil || s.sw != w || s.sh != h {
		s.sc = s.build(w, h)
		s.sw, s.sh = w, h
	}
	return s.sc
}

// newBootSplash returns a splash whose clock and chime start together once
// the audio device exists. The idle first frame (the accent dot) covers the
// audio warm-up instead.
func NewBootSplash(audioReady func() (*shell.SoundEffects, bool), fifoPath string) *SplashState {
	s := &SplashState{
		build:      bootScene,
		doneAt:     2.10,
		holdStatus: true,
		audioReady: audioReady,
		jingle:     (*shell.SoundEffects).PlayBoot,
		stopCh:     make(chan struct{}),
	}
	if fifoPath != "" {
		go s.watchStatusFIFO(fifoPath)
	}
	return s
}

func newShutdownSplash(audioReady func() (*shell.SoundEffects, bool)) *SplashState {
	return &SplashState{
		build:      shutdownScene,
		doneAt:     2.95,
		audioReady: audioReady,
		jingle:     (*shell.SoundEffects).PlayShutdown,
		stopCh:     make(chan struct{}),
	}
}

// newInstantSplash returns a splash whose clock is already running: no audio
// gate and no jingle, for the initramfs screens that have no audio device.
func newInstantSplash(build func(w, h int) *scene) *SplashState {
	return &SplashState{
		build:   build,
		started: true,
		start:   time.Now(),
		stopCh:  make(chan struct{}),
	}
}

// Elapsed reports the animation time and whether it has started. Before the
// audio device is ready the splash shows its idle first frame.
func (s *SplashState) Elapsed() (float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return 0, false
	}
	return time.Since(s.start).Seconds(), true
}

func (s *SplashState) Close() {
	if s == nil {
		return
	}
	select {
	case <-s.stopCh:
	default:
		close(s.stopCh)
	}
}

func (s *SplashState) watchStatusFIFO(path string) {
	for {
		select {
		case <-s.stopCh:
			return
		default:
		}
		f, err := os.Open(path)
		if err != nil {
			select {
			case <-s.stopCh:
				return
			case <-time.After(100 * time.Millisecond):
				continue
			}
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			s.applyStatusLine(sc.Text())
		}
		if err := sc.Err(); err != nil {
			fmt.Fprintf(os.Stderr, "splash status fifo: %v\n", err)
		}
		_ = f.Close()
	}
}

func (s *SplashState) applyStatusLine(line string) {
	line = strings.TrimSpace(line)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case line == "CLEAR" || line == "DONE":
		s.hasStatus = false
		s.statusMsg = ""
		s.statusPct = 0
	case strings.HasPrefix(line, "STATUS "):
		rest := strings.TrimPrefix(line, "STATUS ")
		msg, pctStr, hasPct := strings.Cut(rest, "|")
		s.statusMsg = strings.TrimSpace(msg)
		s.statusPct = -1
		if hasPct {
			if v, err := strconv.ParseFloat(strings.TrimSpace(pctStr), 64); err == nil {
				s.statusPct = max(0, min(1, v))
			}
		}
		s.hasStatus = s.statusMsg != ""
	}
}

// Update advances the splash. Returns true when the sequence is complete.
// The first call that sees the audio device ready starts the clock and plays
// the chime from its first sample, so the notes stay on the words they
// belong to. Both renderers call Update; only one of them gets to start the
// sequence.
func (s *SplashState) Update() bool {
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if !started {
		var sfx *shell.SoundEffects
		ready := true
		if s.audioReady != nil {
			sfx, ready = s.audioReady()
		}
		// Wait while the audio warm-up is still running: its retry loop owns
		// the deadline, and it reports done when it finished either way. A
		// broken audio server then starts the animation silently instead of
		// pinning the splash on its idle frame.
		if !ready {
			return false
		}
		s.mu.Lock()
		if s.started {
			s.mu.Unlock()
		} else {
			s.started = true
			s.start = time.Now()
			s.mu.Unlock()
			if s.jingle != nil {
				s.jingle(sfx)
			}
		}
	}
	t, _ := s.Elapsed()
	if s.doneAt <= 0 || t < s.doneAt {
		return false
	}
	if s.holdStatus {
		s.mu.Lock()
		busy := s.hasStatus
		s.mu.Unlock()
		if busy {
			return false
		}
	}
	return true
}

// Draw renders the scene through Ebiten primitives plus the status pill.
func (s *SplashState) Draw(screen *ebiten.Image) {
	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	screen.Fill(shell.Palette.BG)
	t, _ := s.Elapsed()
	s.scene(w, h).draw(ebitenCanvas{dst: screen}, t)
	s.drawPillE(screen, w, h)
}

// drawCPU renders the scene through the CPU rasterizer plus the status pill.
func (s *SplashState) drawCPU(dst *image.RGBA, fonts *cpuFonts) {
	b := dst.Bounds()
	t, _ := s.Elapsed()
	s.scene(b.Dx(), b.Dy()).draw(cpuCanvas{dst: dst, fonts: fonts}, t)
	s.drawPillC(dst, b.Dx(), b.Dy(), fonts)
}

func (s *SplashState) status() (bool, string, float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasStatus, s.statusMsg, s.statusPct
}

// drawPillE draws the boot-progress pill with Ebiten primitives.
func (s *SplashState) drawPillE(dst *ebiten.Image, w, h int) {
	hasStatus, msg, pct := s.status()
	if !hasStatus {
		return
	}
	const pw, ph = 256, 38
	px0 := (w - pw) / 2
	py0 := h - 72
	shell.DrawSurface(dst, image.Rect(px0, py0, px0+pw, py0+ph), shell.SurfaceOptions{
		Radius:  shell.RadiusPill,
		Fill:    shell.Palette.Surface,
		Border:  shell.Palette.Border,
		BorderW: 1,
	})
	shell.DrawText(dst, msg, float64(w)/2, float64(py0+7), shell.TextOptions{
		Size:   shell.TextSmall,
		Weight: shell.WeightSemiBold,
		Color:  shell.Palette.Text,
		Align:  shell.AlignCenter,
	})
	if pct >= 0 {
		bx0, by0, bx1, by1 := px0+24, py0+27, px0+pw-24, py0+32
		shell.DrawSurface(dst, image.Rect(bx0, by0, bx1, by1), shell.SurfaceOptions{
			Radius: 2,
			Fill:   shell.Palette.SurfaceMuted,
		})
		fw := int(float64(bx1-bx0) * pct)
		if fw > 4 {
			shell.DrawSurface(dst, image.Rect(bx0, by0, bx0+fw, by1), shell.SurfaceOptions{
				Radius: 2,
				Fill:   shell.Palette.Accent,
			})
		}
	}
}

// drawPillC draws the boot-progress pill with the CPU rasterizer.
func (s *SplashState) drawPillC(dst *image.RGBA, w, h int, fonts *cpuFonts) {
	hasStatus, msg, pct := s.status()
	if !hasStatus {
		return
	}
	const pw, ph = 256, 38
	px0 := (w - pw) / 2
	py0 := h - 72
	fillRoundedRectRGBA(dst, px0, py0, px0+pw, py0+ph, ph/2, shell.Palette.Surface)
	if face := fonts.get(13, shell.WeightRegular); face != nil {
		mw := face.width(msg)
		face.draw(dst, msg, float64(px0)+(float64(pw)-mw)/2, float64(py0+7), shell.Palette.Text)
	}
	if pct >= 0 {
		bx0, by0, bx1, by1 := px0+24, py0+27, px0+pw-24, py0+32
		fillRoundedRectRGBA(dst, bx0, by0, bx1, by1, 2, shell.Palette.SurfaceMuted)
		fw := int(float64(bx1-bx0) * pct)
		if fw > 4 {
			fillRoundedRectRGBA(dst, bx0, by0, bx0+fw, by1, 2, shell.Palette.Accent)
		}
	}
}

// --- Drivers ---

// runSceneDisplay pumps paint->present at 30fps until paint reports the scene
// finished or quit closes. paint draws one frame into frame and returns
// whether the scene is done.
func runSceneDisplay(d directDisplay, frame *image.RGBA, quit <-chan struct{}, paint func() bool) {
	ticker := time.NewTicker(time.Second / 30)
	defer ticker.Stop()
	for {
		done := paint()
		d.present(frame)
		if done {
			return
		}
		select {
		case <-quit:
			return
		case <-ticker.C:
		}
	}
}

// runFramebufferSplash paints the boot animation through the kernel's fbdev
// console instead of DRM. It deliberately takes no DRM master, so Ebiten can
// initialize on the main goroutine at the same time. The shared splash clock
// keeps the animation and chime in step across the handoff.
func RunFramebufferSplash(s *SplashState, stop <-chan struct{}) {
	if s == nil {
		return
	}
	fb, err := openFramebufferConsole()
	if err != nil {
		util.BootProfile("splash.fb.open.failed")
		return
	}
	defer fb.close()

	util.BootProfile("splash.fb.open.done")
	_ = os.WriteFile("/sys/class/graphics/fb0/blank", []byte("0\n"), 0644)
	setConsoleGraphicsMode()

	fonts := newCPUFonts(shell.UIFontData())
	// Paint the whole console buffer. fbcon shows part of it when the buffer is
	// taller than the visible mode (drm_fbdev_overalloc), and the scene centres
	// itself, so a frame smaller than the buffer would land in a corner instead
	// of the middle of the screen.
	frame := image.NewRGBA(image.Rect(0, 0, fb.w, fb.h))

	runSceneDisplay(fb, frame, stop, scenePainter(s, fonts, frame))
}

// scenePainter returns the per-tick callback runSceneDisplay invokes: tick
// the splash, fill the frame with the theme background, draw the scene
// through the CPU rasterizer and record the one-time boot-profile marks.
func scenePainter(s *SplashState, fonts *cpuFonts, frame *image.RGBA) func() bool {
	wasStarted, firstFrame := false, true
	return func() bool {
		done := s.Update()
		_, started := s.Elapsed()
		if started && !wasStarted {
			wasStarted = true
			util.BootProfile("splash.animation-started")
		}
		draw.Draw(frame, frame.Bounds(), image.NewUniform(shell.Palette.BG), image.Point{}, draw.Src)
		s.drawCPU(frame, fonts)
		if firstFrame {
			util.BootProfile("splash.first-frame")
			firstFrame = false
		}
		return done
	}
}

// splashMaxWidth and splashMaxHeight cap the modeline the pre-Ebiten splash
// modesets. The splash is a few words and a dot on a flat background, so a 4K
// mode buys it nothing while costing a 3840x2160 dumb buffer and a CPU blit per
// frame. A TV advertises 4K as its preferred mode, so the cap picks the largest
// mode that fits instead: 720p, the same output Ebiten is set up for, so the
// handoff does not change the picture. Ebitengine chooses for itself after it.
// largest mode that fits instead. Ebitengine chooses for itself after the
// handoff.
const (
	splashMaxWidth  = platform.HDMIWidth
	splashMaxHeight = platform.HDMIHeight
)

// preferredSplashMode picks the connector mode for the splash: the largest one
// that fits the cap, preferring the advertised preferred mode when it fits.
// Every mode is acceptable when none fits, so an unusual panel still lights up.
func preferredSplashMode(modes []drmModeModeInfo) drmModeModeInfo {
	fits := func(m drmModeModeInfo) bool {
		return int(m.hdisplay) <= splashMaxWidth && int(m.vdisplay) <= splashMaxHeight
	}
	var best drmModeModeInfo
	for _, m := range modes {
		if !fits(m) {
			continue
		}
		if m.typ&drmModeTypePreferred != 0 {
			return m
		}
		// Compare in int: hdisplay and vdisplay are uint16, so a direct product
		// wraps and 1280x720 (921600) would compare as 4096.
		if best.hdisplay == 0 || int(m.hdisplay)*int(m.vdisplay) > int(best.hdisplay)*int(best.vdisplay) {
			best = m
		}
	}
	if best.hdisplay != 0 {
		return best
	}
	for _, m := range modes {
		if m.typ&drmModeTypePreferred != 0 {
			return m
		}
	}
	return modes[0]
}

// runPreEbitenSplash renders the boot or shutdown splash directly to a DRM
// dumb buffer before Ebitengine/Mesa initializes, optionally running bgInit in
// parallel. Returns true when handled on DRM, false to fall back to
// Ebitengine. The splash clock starts once the audio device is ready, so the
// animation and its chime stay in sync; powering up the codec costs about a
// second on these SoCs, and it used to run before the screen was lit.
func RunPreEbitenSplash(shutdown bool, audioReady func() (*shell.SoundEffects, bool), fifoPath string, bgInit func()) bool {
	util.BootProfile("drm.open.begin")
	disp, err := openDRMDumbDisplay()
	if err != nil {
		fmt.Fprintf(os.Stderr, "boot-profile elapsed=%s stage=drm.open.failed error=%q\n",
			util.BootElapsed().Round(time.Millisecond), err)
		if bgInit != nil {
			bgInit()
		}
		return false
	}
	util.BootProfile("drm.open.done")
	defer disp.close()

	var bgDone chan struct{}
	if bgInit != nil {
		bgDone = make(chan struct{})
		go func() {
			bgInit()
			close(bgDone)
		}()
	}

	fonts := newCPUFonts(shell.UIFontData())
	var splash *SplashState
	if shutdown {
		splash = newShutdownSplash(audioReady)
	} else {
		splash = NewBootSplash(audioReady, fifoPath)
	}
	defer splash.Close()

	frame := image.NewRGBA(image.Rect(0, 0, disp.w, disp.h))
	runSceneDisplay(disp, frame, nil, scenePainter(splash, fonts, frame))

	if bgDone != nil {
		<-bgDone
	}

	// Keep the finished logo on the panel across the DRM-to-Ebitengine handoff.
	// Dropping DRM master otherwise hands the display back to fbcon, which
	// repaints black until Mesa and Ebitengine present their first frame.
	if fb, err := openFramebufferConsole(); err == nil {
		setConsoleGraphicsMode()
		fb.present(frame)
		fb.close()
	}
	return true
}

// runChargingScreen draws the charger-idle screen and waits for the power
// key. It runs from the initramfs, before OpenRC and the launcher exist, and
// returns an exit code: 0 to continue booting, 1 when the caller should power
// off. Plugging in a charger starts the SoC, so without this the handheld
// would boot its whole OS just to charge — and would stay powered (and warm)
// all night on the charger.
const chargingScreenTimeout = 5 * time.Second

func RunChargingScreen() int {
	util.BootProfile("charging.drm.begin")
	disp, err := openInitramfsDisplay()
	if err != nil {
		// No display to draw on; fall back to a normal boot rather than
		// powering off a device the user cannot see.
		util.BootProfile("charging.drm.failed")
		return 0
	}
	util.BootProfile("charging.drm.done")
	defer disp.close()

	fonts := newCPUFonts(shell.UIFontData())
	splash := newInstantSplash(chargingScene)
	frame := image.NewRGBA(image.Rect(0, 0, disp.w, disp.h))

	quit := make(chan struct{})
	code := 0
	go func() {
		defer close(quit)
		if !platform.WaitForPowerKey(chargingScreenTimeout) {
			code = 1
		}
	}()

	firstFrame := true
	runSceneDisplay(disp, frame, quit, func() bool {
		draw.Draw(frame, frame.Bounds(), image.NewUniform(shell.Palette.BG), image.Point{}, draw.Src)
		splash.drawCPU(frame, fonts)
		if firstFrame {
			util.BootProfile("charging.first-frame")
			firstFrame = false
		}
		return false
	})
	return code
}

// runStatusScreen draws the boot splash with a progress pill fed by the
// status FIFO. It runs from the initramfs while the SD card is expanded, so
// the first boot shows the Minime wordmark instead of a black panel. It
// returns when the writer closes the FIFO (the expansion is over) or after a
// hard timeout.
func RunStatusScreen(fifo string) int {
	disp, err := openInitramfsDisplay()
	if err != nil {
		return 0
	}
	defer disp.close()

	fonts := newCPUFonts(shell.UIFontData())
	splash := newInstantSplash(bootScene)

	done := make(chan struct{})
	if fifo != "" {
		go func() {
			defer close(done)
			f, err := os.Open(fifo)
			if err != nil {
				return
			}
			defer func() { _ = f.Close() }()
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				splash.applyStatusLine(sc.Text())
			}
			if err := sc.Err(); err != nil {
				fmt.Fprintf(os.Stderr, "status fifo: %v\n", err)
			}
		}()
	} else {
		close(done)
	}

	quit := make(chan struct{})
	go func() {
		select {
		case <-done:
		case <-time.After(30 * time.Minute):
		}
		close(quit)
	}()

	frame := image.NewRGBA(image.Rect(0, 0, disp.w, disp.h))
	runSceneDisplay(disp, frame, quit, func() bool {
		draw.Draw(frame, frame.Bounds(), image.NewUniform(shell.Palette.BG), image.Point{}, draw.Src)
		splash.drawCPU(frame, fonts)
		return false
	})
	return 0
}

// openInitramfsDisplay opens the DRM output for a pre-OpenRC screen. The
// panel driver can probe slightly after /init starts, so the first attempt is
// retried for a moment instead of letting the screen silently fall through.
func openInitramfsDisplay() (*drmDumbDisplay, error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		disp, err := openDRMDumbDisplay()
		if err == nil {
			return disp, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}
