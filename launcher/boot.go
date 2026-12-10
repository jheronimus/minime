// Boot/charging/shutdown splash, synthesized interface sounds, pre-Ebiten
// DRM/framebuffer presentation, and the restart (`RestartUI`) / power-off
// (`PowerOff`) paths including boot logging.
package main

import (
	"bufio"
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/oto/v3"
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

// SoundEffects synthesizes and plays lightweight PSG UI haptics and
// boot/shutdown chimes directly into the shared AudioService (48 kHz stereo).
type SoundEffects struct {
	audio    *AudioService
	settings *SettingsStore

	mu      sync.Mutex
	players []*oto.Player

	navPCM      []byte
	enterPCM    []byte
	backPCM     []byte
	bootPCM     []byte
	shutdownPCM []byte
}

// NewSoundEffects pre-synthesizes all UI and splash PCM buffers once.
func NewSoundEffects(audio *AudioService, settings *SettingsStore) *SoundEffects {
	return &SoundEffects{
		audio:       audio,
		settings:    settings,
		navPCM:      synthBlipPCM(0.022, 600.0, 480.0, 0.11, 5.5, 0.45),
		enterPCM:    synthBlipPCM(0.052, 440.0, 587.33, 0.13, 4.2, 0.50),
		backPCM:     synthBlipPCM(0.052, 523.25, 392.00, 0.12, 4.5, 0.45),
		bootPCM:     synthBootJinglePCM(),
		shutdownPCM: synthShutdownJinglePCM(),
	}
}

func (s *SoundEffects) enabled() bool {
	if s == nil {
		return false
	}
	if s.settings == nil {
		return true
	}
	return s.settings.Snapshot().SoundsEnabled()
}

func (s *SoundEffects) play(pcm []byte) {
	if s == nil || s.audio == nil || len(pcm) == 0 {
		return
	}
	p := s.audio.NewPlayer(bytes.NewReader(pcm))
	if p == nil {
		return
	}
	p.Play()

	// Retain active oto.Player instances until playback finishes so GC
	// finalizers cannot close the audio stream mid-jingle.
	s.mu.Lock()
	kept := s.players[:0]
	for _, prev := range s.players {
		if prev.IsPlaying() {
			kept = append(kept, prev)
		}
	}
	kept = append(kept, p)
	s.players = kept
	s.mu.Unlock()
}

// PlayNav plays the faint key/row navigation tick when interface sounds are enabled.
func (s *SoundEffects) PlayNav() {
	if s.enabled() {
		s.play(s.navPCM)
	}
}

// PlayEnter plays the faint ascending cue when entering a screen.
func (s *SoundEffects) PlayEnter() {
	if s.enabled() {
		s.play(s.enterPCM)
	}
}

// PlayBack plays the faint descending cue when leaving a screen.
func (s *SoundEffects) PlayBack() {
	if s.enabled() {
		s.play(s.backPCM)
	}
}

// PlayBoot plays the minimē startup chime.
func (s *SoundEffects) PlayBoot() { s.play(s.bootPCM) }

// PlayShutdown plays the goodbyē power-off chime.
func (s *SoundEffects) PlayShutdown() { s.play(s.shutdownPCM) }

func psgPulse(phase, duty float64) float64 {
	if math.Mod(phase, 1.0) < duty {
		return 1.0
	}
	return -1.0
}

func psgTriangle(phase float64) float64 {
	p := math.Mod(phase, 1.0)
	return 4.0*math.Abs(p-0.5) - 1.0
}

func encodeStereoPCM(buf []float64) []byte {
	out := make([]byte, len(buf)*4)
	for i, v := range buf {
		if v > 0.95 {
			v = 0.95
		} else if v < -0.95 {
			v = -0.95
		}
		sample := int16(v * 32767)
		lo, hi := byte(sample), byte(sample>>8)
		off := i * 4
		out[off], out[off+1] = lo, hi
		out[off+2], out[off+3] = lo, hi
	}
	return out
}

func applyLowPass(buf []float64, alpha float64) {
	var prev float64
	for i := range buf {
		prev += alpha * (buf[i] - prev)
		buf[i] = prev
	}
}

func synthBlipPCM(durS, f0, f1, amp, decayRate, triMix float64) []byte {
	n := int(outputSampleRate * durS)
	buf := make([]float64, n)
	var phase float64
	for i := range n {
		t := float64(i) / float64(max(1, n-1))
		freq := f0 + (f1-f0)*(1.0-(1.0-t)*(1.0-t))
		phase += freq / outputSampleRate
		atk := min(1.0, float64(i)/(0.002*outputSampleRate))
		env := atk * math.Exp(-decayRate*t) * (1.0 - math.Pow(t, 6))
		val := triMix*psgTriangle(phase) + (1.0-triMix)*math.Sin(2.0*math.Pi*phase)
		buf[i] = val * amp * env
	}
	applyLowPass(buf, 0.38)
	return encodeStereoPCM(buf)
}

type jingleNote struct {
	startS  float64
	durS    float64
	f0      float64
	f1      float64
	amp     float64
	relRate float64
	glide   float64
}

func synthJingleNotes(totalDur float64, notes []jingleNote) []byte {
	n := int(outputSampleRate * totalDur)
	buf := make([]float64, n)
	for _, note := range notes {
		i0 := int(note.startS * outputSampleRate)
		i1 := min(n, int((note.startS+note.durS)*outputSampleRate))
		var phase float64
		for i := i0; i < i1; i++ {
			nt := float64(i-i0) / float64(max(1, i1-i0))
			gp := min(1.0, nt/note.glide)
			freq := note.f0 + (note.f1-note.f0)*easeOutCubic(gp)
			phase += freq / outputSampleRate

			atk := min(1.0, float64(i-i0)/(0.010*outputSampleRate))
			var rel float64
			if note.durS > 0.25 {
				rel = math.Exp(-note.relRate * nt)
			} else {
				rel = math.Exp(-2.0*nt) * (1.0 - math.Pow(nt, 4))
			}
			val := 0.35*psgPulse(phase, 0.50) + 0.45*psgTriangle(phase) + 0.20*math.Sin(2.0*math.Pi*phase)
			buf[i] += val * note.amp * atk * rel
		}
	}
	applyLowPass(buf, 0.42)
	return encodeStereoPCM(buf)
}

func synthBootJinglePCM() []byte {
	// v1_gba_chime: mi-ni-mē (G4 · A4 · C#5->D5)
	return synthJingleNotes(1.45, []jingleNote{
		{startS: 0.30, durS: 0.12, f0: 392.00, f1: 392.00, amp: 0.25, relRate: 3.2, glide: 0.12},
		{startS: 0.48, durS: 0.12, f0: 440.00, f1: 440.00, amp: 0.27, relRate: 3.2, glide: 0.12},
		{startS: 0.68, durS: 0.60, f0: 554.37, f1: 587.33, amp: 0.32, relRate: 3.2, glide: 0.12},
	})
}

func synthShutdownJinglePCM() []byte {
	// Down-tempo descending good-byē (D5 · A4->G4)
	return synthJingleNotes(1.65, []jingleNote{
		{startS: 0.25, durS: 0.24, f0: 587.33, f1: 587.33, amp: 0.26, relRate: 2.4, glide: 0.30},
		{startS: 0.55, durS: 0.95, f0: 440.00, f1: 392.00, amp: 0.30, relRate: 3.0, glide: 0.30},
	})
}

// splashFIFOPath returns the optional status FIFO path for boot progress.
func splashFIFOPath() string {
	if p := os.Getenv("MINIME_SPLASH_FIFO"); p != "" {
		return p
	}
	return "/run/minime-splash.fifo"
}

// splashState drives both the boot ("minimē") and shutdown ("goodbyē")
// animations and optional progress pill.
type splashState struct {
	shutdown   bool
	started    bool
	start      time.Time
	created    time.Time
	sfx        *SoundEffects
	audioReady func() (*SoundEffects, bool)

	mu        sync.Mutex
	hasStatus bool
	statusMsg string
	statusPct float64
	stopCh    chan struct{}
}

// newBootSplash returns a splash whose clock and chime start together once the
// audio device exists. The animation is a score: each note is timed to the word
// it belongs to, so starting the visuals before the sound is audible leaves the
// jingle behind the animation. The idle first frame (the accent dot) covers the
// audio warm-up instead, and the same state is shared by the framebuffer
// renderer that runs before Ebiten and by the Ebiten renderer that takes over,
// so the clock never restarts at the handoff.
func newBootSplash(audioReady func() (*SoundEffects, bool), fifoPath string) *splashState {
	s := &splashState{
		created:    time.Now(),
		audioReady: audioReady,
		stopCh:     make(chan struct{}),
	}
	if fifoPath != "" {
		go s.watchStatusFIFO(fifoPath)
	}
	return s
}

// Elapsed reports the animation time and whether it has started. Before the
// audio device is ready the splash shows its idle first frame.
func (s *splashState) Elapsed() (float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return 0, false
	}
	return time.Since(s.start).Seconds(), true
}

func newShutdownSplash(sfx *SoundEffects) *splashState {
	return &splashState{
		shutdown: true,
		created:  time.Now(),
		sfx:      sfx,
		stopCh:   make(chan struct{}),
	}
}

func (s *splashState) Close() {
	if s == nil {
		return
	}
	select {
	case <-s.stopCh:
	default:
		close(s.stopCh)
	}
}

func (s *splashState) watchStatusFIFO(path string) {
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
		_ = f.Close()
	}
}

func (s *splashState) applyStatusLine(line string) {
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

// Update advances the splash animation. Returns true when the sequence is complete.
// The first call that sees the audio device ready starts the clock and plays the
// chime from its first sample, so the notes stay on the words they belong to.
// Both renderers call Update; only one of them gets to start the sequence.
func (s *splashState) Update() bool {
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()

	if !started {
		var sfx *SoundEffects
		ready := false
		switch {
		case s.shutdown:
			sfx, ready = s.sfx, true
		case s.audioReady != nil:
			sfx, ready = s.audioReady()
		default:
			sfx, ready = s.sfx, true
		}
		// A broken or missing audio server must not pin the splash on its idle
		// frame: after the wait, the animation starts silently instead.
		if !ready && time.Since(s.created) < bootSplashAudioWait {
			return false
		}
		s.mu.Lock()
		if s.started {
			s.mu.Unlock()
		} else {
			s.started = true
			s.start = time.Now()
			s.sfx = sfx
			s.mu.Unlock()
			if sfx != nil {
				if s.shutdown {
					sfx.PlayShutdown()
				} else {
					sfx.PlayBoot()
				}
			}
		}
	}
	t, _ := s.Elapsed()
	if s.shutdown {
		return t >= 2.95
	}
	s.mu.Lock()
	busy := s.hasStatus
	s.mu.Unlock()
	return t >= 2.10 && !busy
}

func easeOutCubic(t float64) float64 {
	t = max(0, min(1, t))
	u := 1.0 - t
	return 1.0 - u*u*u
}

func easeOutBack(t float64) float64 {
	t = max(0, min(1, t))
	const c1 = 1.70158
	const c3 = c1 + 1.0
	u := t - 1.0
	return 1.0 + c3*u*u*u + c1*u*u
}

func easeInCubic(t float64) float64 {
	t = max(0, min(1, t))
	return t * t * t
}

func withAlpha(c color.RGBA, a float64) color.RGBA {
	c.A = uint8(max(0, min(255, int(float64(c.A)*a))))
	return c
}

// Draw renders the boot ("minimē") or shutdown ("goodbyē") typographic splash.
func (s *splashState) Draw(screen *ebiten.Image) {
	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	screen.Fill(theme.bg)

	t, started := s.Elapsed()
	const logoSize = 68.0
	yLogo := float64(h)/2 - 54
	if !started {
		// Idle frame while the audio device warms up: the dot the animation
		// opens on, matching the framebuffer renderer across the handoff.
		vector.FillCircle(screen, float32(w)/2, float32(yLogo+46), 1, theme.accent, true)
		return
	}

	if s.shutdown {
		s.drawShutdownLogo(screen, w, yLogo, logoSize, t)
		return
	}
	s.drawBootLogo(screen, w, h, yLogo, logoSize, t)
}

func (s *splashState) drawBootLogo(screen *ebiten.Image, w, h int, yLogo, logoSize, t float64) {
	wMi := textWidth("mi", logoSize, weightBold)
	wNi := textWidth("ni", logoSize, weightBold)
	wMe := textWidth("me", logoSize, weightBold)
	wM := textWidth("m", logoSize, weightBold)
	totalW := wMi + wNi + wMe
	xStart := (float64(w) - totalW) / 2
	xEStart := xStart + wMi + wNi + wM + 3
	xEEnd := xStart + totalW - 3

	if t < 0.30 {
		p := easeOutBack(t / 0.25)
		r := float32(max(1.0, 5.0*p))
		vector.FillCircle(screen, float32(w)/2, float32(yLogo+46), r, theme.accent, true)
	} else {
		p1 := easeOutBack((t - 0.30) / 0.16)
		a1 := min(1.0, (t-0.30)/0.08)
		dy1 := (1.0 - p1) * 14
		drawText(screen, "mi", xStart, yLogo+dy1, TextOptions{Size: logoSize, Weight: weightBold, Color: withAlpha(theme.text, a1)})

		if t >= 0.48 {
			p2 := easeOutBack((t - 0.48) / 0.16)
			a2 := min(1.0, (t-0.48)/0.08)
			dy2 := (1.0 - p2) * 14
			drawText(screen, "ni", xStart+wMi, yLogo+dy2, TextOptions{Size: logoSize, Weight: weightBold, Color: withAlpha(theme.text, a2)})
		}

		if t >= 0.68 {
			p3 := easeOutBack((t - 0.68) / 0.22)
			a3 := min(1.0, (t-0.68)/0.10)
			dy3 := (1.0 - p3) * 14
			drawText(screen, "me", xStart+wMi+wNi, yLogo+dy3, TextOptions{Size: logoSize, Weight: weightBold, Color: withAlpha(theme.text, a3)})

			pm := easeOutCubic((t - 0.72) / 0.40)
			if pm > 0 {
				barW := max(6.0, (xEEnd-xEStart)*pm)
				by := int(yLogo + 21 + dy3)
				drawSurface(screen, image.Rect(int(xEStart), by, int(xEStart+barW), by+7), SurfaceOptions{
					Radius: 3,
					Fill:   withAlpha(theme.accent, a3),
				})
			}
		}
	}

	s.mu.Lock()
	hasStatus := s.hasStatus
	msg := s.statusMsg
	pct := s.statusPct
	s.mu.Unlock()

	if !hasStatus {
		return
	}

	const pw, ph = 256, 38
	px0 := (w - pw) / 2
	py0 := h - 72
	drawSurface(screen, image.Rect(px0, py0, px0+pw, py0+ph), SurfaceOptions{
		Radius:  radiusPill,
		Fill:    theme.surface,
		Border:  theme.border,
		BorderW: 1,
	})
	drawText(screen, msg, float64(w)/2, float64(py0+7), TextOptions{
		Size:   textSmall,
		Weight: weightSemiBold,
		Color:  theme.text,
		Align:  alignCenter,
	})
	if pct >= 0 {
		bx0, by0, bx1, by1 := px0+24, py0+27, px0+pw-24, py0+32
		drawSurface(screen, image.Rect(bx0, by0, bx1, by1), SurfaceOptions{
			Radius: 2,
			Fill:   theme.surfaceMuted,
		})
		fw := int(float64(bx1-bx0) * pct)
		if fw > 4 {
			drawSurface(screen, image.Rect(bx0, by0, bx0+fw, by1), SurfaceOptions{
				Radius: 2,
				Fill:   theme.accent,
			})
		}
	}
}

func (s *splashState) drawShutdownLogo(screen *ebiten.Image, w int, yLogo, logoSize, t float64) {
	wGood := textWidth("good", logoSize, weightBold)
	wBye := textWidth("bye", logoSize, weightBold)
	wBy := textWidth("by", logoSize, weightBold)
	totalW := wGood + wBye
	xStart := (float64(w) - totalW) / 2
	xEStart := xStart + wGood + wBy + 3
	xEEnd := xStart + totalW - 3

	fadeOut := 1.0
	if t >= 2.00 {
		fadeOut = max(0.0, 1.0-easeInCubic((t-2.00)/0.55))
	}
	if t >= 0.25 && fadeOut > 0 {
		p1 := easeOutCubic((t - 0.25) / 0.22)
		a1 := min(1.0, (t-0.25)/0.14) * fadeOut
		dy1 := (1.0 - p1) * -8
		drawText(screen, "good", xStart, yLogo+dy1, TextOptions{Size: logoSize, Weight: weightBold, Color: withAlpha(theme.text, a1)})

		if t >= 0.55 {
			p2 := easeOutCubic((t - 0.55) / 0.26)
			a2 := min(1.0, (t-0.55)/0.16) * fadeOut
			dy2 := (1.0 - p2) * -8
			drawText(screen, "bye", xStart+wGood, yLogo+dy2, TextOptions{Size: logoSize, Weight: weightBold, Color: withAlpha(theme.text, a2)})

			pm := easeOutCubic((t - 0.60) / 0.45)
			if pm > 0 {
				barW := max(6.0, (xEEnd-xEStart)*pm)
				by := int(yLogo + 21 + dy2)
				drawSurface(screen, image.Rect(int(xEStart), by, int(xEStart+barW), by+7), SurfaceOptions{
					Radius: 3,
					Fill:   withAlpha(theme.accent, a2),
				})
			}
		}
	}

	// Closing pink dot bookend mirroring the opening dot of minimē.
	if t >= 2.40 {
		var dp float64
		if t < 2.60 {
			dp = easeOutCubic((t - 2.40) / 0.20)
		} else {
			dp = max(0.0, 1.0-easeInCubic((t-2.60)/0.30))
		}
		if dp > 0 {
			r := float32(max(1.0, 5.0*dp))
			vector.FillCircle(screen, float32(w)/2, float32(yLogo+46), r, withAlpha(theme.accent, dp), true)
		}
	}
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
		// IoctlSetInt forwards its argument verbatim to ioctl(2), so giving it
		// the pointer's bit pattern hands the kernel the struct pointer the DRM
		// ioctl expects. Unlike unix.Syscall(SYS_IOCTL), this wrapper is not
		// deprecated on darwin, where the DRM path compiles but never runs.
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

func openDRMDumbDisplay() (*drmDumbDisplay, error) {
	cardPath := findConnectedDRMCard()
	if cardPath == "" {
		return nil, fmt.Errorf("no DRM card found")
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
		return nil, fmt.Errorf("no DRM connectors/CRTCs")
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
		if connectorErr != nil {
			return nil, fmt.Errorf("no connected DRM mode: %w", connectorErr)
		}
		return nil, fmt.Errorf("no connected DRM mode")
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
		_ = drmIoctl(fd, drmIoctlModeRmFB, unsafe.Pointer(&fb.fbID))
		dest := drmModeDestroyDumb{handle: create.handle}
		_ = drmIoctl(fd, drmIoctlModeDestroyDumb, unsafe.Pointer(&dest))
		_ = f.Close()
		return nil, fmt.Errorf("map DRM dumb buffer: %w", err)
	}

	mmapBuf, err := unix.Mmap(int(fd), int64(mapReq.offset), int(create.size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		_ = drmIoctl(fd, drmIoctlModeRmFB, unsafe.Pointer(&fb.fbID))
		dest := drmModeDestroyDumb{handle: create.handle}
		_ = drmIoctl(fd, drmIoctlModeDestroyDumb, unsafe.Pointer(&dest))
		_ = f.Close()
		return nil, fmt.Errorf("mmap DRM dumb buffer: %w", err)
	}

	// Fill the buffer with the splash background before modesetting so the
	// panel lights up off-white instead of flashing the buffer's initial black.
	for i := 0; i+3 < len(mmapBuf); i += 4 {
		mmapBuf[i+0] = theme.bg.B
		mmapBuf[i+1] = theme.bg.G
		mmapBuf[i+2] = theme.bg.R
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
		_ = drmIoctl(fd, drmIoctlModeRmFB, unsafe.Pointer(&fb.fbID))
		dest := drmModeDestroyDumb{handle: create.handle}
		_ = drmIoctl(fd, drmIoctlModeDestroyDumb, unsafe.Pointer(&dest))
		_ = f.Close()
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
	return nil, fmt.Errorf("no usable framebuffer console")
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
	w := min(c.w-c.xoff, src.Bounds().Dx())
	h := min(c.h-c.yoff, src.Bounds().Dy())
	bytesPerPixel := c.bpp / 8
	for y := range h {
		row := c.buf[(c.yoff+y)*c.stride:]
		srcRow := src.Pix[y*src.Stride:]
		for x := range w {
			si := x * 4
			r, g, b := srcRow[si], srcRow[si+1], srcRow[si+2]
			di := (c.xoff + x) * bytesPerPixel
			switch c.bpp {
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

// setConsoleGraphicsMode pins the active VT out of text mode so fbcon does not
// repaint the frame painted into its buffer.
func setConsoleGraphicsMode() {
	f, err := os.OpenFile("/dev/tty0", os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_ = unix.IoctlSetInt(int(f.Fd()), kdSetMode, kdGraphics)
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

// draw renders s with its line-box top at yTop, matching Ebiten's drawText.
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

// runPreEbitenSplash renders the boot or shutdown splash directly to a DRM dumb
// buffer before Ebitengine/Mesa initializes, optionally running bgInit in
// parallel. Returns true when handled on DRM, false to fall back to Ebitengine.
//
// audio reports whether the sound effects (and therefore the audio device) are
// ready yet: the first frame goes up immediately, but the animation and its
// chime wait for audio so the two stay in sync. Powering up the codec costs
// about a second on these SoCs, and it used to run before the screen was lit.
// drawBootSplashCPU renders one boot-splash frame with the CPU rasterizer used
// by the framebuffer renderer. It mirrors splashState.Draw so the handoff to
// Ebiten at the same elapsed time is visually seamless.
func drawBootSplashCPU(dst *image.RGBA, w, h int, faceLogo, faceSub *cpuFont, splash *splashState, t float64, started bool) {
	yLogo := float64(h)/2 - 54

	if !started {
		fillCircleRGBA(dst, float64(w)/2, yLogo+46, 1, theme.accent)
		return
	}

	wMi := faceLogo.width("mi")
	wNi := faceLogo.width("ni")
	wMe := faceLogo.width("me")
	wM := faceLogo.width("m")
	totalW := wMi + wNi + wMe
	xStart := (float64(w) - totalW) / 2
	xEStart := xStart + wMi + wNi + wM + 3
	xEEnd := xStart + totalW - 3

	if t < 0.30 {
		p := easeOutBack(t / 0.25)
		fillCircleRGBA(dst, float64(w)/2, yLogo+46, max(1.0, 5.0*p), theme.accent)
	} else {
		p1 := easeOutBack((t - 0.30) / 0.16)
		a1 := min(1.0, (t-0.30)/0.08)
		dy1 := (1.0 - p1) * 14
		faceLogo.draw(dst, "mi", xStart, yLogo+dy1, withAlpha(theme.text, a1))

		if t >= 0.48 {
			p2 := easeOutBack((t - 0.48) / 0.16)
			a2 := min(1.0, (t-0.48)/0.08)
			dy2 := (1.0 - p2) * 14
			faceLogo.draw(dst, "ni", xStart+wMi, yLogo+dy2, withAlpha(theme.text, a2))
		}
		if t >= 0.68 {
			p3 := easeOutBack((t - 0.68) / 0.22)
			a3 := min(1.0, (t-0.68)/0.10)
			dy3 := (1.0 - p3) * 14
			faceLogo.draw(dst, "me", xStart+wMi+wNi, yLogo+dy3, withAlpha(theme.text, a3))

			pm := easeOutCubic((t - 0.72) / 0.40)
			if pm > 0 {
				barW := int(max(6.0, (xEEnd-xEStart)*pm))
				by := int(yLogo + 21 + dy3)
				fillRoundedRectRGBA(dst, int(xEStart), by, int(xEStart)+barW, by+7, 3, withAlpha(theme.accent, a3))
			}
		}
	}

	splash.mu.Lock()
	hasStatus := splash.hasStatus
	msg := splash.statusMsg
	pct := splash.statusPct
	splash.mu.Unlock()

	if hasStatus {
		drawStatusPillCPU(dst, w, h, faceSub, msg, pct)
	}
}

// drawStatusPillCPU renders the bottom progress pill with the CPU rasterizer,
// matching the Ebiten pill drawn by splashState.drawBootLogo.
func drawStatusPillCPU(dst *image.RGBA, w, h int, faceSub *cpuFont, msg string, pct float64) {
	const pw, ph = 256, 38
	px0 := (w - pw) / 2
	py0 := h - 72
	fillRoundedRectRGBA(dst, px0, py0, px0+pw, py0+ph, ph/2, theme.surface)
	mw := faceSub.width(msg)
	faceSub.draw(dst, msg, float64(px0)+(float64(pw)-mw)/2, float64(py0+7), theme.text)
	if pct >= 0 {
		bx0, by0, bx1, by1 := px0+24, py0+27, px0+pw-24, py0+32
		fillRoundedRectRGBA(dst, bx0, by0, bx1, by1, 2, theme.surfaceMuted)
		fw := int(float64(bx1-bx0) * pct)
		if fw > 4 {
			fillRoundedRectRGBA(dst, bx0, by0, bx0+fw, by1, 2, theme.accent)
		}
	}
}

// runFramebufferSplash paints the boot animation through the kernel's fbdev
// console instead of DRM. It deliberately takes no DRM master, so Ebiten can
// initialize on the main goroutine at the same time. The shared splash clock
// keeps the animation and chime in step across the handoff.
func runFramebufferSplash(s *splashState, stop <-chan struct{}) {
	if runtime.GOOS != "linux" || s == nil {
		return
	}
	fb, err := openFramebufferConsole()
	if err != nil {
		bootProfile("splash.fb.open.failed")
		return
	}
	defer fb.close()

	bootProfile("splash.fb.open.done")
	_ = os.WriteFile("/sys/class/graphics/fb0/blank", []byte("0\n"), 0644)
	setConsoleGraphicsMode()

	faceLogo, err := newCPUFont(fontTTF, 68, weightBold)
	if err != nil {
		return
	}
	faceSub, err := newCPUFont(fontTTF, 13, weightRegular)
	if err != nil {
		return
	}

	w, h := defaultWidth, defaultHeight
	if fb.w > 0 && fb.w < w {
		w = fb.w
	}
	if fb.h > 0 && fb.h < h {
		h = fb.h
	}
	frame := image.NewRGBA(image.Rect(0, 0, w, h))

	ticker := time.NewTicker(time.Second / 30)
	defer ticker.Stop()
	firstFrame := true
	wasStarted := false

	for {
		done := s.Update()
		t, started := s.Elapsed()
		if started && !wasStarted {
			wasStarted = true
			bootProfile("splash.animation-started")
		}
		draw.Draw(frame, frame.Bounds(), image.NewUniform(theme.bg), image.Point{}, draw.Src)
		drawBootSplashCPU(frame, w, h, faceLogo, faceSub, s, t, started)
		fb.present(frame)
		if firstFrame {
			bootProfile("splash.first-frame")
			firstFrame = false
		}
		if done {
			return
		}
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}

func runPreEbitenSplash(shutdown bool, audioReady func() (*SoundEffects, bool), fifoPath string, bgInit func()) bool {
	if runtime.GOOS != "linux" {
		if bgInit != nil {
			bgInit()
		}
		return false
	}
	bootProfile("drm.open.begin")
	disp, err := openDRMDumbDisplay()
	if err != nil {
		fmt.Fprintf(os.Stderr, "boot-profile elapsed=%s stage=drm.open.failed error=%q\n",
			time.Since(bootProfileStart).Round(time.Millisecond), err)
		if bgInit != nil {
			bgInit()
		}
		return false
	}
	bootProfile("drm.open.done")
	defer disp.close()

	var bgDone chan struct{}
	if bgInit != nil {
		bgDone = make(chan struct{})
		go func() {
			bgInit()
			close(bgDone)
		}()
	}

	bootProfile("splash.fonts.begin")
	faceLogo, err := newCPUFont(fontTTF, 68, weightBold)
	if err != nil {
		if bgDone != nil {
			<-bgDone
		}
		return false
	}
	faceSub, err := newCPUFont(fontTTF, 13, weightRegular)
	if err != nil {
		if bgDone != nil {
			<-bgDone
		}
		return false
	}
	bootProfile("splash.fonts.done")

	var splash *splashState
	if shutdown {
		splash = newShutdownSplash(nil)
	} else {
		splash = newBootSplash(nil, fifoPath)
	}
	defer splash.Close()

	frame := image.NewRGBA(image.Rect(0, 0, disp.w, disp.h))
	start := time.Now()
	started := false
	firstFrame := true
	recordFirstFrame := func() {
		if firstFrame {
			bootProfile("splash.first-frame")
			firstFrame = false
		}
	}
	ticker := time.NewTicker(time.Second / 30)
	defer ticker.Stop()

	for {
		if !started {
			if sfx, done := audioReady(); done {
				started = true
				start = time.Now()
				// Start the chime with the animation so the two line up.
				if sfx != nil {
					if shutdown {
						sfx.PlayShutdown()
					} else {
						sfx.PlayBoot()
					}
				}
				bootProfile("splash.animation-started")
			}
		}
		// Until audio is ready the idle frame is the animation's first frame:
		// the theme background and the opening dot.
		var t float64
		if started {
			t = time.Since(start).Seconds()
		}
		draw.Draw(frame, frame.Bounds(), image.NewUniform(theme.bg), image.Point{}, draw.Src)

		yLogo := float64(disp.h)/2 - 54
		if shutdown {
			wGood := faceLogo.width("good")
			wBye := faceLogo.width("bye")
			wBy := faceLogo.width("by")
			totalW := wGood + wBye
			xStart := (float64(disp.w) - totalW) / 2
			xEStart := xStart + wGood + wBy + 3
			xEEnd := xStart + totalW - 3

			fadeOut := 1.0
			if t >= 2.00 {
				fadeOut = max(0.0, 1.0-easeInCubic((t-2.00)/0.55))
			}
			if t >= 0.25 && fadeOut > 0 {
				p1 := easeOutCubic((t - 0.25) / 0.22)
				a1 := min(1.0, (t-0.25)/0.14) * fadeOut
				dy1 := (1.0 - p1) * -8
				faceLogo.draw(frame, "good", xStart, yLogo+dy1, withAlpha(theme.text, a1))

				if t >= 0.55 {
					p2 := easeOutCubic((t - 0.55) / 0.26)
					a2 := min(1.0, (t-0.55)/0.16) * fadeOut
					dy2 := (1.0 - p2) * -8
					faceLogo.draw(frame, "bye", xStart+wGood, yLogo+dy2, withAlpha(theme.text, a2))

					pm := easeOutCubic((t - 0.60) / 0.45)
					if pm > 0 {
						barW := int(max(6.0, (xEEnd-xEStart)*pm))
						by := int(yLogo + 21 + dy2)
						fillRoundedRectRGBA(frame, int(xEStart), by, int(xEStart)+barW, by+7, 3, withAlpha(theme.accent, a2))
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
					fillCircleRGBA(frame, float64(disp.w)/2, yLogo+46, max(1.0, 5.0*dp), withAlpha(theme.accent, dp))
				}
			}
			disp.present(frame)
			recordFirstFrame()
			if t >= 2.95 {
				break
			}
		} else {
			drawBootSplashCPU(frame, disp.w, disp.h, faceLogo, faceSub, splash, t, started)
			disp.present(frame)
			recordFirstFrame()
			splash.mu.Lock()
			hasStatus := splash.hasStatus
			splash.mu.Unlock()
			if t >= 2.10 && !hasStatus {
				break
			}
		}

		<-ticker.C
	}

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

// chargingScreenTimeout is how long the charger-idle screen waits for the power
// key before the device returns to the off state. Plugging in a charger starts
// the SoC, so without this the handheld would boot its whole OS just to charge —
// and would stay powered (and warm) all night on the charger.
const chargingScreenTimeout = 5 * time.Second

// bootSplashAudioWait bounds how long the boot animation waits for the audio
// device before starting without its chime.
const bootSplashAudioWait = 2500 * time.Millisecond

// runChargingScreen draws the charger-idle screen and waits for the power key.
// It runs from the initramfs, before OpenRC and the launcher exist, and returns
// an exit code: 0 to continue booting, 1 when the caller should power off.
func runChargingScreen() int {
	bootProfile("charging.drm.begin")
	disp, err := openInitramfsDisplay()
	if err != nil {
		// No display to draw on; fall back to a normal boot rather than
		// powering off a device the user cannot see.
		bootProfile("charging.drm.failed")
		return 0
	}
	bootProfile("charging.drm.done")
	defer disp.close()

	faceTitle, err := newCPUFont(fontTTF, 58, weightBold)
	if err != nil {
		return 0
	}
	// The hint is set in the wordmark's own face at a small size, not a
	// separate UI font.
	faceHint, err := newCPUFont(fontTTF, 13, weightBold)
	if err != nil {
		return 0
	}

	frame := image.NewRGBA(image.Rect(0, 0, disp.w, disp.h))
	paint := func(t float64) {
		draw.Draw(frame, frame.Bounds(), image.NewUniform(theme.bg), image.Point{}, draw.Src)
		drawChargingScreenCPU(frame, disp.w, disp.h, faceTitle, faceHint, t)
		disp.present(frame)
	}
	paint(0)
	bootProfile("charging.first-frame")

	boot := make(chan bool, 1)
	go func() { boot <- WaitForPowerKey(chargingScreenTimeout) }()
	ticker := time.NewTicker(time.Second / 30)
	defer ticker.Stop()
	start := time.Now()
	for {
		select {
		case pressed := <-boot:
			if pressed {
				return 0
			}
			return 1
		case <-ticker.C:
			paint(time.Since(start).Seconds())
		}
	}
}

// drawChargingScreenCPU renders the charger-idle screen in the bootsplash's
// typography and palette: the wordmark with the accent dot hopping into place
// over its dotless "ı", and a plain hint telling the user how to continue.
func drawChargingScreenCPU(dst *image.RGBA, w, h int, faceTitle, faceHint *cpuFont, t float64) {
	// Dotless i: the accent dot is the only dot in the word, and it is what
	// animates. "charging" is set with U+0131 in its place.
	title := "chargıng"
	tw := faceTitle.width(title)
	x := (float64(w) - tw) / 2
	y := float64(h)/2 - 40

	faceTitle.draw(dst, title, x, y, theme.text)

	if dotX, dotA, hop := chargingDot(faceTitle, x, t); dotA > 0 {
		// The dot sits where the dot of an i would: just above the x-height.
		fillCircleRGBA(dst, dotX, y+12+hop, 4, withAlpha(theme.accent, dotA))
	}

	const hint = "Press POWER to start"
	hw := faceHint.width(hint)
	faceHint.draw(dst, hint, (float64(w)-hw)/2, float64(h-64), theme.textMuted)
}

// chargingDot places the accent dot at time t: it fades in over the "a" after a
// short delay, hops across "r" and "g", and comes to rest over the dotless
// "ı", which is where the word's only dot belongs.
func chargingDot(faceTitle *cpuFont, x, t float64) (dotX, alpha, hop float64) {
	letter := func(prefix, glyph string) float64 {
		return x + faceTitle.width(prefix) + faceTitle.width(glyph)/2
	}
	stops := []struct {
		at float64
		x  float64
	}{
		{0.30, letter("ch", "a")},
		{0.95, letter("cha", "r")},
		{1.60, letter("charg", "g")},
		{2.25, letter("charg", "ı")},
	}
	if t < stops[0].at {
		return 0, 0, 0
	}
	alpha = min(1.0, (t-stops[0].at)/0.10)
	dotX = stops[0].x
	for i := 1; i < len(stops); i++ {
		from, to := stops[i-1], stops[i]
		if t < to.at {
			if t <= to.at-0.20 {
				dotX = from.x
				break
			}
			p := easeOutCubic((t - (to.at - 0.20)) / 0.20)
			dotX = from.x + (to.x-from.x)*p
			hop = -6 * math.Sin(math.Pi*p)
			break
		}
		dotX = to.x
	}
	return dotX, alpha, hop
}

// runStatusScreen draws the boot splash with a progress pill fed by the status
// FIFO. It runs from the initramfs while the SD card is expanded, so the first
// boot shows the Minime wordmark instead of a black panel. It returns when the
// writer closes the FIFO (the expansion is over) or after a hard timeout.
func runStatusScreen(fifo string) int {
	disp, err := openInitramfsDisplay()
	if err != nil {
		return 0
	}
	defer disp.close()

	faceLogo, err := newCPUFont(fontTTF, 68, weightBold)
	if err != nil {
		return 0
	}
	faceSub, err := newCPUFont(fontTTF, 13, weightRegular)
	if err != nil {
		return 0
	}

	// The animation starts with the state: there is no audio device in the
	// initramfs, and this screen is about progress, not the chime.
	splash := &splashState{started: true, start: time.Now(), stopCh: make(chan struct{})}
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
		}()
	} else {
		close(done)
	}

	frame := image.NewRGBA(image.Rect(0, 0, disp.w, disp.h))
	ticker := time.NewTicker(time.Second / 30)
	defer ticker.Stop()
	timeout := time.NewTimer(30 * time.Minute)
	defer timeout.Stop()
	for {
		select {
		case <-done:
			return 0
		case <-timeout.C:
			return 0
		case <-ticker.C:
			t, _ := splash.Elapsed()
			draw.Draw(frame, frame.Bounds(), image.NewUniform(theme.bg), image.Point{}, draw.Src)
			drawBootSplashCPU(frame, disp.w, disp.h, faceLogo, faceSub, splash, t, true)
			disp.present(frame)
		}
	}
}

// openInitramfsDisplay opens the DRM output for a pre-OpenRC screen. The panel
// driver can probe slightly after /init starts, so the first attempt is retried
// for a moment instead of letting the screen silently fall through.
func openInitramfsDisplay() (*drmDumbDisplay, error) {
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("no DRM on this platform")
	}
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

// launcherLog is the per-boot log file the launcher opens for itself. With the
// service running under supervise-daemon, the supervisor's stdio cannot point at
// the card (it would keep the FAT volume busy at shutdown, when the supervisor
// outlives the launcher), so the launcher owns the descriptor and closes it in
// releaseCardForShutdown.
var launcherLog *os.File

// initLogging points stderr at the per-boot log the init script names, so crash
// output survives the boot and the supervisor can keep its own stdio closed.
func initLogging() {
	path := os.Getenv("MINIME_LOG_FILE")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	launcherLog = f
	os.Stderr = f
}

// RestartUI re-executes the launcher in place. When a game is running its
// state is written to a temporary slot and carried across the exec; the next
// process resumes and deletes that slot. Used when the display output changes
// and Ebiten's GBM backend has to choose a connector again.
func RestartUI(session *GameSession, req *LaunchRequest) error {
	if runtime.GOOS != "linux" {
		return nil
	}

	env := make([]string, 0, len(os.Environ())+5)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "MINIME_LAUNCH_") || strings.HasPrefix(kv, "MINIME_RESTART_SLOT=") {
			continue
		}
		env = append(env, kv)
	}

	if session != nil && req != nil {
		session.Pause()
		slot := 0
		for _, s := range session.Slots() {
			if s.Slot >= slot {
				slot = s.Slot + 1
			}
		}
		if err := session.SaveStateSlot(slot); err != nil {
			// Restart the UI rather than leaving the device on a display that
			// no longer exists; the user's last manual save is still there.
			fmt.Fprintf(os.Stderr, "restart: saving temporary state: %v\n", err)
		} else {
			env = append(env,
				"MINIME_LAUNCH_ROM="+req.ROMPath,
				"MINIME_LAUNCH_CORE="+req.CorePath,
				"MINIME_LAUNCH_TITLE="+req.Title,
				"MINIME_LAUNCH_SLOT="+strconv.Itoa(slot),
				"MINIME_RESTART_SLOT="+strconv.Itoa(slot),
			)
		}
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve launcher executable: %w", err)
	}
	return syscall.Exec(exe, os.Args, env)
}

// PowerOff shuts the machine down, or restarts it when restart is set. Both
// endings share one path: the shutdown splash is drawn, the launcher lets go of
// the files it keeps open on the card, and only then is the power state asked
// for. init runs its shutdown runlevel afterwards, which flushes the FAT
// volumes and unmounts them; going straight to rebootDevice or poweroffDevice
// leaves the card mounted and dirty, and makes the initramfs fsck it next boot.
// audioReady reports the shutdown jingle once the audio device is up, so the
// animation is never held back by audio; nil plays it without sound.
func PowerOff(audioReady func() (*SoundEffects, bool), restart bool) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	if audioReady == nil {
		audioReady = func() (*SoundEffects, bool) { return nil, true }
	}

	// Ebiten has released the display by now, so the shutdown animation can own
	// the framebuffer again.
	runPreEbitenSplash(true, audioReady, "", nil)

	releaseCardForShutdown()
	_ = exec.Command("sync").Run()
	if restart {
		rebootDevice()
	} else {
		poweroffDevice()
	}
	return nil
}

// releaseCardForShutdown drops this process's references to the system card so
// the shutdown runlevel can actually unmount it: the launcher's working
// directory and its log file (stdout/stderr, opened by init.d/minime) both live
// on the card, and either one keeps the FAT volume busy.
func releaseCardForShutdown() {
	if root := appRoot(); root != "." {
		if wd, err := os.Getwd(); err == nil && (wd == root || strings.HasPrefix(wd, root+"/")) {
			_ = os.Chdir("/")
		}
	}
	// Nothing useful can be logged after this point, and a held log file is
	// enough to keep the card from unmounting.
	if launcherLog != nil {
		_ = launcherLog.Close()
		launcherLog = nil
	}
	_ = syscall.Close(1)
	_ = syscall.Close(2)
}
