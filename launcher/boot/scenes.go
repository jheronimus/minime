// The splash screens and the beat-driven scene model that describes them: each
// screen is one function building a scene of timed beats, and the same beats
// carry both the picture and the jingle notes.
package boot

import (
	"image"
	"image/color"
	"math"

	"github.com/jheronimus/minime/launcher/shell"

	"github.com/hajimehoshi/ebiten/v2"
)

func withAlpha(c color.RGBA, a float64) color.RGBA {
	c.A = uint8(max(0, min(255, int(float64(c.A)*a))))
	return c
}

// --- Scene model ---

// easeOutBack and easeInCubic are the splash-only animation curves.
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
	ease         easeFunc // progress curve; nil = shell.EaseOutCubic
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
		e = shell.EaseOutCubic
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
			e = shell.EaseOutCubic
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
			pr := shell.EaseOutCubic((t - (to.at - 0.20)) / 0.20)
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
	shell.DrawCircle(c.dst, x, y, r, col)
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
	scale float64
}

func (c cpuCanvas) circle(x, y, r float64, col color.RGBA) {
	fillCircleRGBA(c.dst, x*c.scale, y*c.scale, r*c.scale, col)
}

func (c cpuCanvas) word(text string, x, y, size, weight float64, col color.RGBA) {
	if face := c.fonts.get(size, weight); face != nil {
		face.draw(c.dst, text, x*c.scale, y*c.scale, col)
	}
}

func (c cpuCanvas) bar(x, y, w, h, rad float64, col color.RGBA) {
	fillRoundedRectRGBA(c.dst,
		int(math.Round(x*c.scale)), int(math.Round(y*c.scale)),
		int(math.Round((x+w)*c.scale)), int(math.Round((y+h)*c.scale)),
		int(math.Round(rad*c.scale)), col)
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
				oe = easeInCubic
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
	sf := 1.0
	if s.fadeAt > 0 && t >= s.fadeAt {
		sf = max(0, 1-easeInCubic((t-s.fadeAt)/s.fadeDur))
	}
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
	logoSize    = 68.0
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

// BootJingle and ShutdownJingle are the scenes' scores rendered for the
// audio engine. Sound has no layout, so the scenes are built without a
// screen size and only their notes are kept. They are functions rather than
// vars so the embedded font is guaranteed to be initialized first.
func BootJingle() shell.Sound     { return bootScene(0, 0).Sound() }
func ShutdownJingle() shell.Sound { return shutdownScene(0, 0).Sound() }

// bootScene lays out the "minimē" boot score for a w×h screen.
func bootScene(w, h int) *scene {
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
		return &prim{kind: primWord, dur: dur, ease: easeOutBack, fade: fade, rise: 14, text: text, x: x, y: yLogo, size: logoSize, weight: shell.WeightBold, color: shell.Palette.Text}
	}
	me := word("me", xStart+wMi+wNi, 0.22, 0.10)

	return &scene{steps: []step{
		// The opening dot is also the idle frame shown while audio warms up.
		{at: 0, prims: []*prim{{kind: primDot, dur: 0.25, ease: easeOutBack, r: 5, cx: float64(w) / 2, cy: yLogo + 46, until: 0.30, color: shell.Palette.Accent}}},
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
	yLogo := float64(h)/2 - 54

	wGood := shell.TextWidth("good", logoSize, shell.WeightBold)
	wBye := shell.TextWidth("bye", logoSize, shell.WeightBold)
	wBy := shell.TextWidth("by", logoSize, shell.WeightBold)
	totalW := wGood + wBye
	xStart := (float64(w) - totalW) / 2
	xEStart := xStart + wGood + wBy + 3
	xEEnd := xStart + totalW - 3

	word := func(text string, x float64, dur, fade float64) *prim {
		return &prim{kind: primWord, dur: dur, ease: shell.EaseOutCubic, fade: fade, rise: -8, text: text, x: x, y: yLogo, size: logoSize, weight: shell.WeightBold, color: shell.Palette.Text, sceneFade: true}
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
		{at: 2.40, prims: []*prim{{kind: primDot, dur: 0.20, outAt: 2.60, outDur: 0.30, outEase: easeInCubic, alphaFollows: true, r: 5, cx: float64(w) / 2, cy: yLogo + 46, color: shell.Palette.Accent}}},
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
