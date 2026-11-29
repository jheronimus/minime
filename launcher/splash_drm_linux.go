//go:build linux

package main

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/sys/unix"
)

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

type drmModeGetEncoder struct {
	encoderID      uint32
	encoderType    uint32
	crtcID         uint32
	possibleCRTCs  uint32
	possibleClones uint32
}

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
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, req, uintptr(arg))
		if errno == unix.EINTR || errno == unix.EAGAIN {
			continue
		}
		if errno != 0 {
			return errno
		}
		return nil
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

func openDRMDumbDisplay() (*drmDumbDisplay, error) {
	cardPath := findConnectedDRMCard()
	if cardPath == "" {
		return nil, fmt.Errorf("no DRM card found")
	}
	f, err := os.OpenFile(cardPath, os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	fd := f.Fd()
	_ = drmIoctl(fd, drmIoctlSetMaster, nil)

	var res drmModeCardRes
	if err := drmIoctl(fd, drmIoctlModeGetRes, unsafe.Pointer(&res)); err != nil {
		_ = f.Close()
		return nil, err
	}
	if res.countConnectors == 0 || res.countCRTCs == 0 {
		_ = f.Close()
		return nil, fmt.Errorf("no DRM connectors/CRTCs")
	}

	connIDs := make([]uint32, res.countConnectors)
	crtcIDs := make([]uint32, res.countCRTCs)
	res.connectorIDPtr = uint64(uintptr(unsafe.Pointer(&connIDs[0])))
	res.crtcIDPtr = uint64(uintptr(unsafe.Pointer(&crtcIDs[0])))
	if err := drmIoctl(fd, drmIoctlModeGetRes, unsafe.Pointer(&res)); err != nil {
		_ = f.Close()
		return nil, err
	}
	runtime.KeepAlive(connIDs)
	runtime.KeepAlive(crtcIDs)

	var chosenConn uint32
	var chosenCRTC uint32
	var chosenMode drmModeModeInfo

	for _, cid := range connIDs {
		var conn drmModeGetConnector
		conn.connectorID = cid
		if err := drmIoctl(fd, drmIoctlModeGetConn, unsafe.Pointer(&conn)); err != nil {
			continue
		}
		if conn.connection != drmConnectorConnected || conn.countModes == 0 {
			continue
		}
		modes := make([]drmModeModeInfo, conn.countModes)
		conn.modesPtr = uint64(uintptr(unsafe.Pointer(&modes[0])))
		if err := drmIoctl(fd, drmIoctlModeGetConn, unsafe.Pointer(&conn)); err != nil {
			continue
		}
		runtime.KeepAlive(modes)

		chosenConn = cid
		chosenMode = modes[0]
		for _, m := range modes {
			if m.typ&drmModeTypePreferred != 0 {
				chosenMode = m
				break
			}
		}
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
		return nil, fmt.Errorf("no connected DRM mode")
	}

	create := drmModeCreateDumb{
		width:  uint32(chosenMode.hdisplay),
		height: uint32(chosenMode.vdisplay),
		bpp:    32,
	}
	if err := drmIoctl(fd, drmIoctlModeCreateDumb, unsafe.Pointer(&create)); err != nil {
		_ = f.Close()
		return nil, err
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
		return nil, err
	}

	mapReq := drmModeMapDumb{handle: create.handle}
	if err := drmIoctl(fd, drmIoctlModeMapDumb, unsafe.Pointer(&mapReq)); err != nil {
		_ = drmIoctl(fd, drmIoctlModeRmFB, unsafe.Pointer(&fb.fbID))
		dest := drmModeDestroyDumb{handle: create.handle}
		_ = drmIoctl(fd, drmIoctlModeDestroyDumb, unsafe.Pointer(&dest))
		_ = f.Close()
		return nil, err
	}

	mmapBuf, err := unix.Mmap(int(fd), int64(mapReq.offset), int(create.size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		_ = drmIoctl(fd, drmIoctlModeRmFB, unsafe.Pointer(&fb.fbID))
		dest := drmModeDestroyDumb{handle: create.handle}
		_ = drmIoctl(fd, drmIoctlModeDestroyDumb, unsafe.Pointer(&dest))
		_ = f.Close()
		return nil, err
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
		_ = drmIoctl(fd, drmIoctlModeRmFB, unsafe.Pointer(&fb.fbID))
		dest := drmModeDestroyDumb{handle: create.handle}
		_ = drmIoctl(fd, drmIoctlModeDestroyDumb, unsafe.Pointer(&dest))
		_ = f.Close()
		return nil, err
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

func (d *drmDumbDisplay) present(src *image.RGBA) {
	w := min(d.w, src.Bounds().Dx())
	h := min(d.h, src.Bounds().Dy())
	for y := range h {
		rowOff := y * d.pitch
		srcOff := y * src.Stride
		for x := range w {
			si := srcOff + x*4
			di := rowOff + x*4
			// RGBA -> XRGB8888 (B, G, R, X in little-endian memory)
			d.mmapBuf[di+0] = src.Pix[si+2]
			d.mmapBuf[di+1] = src.Pix[si+1]
			d.mmapBuf[di+2] = src.Pix[si+0]
			d.mmapBuf[di+3] = 0xFF
		}
	}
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

func drawTextCPU(dst *image.RGBA, face font.Face, s string, x, yBaseline int, c color.RGBA) {
	d := &font.Drawer{
		Dst:  dst,
		Src:  image.NewUniform(c),
		Face: face,
		Dot:  fixed.P(x, yBaseline),
	}
	d.DrawString(s)
}

func measureCPU(face font.Face, s string) int {
	return font.MeasureString(face, s).Round()
}

// runPreEbitenSplash renders the boot or shutdown splash directly to a DRM dumb
// buffer before Ebitengine/Mesa initializes, optionally running bgInit in
// parallel. Returns true when handled on DRM, false to fall back to Ebitengine.
func runPreEbitenSplash(shutdown bool, sfx *SoundEffects, fifoPath string, bgInit func()) bool {
	disp, err := openDRMDumbDisplay()
	if err != nil {
		if bgInit != nil {
			bgInit()
		}
		return false
	}
	defer disp.close()

	var bgDone chan struct{}
	if bgInit != nil {
		bgDone = make(chan struct{})
		go func() {
			bgInit()
			close(bgDone)
		}()
	}

	parsed, err := opentype.Parse(fontTTF)
	if err != nil {
		if bgDone != nil {
			<-bgDone
		}
		return false
	}
	faceLogo, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: 68, DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		if bgDone != nil {
			<-bgDone
		}
		return false
	}
	defer func() { _ = faceLogo.Close() }()

	faceSub, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: 13, DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		if bgDone != nil {
			<-bgDone
		}
		return false
	}
	defer func() { _ = faceSub.Close() }()

	var splash *splashState
	if shutdown {
		splash = newShutdownSplash(sfx)
	} else {
		splash = newBootSplash(sfx, fifoPath)
	}
	defer splash.Close()

	// Play jingle immediately with Frame 1 on the dumb buffer.
	if sfx != nil {
		if shutdown {
			sfx.PlayShutdown()
		} else {
			sfx.PlayBoot()
		}
	}

	frame := image.NewRGBA(image.Rect(0, 0, disp.w, disp.h))
	start := time.Now()
	ticker := time.NewTicker(time.Second / 30)
	defer ticker.Stop()

	for {
		t := time.Since(start).Seconds()
		draw.Draw(frame, frame.Bounds(), image.NewUniform(theme.bg), image.Point{}, draw.Src)

		yBase := disp.h/2 + 12
		if shutdown {
			wGood := measureCPU(faceLogo, "good")
			wBye := measureCPU(faceLogo, "bye")
			wBy := measureCPU(faceLogo, "by")
			totalW := wGood + wBye
			xStart := (disp.w - totalW) / 2
			xEStart := xStart + wGood + wBy + 3
			xEEnd := xStart + totalW - 3

			fadeOut := 1.0
			if t >= 2.00 {
				fadeOut = max(0.0, 1.0-easeInCubic((t-2.00)/0.55))
			}
			if t >= 0.25 && fadeOut > 0 {
				p1 := easeOutCubic((t - 0.25) / 0.22)
				a1 := min(1.0, (t-0.25)/0.14) * fadeOut
				dy1 := int((1.0 - p1) * -8)
				drawTextCPU(frame, faceLogo, "good", xStart, yBase+dy1, withAlpha(theme.text, a1))

				if t >= 0.55 {
					p2 := easeOutCubic((t - 0.55) / 0.26)
					a2 := min(1.0, (t-0.55)/0.16) * fadeOut
					dy2 := int((1.0 - p2) * -8)
					drawTextCPU(frame, faceLogo, "bye", xStart+wGood, yBase+dy2, withAlpha(theme.text, a2))

					pm := easeOutCubic((t - 0.60) / 0.45)
					if pm > 0 {
						barW := int(max(6.0, float64(xEEnd-xEStart)*pm))
						by := yBase - 45 + dy2
						fillRoundedRectRGBA(frame, xEStart, by, xEStart+barW, by+7, 3, withAlpha(theme.accent, a2))
					}
				}
			}
			if t >= 2.40 {
				var dp float64
				if t < 2.60 {
					dp = easeOutCubic((t - 2.40) / 0.20)
				} else {
					dp = max(0.0, 1.0-easeInCubic((t-2.60)/0.30))
				}
				if dp > 0 {
					fillCircleRGBA(frame, float64(disp.w)/2, float64(yBase-20), max(1.0, 5.0*dp), withAlpha(theme.accent, dp))
				}
			}
			disp.present(frame)
			if t >= 2.95 {
				break
			}
		} else {
			wMi := measureCPU(faceLogo, "mi")
			wNi := measureCPU(faceLogo, "ni")
			wMe := measureCPU(faceLogo, "me")
			wM := measureCPU(faceLogo, "m")
			totalW := wMi + wNi + wMe
			xStart := (disp.w - totalW) / 2
			xEStart := xStart + wMi + wNi + wM + 3
			xEEnd := xStart + totalW - 3

			if t < 0.30 {
				p := easeOutBack(t / 0.25)
				fillCircleRGBA(frame, float64(disp.w)/2, float64(yBase-20), max(1.0, 5.0*p), theme.accent)
			} else {
				p1 := easeOutBack((t - 0.30) / 0.16)
				a1 := min(1.0, (t-0.30)/0.08)
				dy1 := int((1.0 - p1) * 14)
				drawTextCPU(frame, faceLogo, "mi", xStart, yBase+dy1, withAlpha(theme.text, a1))

				if t >= 0.48 {
					p2 := easeOutBack((t - 0.48) / 0.16)
					a2 := min(1.0, (t-0.48)/0.08)
					dy2 := int((1.0 - p2) * 14)
					drawTextCPU(frame, faceLogo, "ni", xStart+wMi, yBase+dy2, withAlpha(theme.text, a2))
				}
				if t >= 0.68 {
					p3 := easeOutBack((t - 0.68) / 0.22)
					a3 := min(1.0, (t-0.68)/0.10)
					dy3 := int((1.0 - p3) * 14)
					drawTextCPU(frame, faceLogo, "me", xStart+wMi+wNi, yBase+dy3, withAlpha(theme.text, a3))

					pm := easeOutCubic((t - 0.72) / 0.40)
					if pm > 0 {
						barW := int(max(6.0, float64(xEEnd-xEStart)*pm))
						by := yBase - 45 + dy3
						fillRoundedRectRGBA(frame, xEStart, by, xEStart+barW, by+7, 3, withAlpha(theme.accent, a3))
					}
				}
			}

			splash.mu.Lock()
			hasStatus := splash.hasStatus
			msg := splash.statusMsg
			pct := splash.statusPct
			splash.mu.Unlock()

			if hasStatus {
				const pw, ph = 256, 38
				px0 := (disp.w - pw) / 2
				py0 := disp.h - 72
				fillRoundedRectRGBA(frame, px0, py0, px0+pw, py0+ph, ph/2, theme.surface)
				mw := measureCPU(faceSub, msg)
				drawTextCPU(frame, faceSub, msg, px0+(pw-mw)/2, py0+20, theme.text)
				if pct >= 0 {
					bx0, by0, bx1, by1 := px0+24, py0+27, px0+pw-24, py0+32
					fillRoundedRectRGBA(frame, bx0, by0, bx1, by1, 2, theme.surfaceMuted)
					fw := int(float64(bx1-bx0) * pct)
					if fw > 4 {
						fillRoundedRectRGBA(frame, bx0, by0, bx0+fw, by1, 2, theme.accent)
					}
				}
			}

			disp.present(frame)
			if t >= 2.10 && !hasStatus {
				break
			}
		}

		<-ticker.C
	}

	if bgDone != nil {
		<-bgDone
	}
	return true
}
