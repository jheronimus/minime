package main

import (
	"bufio"
	"bytes"
	"image"
	"image/color"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/vector"
)

// SoundEffects synthesizes and plays lightweight PSG UI haptics and
// boot/shutdown chimes directly into the shared AudioService (48 kHz stereo).
type SoundEffects struct {
	audio    *AudioService
	settings *SettingsStore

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
	if p != nil {
		p.Play()
	}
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
			ease := 1.0 - math.Pow(1.0-gp, 3)
			freq := note.f0 + (note.f1-note.f0)*ease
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
// animations, optional progress pill, and Volume Up/Down VT toggling.
type splashState struct {
	shutdown     bool
	start        time.Time
	consoleShown bool
	jinglePlayed bool
	sfx          *SoundEffects

	mu        sync.Mutex
	hasStatus bool
	statusMsg string
	statusPct float64
	stopCh    chan struct{}
}

func newBootSplash(sfx *SoundEffects, fifoPath string) *splashState {
	s := &splashState{
		start:  time.Now(),
		sfx:    sfx,
		stopCh: make(chan struct{}),
	}
	if sfx != nil {
		sfx.PlayBoot()
		s.jinglePlayed = true
	}
	if fifoPath != "" {
		go s.watchStatusFIFO(fifoPath)
	}
	return s
}

func newShutdownSplash(sfx *SoundEffects) *splashState {
	s := &splashState{
		shutdown: true,
		start:    time.Now(),
		sfx:      sfx,
		stopCh:   make(chan struct{}),
	}
	if sfx != nil {
		sfx.PlayShutdown()
		s.jinglePlayed = true
	}
	return s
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

// Update advances the splash animation and handles Volume Up/Down VT toggling.
// Returns true when the splash sequence is complete.
func (s *splashState) Update(input *InputService) bool {
	if input != nil {
		input.Poll()
		for {
			select {
			case ev := <-input.Events():
				switch ev {
				case HotkeyVolumeUp:
					if !s.consoleShown {
						s.consoleShown = true
						switchVT(2)
					}
				case HotkeyVolumeDown:
					if s.consoleShown {
						s.consoleShown = false
						switchVT(1)
					}
				}
			default:
				goto drained
			}
		}
	}
drained:
	elapsed := time.Since(s.start).Seconds()
	if s.shutdown {
		return elapsed >= 2.95 && !s.consoleShown
	}
	s.mu.Lock()
	busy := s.hasStatus
	s.mu.Unlock()
	return elapsed >= 2.10 && !busy && !s.consoleShown
}

func easeOutCubic(t float64) float64 {
	t = max(0, min(1, t))
	return 1.0 - math.Pow(1.0-t, 3)
}

func easeOutBack(t float64) float64 {
	t = max(0, min(1, t))
	const c1 = 1.70158
	const c3 = c1 + 1.0
	return 1.0 + c3*math.Pow(t-1.0, 3) + c1*math.Pow(t-1.0, 2)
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

	if s.consoleShown {
		drawText(screen, "Console output (tty2) — press Vol- to return", float64(w)/2, float64(h)/2-10, TextOptions{
			Size:  textSmall,
			Color: theme.textMuted,
			Align: alignCenter,
		})
		return
	}

	t := time.Since(s.start).Seconds()
	const logoSize = 68.0
	yLogo := float64(h)/2 - 54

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
