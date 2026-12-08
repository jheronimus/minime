// ui.go holds the shared UI element library: theme, Nunito text, Lucide
// icons, rounded surfaces, game-media cards, menu rows, OSD notices, dialogs,
// and the status bar / key hint chrome. menu.go, browser.go and the launch
// prompt compose these elements into layouts; no screen defines its own.
package main

import (
	"bytes"
	"embed"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	_ "image/jpeg"
	_ "image/png"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
	textv2 "github.com/hajimehoshi/ebiten/v2/text/v2"
	"github.com/hajimehoshi/ebiten/v2/vector"
	"github.com/srwiley/oksvg"
	"github.com/srwiley/rasterx"
)

// Default window size used when the display cannot be probed (desktop,
// simulator) and no game session overrides the layout.
const (
	defaultWidth  = 640
	defaultHeight = 480
	// hdmiWidth/hdmiHeight is the TV output mode. The launcher still draws
	// its logical UI at defaultWidth×defaultHeight and scales it to fill this
	// frame, while gameplay keeps the core's own resolution.
	hdmiWidth  = 1280
	hdmiHeight = 720
)

// --- Theme ---

// Theme is one named Interface palette. Every element reads colors from the
// active theme, so switching is a single useTheme call.
type Theme struct {
	bg           color.RGBA // canvas behind everything
	surface      color.RGBA // cards, pills, dialogs
	surfaceMuted color.RGBA // secondary pills, tracks, keycaps
	border       color.RGBA
	text         color.RGBA
	textMuted    color.RGBA
	accent       color.RGBA // DMG pink
	onAccent     color.RGBA
	scrim        color.RGBA // backdrop dim behind modals
	shadow       color.RGBA // drop-shadow tint under floating surfaces

	// The full-screen menu replaces the card with text over a dimmed frame,
	// like MinUI and Allium; these are its backdrop and foreground colors.
	// They follow the palette: off-white with dark text in Light, near-black
	// with light text in Dark.
	menuScrim     color.RGBA
	menuText      color.RGBA
	menuTextMuted color.RGBA
}

// Palette from the design doc: DMG-inspired warm neutrals with magenta-pink.
// Light keeps the warm off-white canvas but uses true-black text — the warm
// charcoal read as light bleed on real screens.
var (
	lightTheme = Theme{
		bg:           color.RGBA{0xED, 0xEB, 0xE4, 0xFF},
		surface:      color.RGBA{0xFA, 0xF9, 0xF5, 0xFF},
		surfaceMuted: color.RGBA{0xE8, 0xE5, 0xDB, 0xFF},
		border:       color.RGBA{0xD8, 0xD5, 0xC9, 0xFF},
		text:         color.RGBA{0x17, 0x18, 0x1C, 0xFF},
		textMuted:    color.RGBA{0x87, 0x8E, 0x98, 0xFF},
		accent:       color.RGBA{0xBA, 0x29, 0x6C, 0xFF},
		onAccent:     color.RGBA{0xFF, 0xFF, 0xFF, 0xFF},
		scrim:        color.RGBA{0x18, 0x16, 0x14, 0x7E},
		shadow:       color.RGBA{0x17, 0x18, 0x1C, 0x30},

		menuScrim:     color.RGBA{0xED, 0xEB, 0xE4, 0xEE},
		menuText:      color.RGBA{0x17, 0x18, 0x1C, 0xFF},
		menuTextMuted: color.RGBA{0x87, 0x8E, 0x98, 0xFF},
	}
	darkTheme = Theme{
		bg:           color.RGBA{0x14, 0x14, 0x12, 0xFF},
		surface:      color.RGBA{0x1F, 0x1E, 0x1B, 0xFF},
		surfaceMuted: color.RGBA{0x2C, 0x2B, 0x27, 0xFF},
		border:       color.RGBA{0x3B, 0x39, 0x33, 0xFF},
		text:         color.RGBA{0xF0, 0xEE, 0xE4, 0xFF},
		textMuted:    color.RGBA{0x9B, 0x98, 0x8C, 0xFF},
		accent:       color.RGBA{0xBA, 0x29, 0x6C, 0xFF},
		onAccent:     color.RGBA{0xFF, 0xFF, 0xFF, 0xFF},
		scrim:        color.RGBA{0x00, 0x00, 0x00, 0x8C},
		shadow:       color.RGBA{0x00, 0x00, 0x00, 0x3C},

		menuScrim:     color.RGBA{0x14, 0x14, 0x12, 0xEE},
		menuText:      color.RGBA{0xF0, 0xEE, 0xE4, 0xFF},
		menuTextMuted: color.RGBA{0x9B, 0x98, 0x8C, 0xFF},
	}
)

// theme is the single active palette; screens never hardcode colors.
var theme = lightTheme

// useTheme switches the active Interface palette.
func useTheme(t Theme) { theme = t }

// interfaceThemes lists the palettes offered by the Interface row, in cycling
// order. The first entry is the default; persisted names from removed
// palettes fall back to it.
var interfaceThemes = []struct {
	name  string // settings + row value
	theme Theme
}{
	{"Light", lightTheme},
	{"Dark", darkTheme},
}

// themeIndexByName returns the interfaceThemes index for a persisted theme
// name, defaulting to the first palette for unknown or empty names.
func themeIndexByName(name string) int {
	for i, t := range interfaceThemes {
		if t.name == name {
			return i
		}
	}
	return 0
}

// --- Text ---

//go:embed fonts/Nunito.ttf
var fontTTF []byte

//go:embed fonts/Oswald.ttf
var oswaldTTF []byte

//go:embed fonts/CormorantGaramond.ttf
var cormorantGaramondTTF []byte

//go:embed fonts/RussoOne.ttf
var russoOneTTF []byte

// fontSource lazily parses the embedded Nunito variable font.
var fontSource = sync.OnceValue(func() *textv2.GoTextFaceSource {
	src, err := textv2.NewGoTextFaceSource(bytes.NewReader(fontTTF))
	if err != nil {
		panic("ui: parsing embedded Nunito font: " + err.Error())
	}
	return src
})

var wheelFontSources = [...]func() *textv2.GoTextFaceSource{
	sync.OnceValue(func() *textv2.GoTextFaceSource {
		src, err := textv2.NewGoTextFaceSource(bytes.NewReader(oswaldTTF))
		if err != nil {
			panic("ui: parsing embedded Oswald font: " + err.Error())
		}
		return src
	}),
	sync.OnceValue(func() *textv2.GoTextFaceSource {
		src, err := textv2.NewGoTextFaceSource(bytes.NewReader(cormorantGaramondTTF))
		if err != nil {
			panic("ui: parsing embedded Cormorant Garamond font: " + err.Error())
		}
		return src
	}),
	sync.OnceValue(func() *textv2.GoTextFaceSource {
		src, err := textv2.NewGoTextFaceSource(bytes.NewReader(russoOneTTF))
		if err != nil {
			panic("ui: parsing embedded Russo One font: " + err.Error())
		}
		return src
	}),
}

var wheelTitleColors = [...]color.RGBA{
	{0x26, 0x3B, 0x59, 0xFF},
	{0x49, 0x36, 0x5F, 0xFF},
	{0x71, 0x3D, 0x45, 0xFF},
	{0xA0, 0x52, 0x3D, 0xFF},
	{0x80, 0x60, 0x2F, 0xFF},
	{0x52, 0x63, 0x47, 0xFF},
	{0x35, 0x63, 0x5F, 0xFF},
	{0x53, 0x68, 0x79, 0xFF},
	{0x68, 0x5D, 0x52, 0xFF},
	{0x76, 0x5A, 0x68, 0xFF},
	{0x45, 0x53, 0x4F, 0xFF},
	{0x55, 0x51, 0x6E, 0xFF},
}

type wheelTitleStyle struct {
	font  int
	color color.RGBA
}

func wheelStyle(seed string) wheelTitleStyle {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(seed))
	n := hash.Sum64()
	return wheelTitleStyle{
		font:  int(n % uint64(len(wheelFontSources))),
		color: wheelTitleColors[(n>>17)%uint64(len(wheelTitleColors))],
	}
}

func wheelTextFace(font int, size float64) *textv2.GoTextFace {
	return &textv2.GoTextFace{Source: wheelFontSources[font](), Size: size}
}

// tagWght selects the weight axis of the variable font.
const tagWght = textv2.Tag(0x77676874) // 'wght'

// Font weights.
const (
	weightRegular  = 400
	weightSemiBold = 600
	weightBold     = 700
)

// Named text sizes, tuned for 640x480.
const (
	textTitle = 18.0
	textBody  = 14.0
	textSmall = 12.5
	textTiny  = 11.0
)

type textAlign uint8

const (
	alignLeft textAlign = iota
	alignCenter
	alignRight
)

// TextOptions styles one drawText call. Zero fields fall back to body-size,
// regular-weight theme text.
type TextOptions struct {
	Size   float64
	Weight float64
	Color  color.RGBA
	Align  textAlign
}

func textFace(size, weight float64) *textv2.GoTextFace {
	face := &textv2.GoTextFace{Source: fontSource(), Size: size}
	face.SetVariation(tagWght, float32(weight))
	return face
}

// textWidth returns the rendered width of s.
func textWidth(s string, size, weight float64) float64 {
	w, _ := textv2.Measure(s, textFace(size, weight), 0)
	return w
}

// textHeight returns the rendered line height of s.
func textHeight(s string, size, weight float64) float64 {
	_, h := textv2.Measure(s, textFace(size, weight), 0)
	return h
}

// drawText draws s anchored horizontally at x per the align option, with the
// line-box top at y.
func drawText(dst *ebiten.Image, s string, x, y float64, o TextOptions) {
	if o.Size == 0 {
		o.Size = textBody
	}
	if o.Weight == 0 {
		o.Weight = weightRegular
	}
	clr := o.Color
	if clr == (color.RGBA{}) {
		clr = theme.text
	}
	face := textFace(o.Size, o.Weight)
	opts := &textv2.DrawOptions{}
	opts.GeoM.Translate(x, y)
	opts.ColorScale.ScaleWithColor(clr)
	opts.LineSpacing = o.Size * 1.25
	switch o.Align {
	case alignCenter:
		opts.PrimaryAlign = textv2.AlignCenter
	case alignRight:
		opts.PrimaryAlign = textv2.AlignEnd
	}
	textv2.Draw(dst, s, face, opts)
}

// vcenterY returns the line-box top y that vertically centers size/weight
// text in a boxH tall band starting at y.
func vcenterY(y, boxH int, size, weight float64) int {
	return y + (boxH-int(textHeight("Ay", size, weight)))/2
}

// ellipsizeText shortens s to fit maxW on one line, ending with an ellipsis
// when text had to be dropped.
func ellipsizeText(s string, maxW, size, weight float64) string {
	if maxW <= 0 || textWidth(s, size, weight) <= maxW {
		return s
	}
	const ell = "…"
	ellW := textWidth(ell, size, weight)
	runes := []rune(s)
	for len(runes) > 0 {
		runes = runes[:len(runes)-1]
		cand := strings.TrimRight(string(runes), " ")
		if textWidth(cand, size, weight)+ellW <= maxW {
			return cand + ell
		}
	}
	return ell
}

// wrapText splits s into lines that each fit within maxW according to measure.
// When a line break is added, trailing short words (<= 3 runes) are carried to
// the next line, and trailing separator punctuation (:, -, –, —) is stripped.
func wrapText(s string, maxW float64, measure func(string) float64) []string {
	if s == "" || maxW <= 0 || measure(s) <= maxW {
		return []string{s}
	}
	words := strings.Fields(s)
	if len(words) == 0 {
		return []string{s}
	}

	var lines []string
	var cur []string

	for i := 0; i < len(words); i++ {
		w := words[i]
		candidate := w
		if len(cur) > 0 {
			candidate = strings.Join(cur, " ") + " " + w
		}
		if measure(candidate) <= maxW {
			cur = append(cur, w)
			continue
		}
		if len(cur) > 0 {
			// Carry trailing short words (<= 3 runes) to the next line and drop
			// trailing separator tokens so lines don't end on articles/prepositions.
			var carried []string
			for len(cur) > 1 {
				last := cur[len(cur)-1]
				stripped := strings.TrimRight(last, ":-–—")
				if stripped == "" {
					cur = cur[:len(cur)-1]
					continue
				}
				if len([]rune(stripped)) <= 3 {
					carried = append(carried, last)
					cur = cur[:len(cur)-1]
					continue
				}
				break
			}
			line := strings.TrimRight(strings.Join(cur, " "), " :-–—")
			if line == "" {
				line = strings.Join(cur, " ")
			}
			lines = append(lines, line)
			cur = nil

			if len(carried) > 0 {
				// Re-insert carried words (reversed back to original order) before w.
				for j, k := 0, len(carried)-1; j < k; j, k = j+1, k-1 {
					carried[j], carried[k] = carried[k], carried[j]
				}
				words = append(words[:i], append(carried, words[i:]...)...)
				i--
				continue
			}
		}
		// Single word wider than maxW: split by runes so it still fits.
		if measure(w) > maxW {
			part := ""
			for _, r := range w {
				next := part + string(r)
				if part != "" && measure(next) > maxW {
					if trimmed := strings.TrimRight(part, " :-–—"); trimmed != "" {
						lines = append(lines, trimmed)
					} else {
						lines = append(lines, part)
					}
					part = string(r)
				} else {
					part = next
				}
			}
			if part != "" {
				cur = []string{part}
			}
		} else {
			cur = []string{w}
		}
	}
	if len(cur) > 0 {
		lines = append(lines, strings.Join(cur, " "))
	}
	if len(lines) == 0 {
		return []string{s}
	}
	return lines
}

// Auto-scroll pacing for help text: hold the opening lines long enough to
// start reading, then advance one line per step. A step of 2.5s is a
// comfortable pace for the ~50-character lines core help strings produce.
const (
	autoScrollHold = 2 * time.Second
	autoScrollStep = 2500 * time.Millisecond
)

// AutoScrollOptions styles one auto-scrolling text block. Zero fields fall
// back to small muted text and the default pacing.
type AutoScrollOptions struct {
	Size   float64
	Weight float64
	Color  color.RGBA
	Hold   time.Duration // initial pause on the opening lines
	Step   time.Duration // how long each further line stays before scrolling on
}

// autoScrollLine returns the first line shown at elapsed for a wrapped block
// of lineCount lines with visible lines on screen. It holds at the start, then
// steps one line per step, rolling over to the beginning after the last line
// so the whole text can be read in a loop.
func autoScrollLine(lineCount, visible int, elapsed, hold, step time.Duration) int {
	if visible < 1 || lineCount <= visible {
		return 0
	}
	pages := lineCount - visible + 1
	if elapsed < hold || step <= 0 {
		return 0
	}
	return (int((elapsed-hold)/step) + 1) % pages
}

// drawAutoScrollText wraps text to r and draws the visible lines, starting at
// the top and scrolling up one line at a time so long help strings can be read
// without a separate screen. elapsed is measured from when the text appeared.
func drawAutoScrollText(dst *ebiten.Image, r image.Rectangle, text string, elapsed time.Duration, o AutoScrollOptions) {
	if r.Dx() <= 0 || r.Dy() <= 0 || text == "" {
		return
	}
	if o.Size == 0 {
		o.Size = textSmall
	}
	if o.Weight == 0 {
		o.Weight = weightRegular
	}
	if o.Color == (color.RGBA{}) {
		o.Color = theme.textMuted
	}
	if o.Hold == 0 {
		o.Hold = autoScrollHold
	}
	if o.Step == 0 {
		o.Step = autoScrollStep
	}
	lines := wrapText(text, float64(r.Dx()), func(s string) float64 {
		return textWidth(s, o.Size, o.Weight)
	})
	lineH := int(math.Round(o.Size * 1.25)) // matches drawText's LineSpacing
	visible := max(1, r.Dy()/lineH)
	start := autoScrollLine(len(lines), visible, elapsed, o.Hold, o.Step)
	y := r.Min.Y + max(0, (r.Dy()-visible*lineH)/2)
	for i := 0; i < visible && start+i < len(lines); i++ {
		drawText(dst, lines[start+i], float64(r.Min.X), float64(y+i*lineH),
			TextOptions{Size: o.Size, Weight: o.Weight, Color: o.Color})
	}
}

// --- Surfaces ---

// Corner radii shared across the design. radiusPill selects the stadium
// (fully-rounded) shape used by rows, pills and toasts.
const (
	radiusPill   float32 = -1
	radiusPanel  float32 = 12
	radiusCard   float32 = 16
	radiusThumb  float32 = 8
	radiusKeycap float32 = 10
)

// SurfaceOptions styles one rounded surface. A Fill with alpha 0 skips the
// fill; BorderW 0 skips the outline.
type SurfaceOptions struct {
	Radius  float32
	Fill    color.RGBA
	Border  color.RGBA
	BorderW float32
	Shadow  bool
}

// drawSurface fills and/or outlines a rounded rectangle.
func drawSurface(dst *ebiten.Image, r image.Rectangle, o SurfaceOptions) {
	if o.Shadow {
		drawShadow(dst, r, o.Radius)
	}
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	radius := o.Radius
	if radius == radiusPill {
		radius = float32(r.Dy()) / 2
	}
	path := roundedPath(float32(r.Min.X), float32(r.Min.Y), float32(r.Dx()), float32(r.Dy()), radius)
	if o.Fill.A > 0 {
		var cs ebiten.ColorScale
		cs.ScaleWithColor(o.Fill)
		vector.FillPath(dst, path, &vector.FillOptions{}, &vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
	}
	if o.BorderW > 0 && o.Border.A > 0 {
		var cs ebiten.ColorScale
		cs.ScaleWithColor(o.Border)
		vector.StrokePath(dst, path, &vector.StrokeOptions{Width: o.BorderW, LineJoin: vector.LineJoinRound}, &vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
	}
}

// roundedPath traces a closed rounded rectangle.
func roundedPath(x, y, w, h, radius float32) *vector.Path {
	radius = min(radius, w/2, h/2)
	p := &vector.Path{}
	p.MoveTo(x+radius, y)
	p.LineTo(x+w-radius, y)
	p.ArcTo(x+w, y, x+w, y+radius, radius)
	p.LineTo(x+w, y+h-radius)
	p.ArcTo(x+w, y+h, x+w-radius, y+h, radius)
	p.LineTo(x+radius, y+h)
	p.ArcTo(x, y+h, x, y+h-radius, radius)
	p.LineTo(x, y+radius)
	p.ArcTo(x, y, x+radius, y, radius)
	p.Close()
	return p
}

// drawShadow paints a soft drop shadow under r as three inset fills with
// decreasing reach and increasing opacity. Only surfaces that request it pay
// for it — rows inside panels draw without shadows.
func drawShadow(dst *ebiten.Image, r image.Rectangle, radius float32) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	layer := func(grow, dy, alpha float32) {
		clr := color.RGBA{theme.shadow.R, theme.shadow.G, theme.shadow.B,
			uint8(float32(theme.shadow.A) * alpha)}
		p := roundedPath(float32(r.Min.X)-grow, float32(r.Min.Y)-grow+dy,
			float32(r.Dx())+grow*2, float32(r.Dy())+grow*2, radius+grow)
		var cs ebiten.ColorScale
		cs.ScaleWithColor(clr)
		vector.FillPath(dst, p, &vector.FillOptions{}, &vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
	}
	layer(10, 5, 0.30)
	layer(6, 3, 0.45)
	layer(3, 1, 0.65)
}

// roundedMask caches the white rounded-rect alpha mask used to clip images to
// their card corners (BlendDestinationIn).
var roundedMasks = map[[3]int]*ebiten.Image{}

func roundedMask(w, h int, radius float32) *ebiten.Image {
	key := [3]int{w, h, int(radius * 4)}
	if m, ok := roundedMasks[key]; ok {
		return m
	}
	m := ebiten.NewImage(w, h)
	var cs ebiten.ColorScale
	cs.ScaleWithColor(color.RGBA{255, 255, 255, 255})
	vector.FillPath(m, roundedPath(0, 0, float32(w), float32(h), radius),
		&vector.FillOptions{}, &vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
	roundedMasks[key] = m
	return m
}

// gradientSprite caches a 1px-wide vertical gradient, stretched over the
// target box at draw time.
var gradientSprites = map[[2]uint32]*ebiten.Image{}

func gradientSprite(top, bottom color.RGBA) *ebiten.Image {
	pack := func(c color.RGBA) uint32 {
		return uint32(c.R)<<24 | uint32(c.G)<<16 | uint32(c.B)<<8 | uint32(c.A)
	}
	key := [2]uint32{pack(top), pack(bottom)}
	if g, ok := gradientSprites[key]; ok {
		return g
	}
	img := image.NewNRGBA(image.Rect(0, 0, 1, 256))
	for y := range 256 {
		lerp := func(a, b uint8) uint8 {
			return uint8(int(a) + (int(b)-int(a))*y/255)
		}
		img.SetNRGBA(0, y, color.NRGBA{lerp(top.R, bottom.R), lerp(top.G, bottom.G), lerp(top.B, bottom.B), lerp(top.A, bottom.A)})
	}
	sprite := ebiten.NewImageFromImage(img)
	gradientSprites[key] = sprite
	return sprite
}

// drawImageRounded draws src scaled per fit into r, clipped to a rounded rect.
// Renderings are cached per source+box; drawing runs every frame,
// rasterization once.
type roundedKey struct {
	src    *ebiten.Image
	w, h   int
	radius float32
	fit    imageFit
	filter ebiten.Filter
	scrim  bool
}

var roundedImages = map[roundedKey]*ebiten.Image{}

func drawImageRounded(dst *ebiten.Image, src *ebiten.Image, r image.Rectangle, fit imageFit, filter ebiten.Filter, radius float32, scrim bool) {
	key := roundedKey{src, r.Dx(), r.Dy(), radius, fit, filter, scrim}
	content, ok := roundedImages[key]
	if !ok {
		content = ebiten.NewImage(r.Dx(), r.Dy())
		b := src.Bounds()
		opts := &ebiten.DrawImageOptions{Filter: filter}
		if fit == fitStretch {
			opts.GeoM.Scale(float64(r.Dx())/float64(b.Dx()), float64(r.Dy())/float64(b.Dy()))
		} else {
			scale, dx, dy := fitRect(b.Dx(), b.Dy(), r.Dx(), r.Dy(), fit)
			opts.GeoM.Scale(scale, scale)
			opts.GeoM.Translate(float64(dx), float64(dy))
		}
		content.DrawImage(src, opts)
		if scrim {
			// Fade the lower part of card artwork so logos and titles stay legible.
			sprite := scrimSprite()
			sb := sprite.Bounds()
			opts = &ebiten.DrawImageOptions{}
			opts.GeoM.Scale(float64(r.Dx())/float64(sb.Dx()), float64(r.Dy())/float64(sb.Dy()))
			content.DrawImage(sprite, opts)
		}
		content.DrawImage(roundedMask(r.Dx(), r.Dy(), radius), &ebiten.DrawImageOptions{Blend: ebiten.BlendDestinationIn})
		roundedImages[key] = content
		if len(roundedImages) > 64 {
			clear(roundedImages)
		}
	}
	opts := &ebiten.DrawImageOptions{}
	opts.GeoM.Translate(float64(r.Min.X), float64(r.Min.Y))
	dst.DrawImage(content, opts)
}

// scrimSprite fades the lower part of card artwork enough to keep titles
// readable without dimming the screenshot at the top.
func scrimSprite() *ebiten.Image {
	return gradientSprite(color.RGBA{0, 0, 0, 0}, color.RGBA{0, 0, 0, 232})
}

// pearlSprite is the placeholder-card gradient.
func pearlSprite() *ebiten.Image {
	return gradientSprite(color.RGBA{0xF7, 0xF6, 0xF2, 0xFF}, color.RGBA{0xEA, 0xE7, 0xDD, 0xFF})
}

// --- Icons ---

//go:embed icons
var iconFS embed.FS

// IconName names one vendored Lucide glyph (plus the hand-drawn cartridge
// emblem).
type IconName string

const (
	IconWifi               IconName = "wifi"
	IconWifiOff            IconName = "wifi-off"
	IconBluetooth          IconName = "bluetooth"
	IconBluetoothOff       IconName = "bluetooth-off"
	IconBluetoothConnected IconName = "bluetooth-connected"
	IconBattery            IconName = "battery"
	IconBatteryLow         IconName = "battery-low"
	IconBatteryMedium      IconName = "battery-medium"
	IconBatteryFull        IconName = "battery-full"
	IconBatteryCharging    IconName = "battery-charging"
	IconVolume             IconName = "volume-2"
	IconSun                IconName = "sun-medium"
	IconChevronLeft        IconName = "chevron-left"
	IconChevronRight       IconName = "chevron-right"
	IconChevronDown        IconName = "chevron-down"
	IconBookmark           IconName = "bookmark"
	IconTrophy             IconName = "trophy"
	IconCheck              IconName = "check"
	IconCartridge          IconName = "cartridge"
	IconBackspace          IconName = "delete"
	IconShift              IconName = "arrow-big-up"
	IconArrowDown          IconName = "arrow-big-down"
	IconArrowLeft          IconName = "arrow-big-left"
	IconArrowRight         IconName = "arrow-big-right"
	IconSymbols            IconName = "hash"
	IconLetters            IconName = "case-sensitive"
)

// batteryIcon picks the status-bar battery glyph for a charge level.
func batteryIcon(percent int, charging bool) IconName {
	if charging {
		return IconBatteryCharging
	}
	switch {
	case percent < 15:
		return IconBattery
	case percent < 45:
		return IconBatteryLow
	case percent < 80:
		return IconBatteryMedium
	default:
		return IconBatteryFull
	}
}

// IconOptions styles one drawIcon call; a zero Color falls back to theme.text.
type IconOptions struct {
	Color color.RGBA
}

type iconKey struct {
	name IconName
	size int
}

var iconSprites = map[iconKey]*ebiten.Image{}

// iconSprite rasterizes one Lucide SVG at size×size as white-on-transparent
// glyphs, tinted at draw time so themes never re-rasterize.
func iconSprite(name IconName, size int) *ebiten.Image {
	if img, ok := iconSprites[iconKey{name, size}]; ok {
		return img
	}
	data, err := iconFS.ReadFile("icons/" + string(name) + ".svg")
	if err != nil {
		return nil // unknown glyph: draw nothing
	}
	icon, err := oksvg.ReadReplacingCurrentColor(bytes.NewReader(data), "#FFFFFF")
	if err != nil {
		return nil
	}
	icon.SetTarget(0, 0, float64(size), float64(size))
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	sc := rasterx.NewScannerGV(size, size, img, img.Bounds())
	icon.Draw(rasterx.NewDasher(size, size, sc), 1)
	sprite := ebiten.NewImageFromImage(img)
	iconSprites[iconKey{name, size}] = sprite
	return sprite
}

// drawIcon draws a glyph centered in r.
func drawIcon(dst *ebiten.Image, name IconName, r image.Rectangle, o IconOptions) {
	size := min(r.Dx(), r.Dy())
	if size <= 0 {
		return
	}
	sprite := iconSprite(name, size)
	if sprite == nil {
		return
	}
	clr := o.Color
	if clr == (color.RGBA{}) {
		clr = theme.text
	}
	var opts ebiten.DrawImageOptions
	opts.Filter = ebiten.FilterLinear
	opts.ColorScale.ScaleWithColor(clr)
	opts.GeoM.Translate(float64(r.Min.X+(r.Dx()-size)/2), float64(r.Min.Y+(r.Dy()-size)/2))
	dst.DrawImage(sprite, &opts)
}

// --- Thumbnail (game media card) ---

// imageFit selects how an image fills its box: fitContain letterboxes,
// fitCover crops to fill, fitStretch stretches to fill without preserving aspect.
type imageFit uint8

const (
	fitContain imageFit = iota
	fitCover
	fitStretch
)

// ThumbnailOptions styles one game-media card. It serves the launcher
// carousel, savestate previews, the resume prompt and the version picker
// header: scraped art with scrim/logo/badge, or the pearl placeholder.
type ThumbnailOptions struct {
	Image      *ebiten.Image // nil renders the placeholder
	Emblem     bool          // placeholder shows cartridge emblem + pearl gradient
	Logo       *ebiten.Image // scraped title logo; nil falls back to Title text
	Title      string        // placeholder text / logo-less card title
	WheelTitle bool          // render the title in the randomized wheel style
	StyleSeed  string        // stable per-game seed for the font and color
	Badge      string        // bottom-left scrim pill ("Saved 2h ago · Slot 1")
	Scrim      bool          // bottom gradient fade; gates Logo/Title/Badge overlays
	Focused    bool          // accent focus ring
	Fit        imageFit      // default fitContain
	Filter     ebiten.Filter // default FilterLinear
	Radius     float32       // 0: radiusCard for tall boxes, else radiusThumb
}

// drawThumbnail renders one media card into r.
func drawThumbnail(dst *ebiten.Image, r image.Rectangle, o ThumbnailOptions) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	radius := o.Radius
	if radius == 0 {
		radius = radiusThumb
		if r.Dy() >= 160 {
			radius = radiusCard
		}
	}
	filter := o.Filter
	if filter == 0 {
		filter = ebiten.FilterLinear
	}

	if o.Image == nil {
		switch {
		case o.Logo != nil:
			style := wheelStyle(o.StyleSeed)
			drawSurface(dst, r, SurfaceOptions{Radius: radius, Fill: style.color})
			drawImageRounded(dst,
				gradientSprite(color.RGBA{0, 0, 0, 0}, color.RGBA{0, 0, 0, 72}),
				r, fitStretch, ebiten.FilterLinear, radius, false)
		case o.WheelTitle:
			style := wheelStyle(o.StyleSeed)
			drawSurface(dst, r, SurfaceOptions{Radius: radius, Fill: style.color})
			drawImageRounded(dst,
				gradientSprite(color.RGBA{0, 0, 0, 0}, color.RGBA{0, 0, 0, 72}),
				r, fitStretch, ebiten.FilterLinear, radius, false)
			drawWheelTitle(dst, o.Title, r.Inset(20), style)
		case o.Emblem:
			drawImageRounded(dst, pearlSprite(), r, fitStretch, ebiten.FilterLinear, radius, false)
			center := image.Point{r.Min.X + r.Dx()/2, r.Min.Y + r.Dy()/2}
			emblem := r.Dy() / 5
			drawIcon(dst, IconCartridge,
				image.Rect(center.X-emblem/2, center.Y-emblem/2-emblem/3, center.X+emblem/2, center.Y+emblem/2-emblem/3),
				IconOptions{Color: theme.textMuted})
			if o.Title != "" {
				const titleSize = (textBody + 1) * 2
				maxW := float64(r.Dx() - 32)
				lines := wrapText(o.Title, maxW, func(t string) float64 {
					return textWidth(t, titleSize, weightRegular)
				})
				drawText(dst, strings.Join(lines, "\n"), float64(center.X), float64(center.Y+emblem/3),
					TextOptions{Size: titleSize, Color: theme.text, Align: alignCenter})
			}
		default:
			drawSurface(dst, r, SurfaceOptions{Radius: radius, Fill: theme.surface, Border: theme.border, BorderW: 1})
			if o.Title != "" {
				maxW := float64(r.Dx() - 16)
				lines := wrapText(o.Title, maxW, func(t string) float64 {
					return textWidth(t, textBody, weightRegular)
				})
				totalH := int(float64(len(lines)-1)*textBody*1.25 + textHeight("Ay", textBody, weightRegular))
				y := r.Min.Y + (r.Dy()-totalH)/2
				drawText(dst, strings.Join(lines, "\n"), float64(r.Min.X+r.Dx()/2), float64(y),
					TextOptions{Size: textBody, Color: theme.textMuted, Align: alignCenter})
			}
		}
	} else {
		drawImageRounded(dst, o.Image, r, o.Fit, filter, radius, o.Scrim)
	}

	// Overlaid logo / title / badge sit on the scrim for contrast.
	if o.Scrim && (o.Image != nil || o.Logo != nil) {
		switch {
		case o.Logo != nil:
			box := r.Inset(16)
			if o.Image != nil {
				box.Min.Y = r.Min.Y + r.Dy()*55/100
				box.Max.Y = r.Max.Y - 16
			}
			b := o.Logo.Bounds()
			scale, ox, oy := fitRect(b.Dx(), b.Dy(), box.Dx(), box.Dy(), fitContain)
			// A short black offset copy under the logo gives pale and dark
			// wheel art alike a readable edge over a busy screenshot.
			shadow := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
			shadow.GeoM.Scale(scale, scale)
			shadow.GeoM.Translate(float64(box.Min.X+ox)+2, float64(box.Min.Y+oy)+3)
			shadow.ColorScale.Scale(0, 0, 0, 1)
			dst.DrawImage(o.Logo, shadow)

			opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
			opts.GeoM.Scale(scale, scale)
			opts.GeoM.Translate(float64(box.Min.X+ox), float64(box.Min.Y+oy))
			dst.DrawImage(o.Logo, opts)
		case o.WheelTitle:
			box := image.Rect(r.Min.X+20, r.Min.Y+r.Dy()*42/100, r.Max.X-20, r.Max.Y-18)
			drawWheelTitle(dst, o.Title, box, wheelStyle(o.StyleSeed))
		case o.Title != "":
			drawText(dst, o.Title, float64(r.Min.X+r.Dx()/2), float64(r.Max.Y-textTitle-22),
				TextOptions{Size: textTitle, Weight: weightBold, Color: theme.onAccent, Align: alignCenter})
		}
		if o.Badge != "" {
			drawScrimBadge(dst, r, o.Badge)
		}
	}

	if o.Focused {
		var cs ebiten.ColorScale
		cs.ScaleWithColor(theme.accent)
		path := roundedPath(float32(r.Min.X)+1.5, float32(r.Min.Y)+1.5, float32(r.Dx())-3, float32(r.Dy())-3, radius-1.5)
		vector.StrokePath(dst, path, &vector.StrokeOptions{Width: 3, LineJoin: vector.LineJoinRound},
			&vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
	}
}

func drawWheelTitle(dst *ebiten.Image, title string, box image.Rectangle, style wheelTitleStyle) {
	if title == "" || box.Dx() <= 0 || box.Dy() <= 0 {
		return
	}
	lines, size, face := fitWheelTitle(title, box, style)
	if len(lines) == 0 {
		return
	}
	_, lineHeight := textv2.Measure("Ay", face, 0)
	totalHeight := float64(len(lines)-1)*size*1.18 + lineHeight
	opts := &textv2.DrawOptions{}
	opts.GeoM.Translate(float64(box.Min.X+box.Dx()/2), float64(box.Min.Y)+(float64(box.Dy())-totalHeight)/2)
	opts.PrimaryAlign = textv2.AlignCenter
	opts.LineSpacing = size * 1.18
	opts.ColorScale.ScaleWithColor(color.RGBA{0xF8, 0xF6, 0xEF, 0xFF})
	textv2.Draw(dst, strings.Join(lines, "\n"), face, opts)
}

func fitWheelTitle(title string, box image.Rectangle, style wheelTitleStyle) ([]string, float64, *textv2.GoTextFace) {
	if title == "" || box.Dx() <= 0 || box.Dy() <= 0 {
		return nil, 0, nil
	}
	maxWidth := float64(box.Dx())
	maxSize := min(56.0, float64(box.Dy())*0.48)
	for size := maxSize; size >= 10; size-- {
		face := wheelTextFace(style.font, size)
		lines := wrapText(title, maxWidth, func(s string) float64 {
			width, _ := textv2.Measure(s, face, 0)
			return width
		})
		_, lineHeight := textv2.Measure("Ay", face, 0)
		totalHeight := float64(len(lines)-1)*size*1.18 + lineHeight
		if totalHeight <= float64(box.Dy()) {
			return lines, size, face
		}
	}
	return nil, 0, nil
}

// drawScrimBadge paints the bottom-left pill used on savestate previews
// ("Saved 2h ago · Slot 1").
func drawScrimBadge(dst *ebiten.Image, r image.Rectangle, s string) {
	const badgeH = 24
	w := int(textWidth(s, textSmall, weightRegular)) + 20
	x := r.Min.X + 12
	y := r.Max.Y - badgeH - 12
	drawSurface(dst, image.Rect(x, y, x+w, y+badgeH), SurfaceOptions{Radius: radiusPill, Fill: color.RGBA{20, 18, 16, 0xAA}})
	drawText(dst, s, float64(x+10), float64(vcenterY(y, badgeH, textSmall, weightRegular)),
		TextOptions{Size: textSmall, Color: theme.onAccent})
}

// --- Menu rows ---

// RowOptions styles one menu/list row. The same element renders plain menu
// rows (mockup 02), pearl list rows (mockup 05) and the large centered action
// buttons of prompts and dialogs (mockups 04/06).
type RowOptions struct {
	Label       string
	Icon        IconName // leading glyph before the label
	Value       string   // right-aligned secondary text
	Stepper     bool     // ‹ value › around Value
	Chevron     bool     // value ›
	Checked     *bool    // radio state drawn before the label
	Selected    bool     // accent pill fill with onAccent text
	Destructive bool     // accent label (Quit Game)
	Filled      bool     // muted pill fill when not selected
	Centered    bool     // label centered: action button
	Large       bool     // larger, semibold label
	OnScrim     bool     // row sits on the full-screen menu backdrop
}

func drawRow(dst *ebiten.Image, r image.Rectangle, o RowOptions) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	const padX = 16
	h := r.Dy()
	size, weight := textBody, float64(weightRegular)
	if o.Large {
		size, weight = textBody+2, weightSemiBold
	}

	var fill color.RGBA
	switch {
	case o.Selected:
		fill = theme.accent
	case o.Filled:
		fill = theme.surfaceMuted
	}
	drawSurface(dst, r, SurfaceOptions{Radius: radiusPill, Fill: fill})

	labelColor, valueColor := theme.text, theme.textMuted
	if o.OnScrim {
		labelColor, valueColor = theme.menuText, theme.menuTextMuted
	}
	if o.Destructive {
		labelColor = theme.accent
	}
	if o.Selected {
		labelColor, valueColor = theme.onAccent, theme.onAccent
	}

	rc := r.Min.Y + h/2
	x := r.Min.X + padX
	if o.Checked != nil {
		drawRadio(dst, x, rc, *o.Checked, o.Selected)
		x += 26
	}
	if o.Icon != "" {
		drawIcon(dst, o.Icon, image.Rect(x, rc-9, x+18, rc+9), IconOptions{Color: labelColor})
		x += 26
	}
	if o.Centered {
		drawText(dst, o.Label, float64((r.Min.X+r.Max.X)/2), float64(vcenterY(r.Min.Y, h, size, weight)),
			TextOptions{Size: size, Weight: weight, Color: labelColor, Align: alignCenter})
		return
	}
	drawText(dst, o.Label, float64(x), float64(vcenterY(r.Min.Y, h, size, weight)),
		TextOptions{Size: size, Weight: weight, Color: labelColor})

	if o.Value != "" {
		vx := r.Max.X - padX
		if o.Stepper || o.Chevron {
			drawIcon(dst, IconChevronRight, image.Rect(vx-12, rc-6, vx, rc+6), IconOptions{Color: valueColor})
			vx -= 16
		}
		vw := int(textWidth(o.Value, textSmall, weightRegular))
		drawText(dst, o.Value, float64(vx), float64(vcenterY(r.Min.Y, h, textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: valueColor, Align: alignRight})
		if o.Stepper {
			drawIcon(dst, IconChevronLeft, image.Rect(vx-vw-6-12, rc-6, vx-vw-6, rc+6), IconOptions{Color: valueColor})
		}
	}
}

// drawRadio paints a small radio indicator centered at (x, y).
func drawRadio(dst *ebiten.Image, x, y int, on, selected bool) {
	cx, cy := float32(x+8), float32(y)
	if on {
		fill := theme.accent
		check := theme.onAccent
		if selected {
			fill, check = theme.onAccent, theme.accent
		}
		vector.FillCircle(dst, cx, cy, 8, fill, true)
		drawIcon(dst, IconCheck, image.Rect(x, y-6, x+16, y+6), IconOptions{Color: check})
		return
	}
	outline := theme.border
	if selected {
		outline = theme.onAccent
	}
	vector.StrokeCircle(dst, cx, cy, 7, 2, outline, true)
}

// --- OSD notices ---

// osdVisibleFor is how long a notice stays up without an explicit duration.
const osdVisibleFor = 1500 * time.Millisecond

// noticePlacement anchors a notice pill to a screen edge.
type noticePlacement uint8

const (
	noticeTopCenter noticePlacement = iota
	noticeTopLeft
	noticeTopRight
	noticeBottomLeft
	noticeBottomCenter
	noticeBottomRight
)

// noticeTint picks the icon badge color of a toast.
type noticeTint uint8

const (
	noticeAccent  noticeTint = iota // DMG pink badge (State Saved)
	noticeNeutral                   // charcoal badge (Achievement, Bluetooth)
)

// NoticeOptions describes one transient pill: a hardware progress pill
// (Max > 0) or an icon toast with title and subtitle.
type NoticeOptions struct {
	Icon      IconName
	Tint      noticeTint
	Title     string
	Subtitle  string
	Value     int
	Max       int
	Placement noticePlacement
	Duration  time.Duration // 0: osdVisibleFor
}

// osd is the transient on-screen notice widget; the zero value renders
// nothing.
type osd struct {
	opts  NoticeOptions
	until time.Time
	now   func() time.Time // nil: time.Now
}

// show (re)displays a notice.
func (o *osd) show(opts NoticeOptions) {
	o.opts = opts
	d := opts.Duration
	if d == 0 {
		d = osdVisibleFor
	}
	o.until = o.currentTime().Add(d)
}

func (o *osd) currentTime() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// visible reports whether the notice should currently be on screen.
func (o *osd) visible() bool {
	return o.currentTime().Before(o.until)
}

// draw renders the notice while visible; call it last so it overlays
// whatever screen is up.
func (o *osd) draw(screen *ebiten.Image) {
	if !o.visible() {
		return
	}
	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	if o.opts.Max > 0 {
		drawProgressNotice(screen, w, h, o.opts)
		return
	}
	drawToastNotice(screen, w, h, o.opts)
}

// noticeOrigin anchors a pw×ph pill per its placement.
func noticeOrigin(w, h, pw, ph int, p noticePlacement) (int, int) {
	const margin = 20
	var x int
	switch p {
	case noticeTopLeft, noticeBottomLeft:
		x = margin
	case noticeTopCenter, noticeBottomCenter:
		x = (w - pw) / 2
	default:
		x = w - pw - margin
	}
	if p >= noticeBottomLeft {
		return x, h - ph - margin
	}
	return x, margin
}

// drawProgressNotice renders the volume/brightness pill: icon, accent bar,
// percentage readout (mockup 04).
func drawProgressNotice(screen *ebiten.Image, w, h int, o NoticeOptions) {
	const (
		iconSize = 20
		barW     = 96
		barH     = 8
		pillH    = 40
	)
	frac := 0.0
	if o.Max > 0 {
		frac = float64(o.Value) / float64(o.Max)
	}
	frac = max(0, min(1, frac))
	pct := fmt.Sprintf("%d%%", int(frac*100))
	pillW := 14 + iconSize + 10 + barW + 12 + int(textWidth(pct, textSmall, weightRegular)) + 16
	x, y := noticeOrigin(w, h, pillW, pillH, o.Placement)

	drawSurface(screen, image.Rect(x, y, x+pillW, y+pillH), SurfaceOptions{Radius: radiusPill, Fill: theme.surface})
	drawIcon(screen, o.Icon, image.Rect(x+14, y+10, x+14+iconSize, y+30), IconOptions{})
	bar := image.Rect(x+14+iconSize+10, y+pillH/2-barH/2, x+14+iconSize+10+barW, y+pillH/2+barH/2)
	drawProgressBar(screen, bar, frac)
	drawText(screen, pct, float64(bar.Max.X+12), float64(vcenterY(y, pillH, textSmall, weightRegular)),
		TextOptions{Size: textSmall, Color: theme.text})
}

// drawToastNotice renders the bottom-corner toast: tinted icon badge, title,
// subtitle (mockup 04).
func drawToastNotice(screen *ebiten.Image, w, h int, o NoticeOptions) {
	const (
		badgeSize = 32
		margin    = 14
	)
	pillH := 40
	if o.Subtitle != "" {
		pillH = 52
	}
	textW := max(int(textWidth(o.Title, textSmall, weightSemiBold)), int(textWidth(o.Subtitle, textTiny, weightRegular)))
	leading := 0
	if o.Icon != "" {
		leading = badgeSize + 12
	}
	pillW := margin + leading + textW + 18
	x, y := noticeOrigin(w, h, pillW, pillH, o.Placement)

	drawSurface(screen, image.Rect(x, y, x+pillW, y+pillH), SurfaceOptions{Radius: radiusPill, Fill: theme.surface})

	// An empty Icon renders a text-only pill.
	tx := x + margin
	if o.Icon != "" {
		badgeColor := theme.accent
		if o.Tint == noticeNeutral {
			badgeColor = theme.text
		}
		badge := image.Rect(x+margin, y+pillH/2-badgeSize/2, x+margin+badgeSize, y+pillH/2+badgeSize/2)
		drawSurface(screen, badge, SurfaceOptions{Radius: 10, Fill: badgeColor})
		drawIcon(screen, o.Icon, image.Rect(badge.Min.X+6, badge.Min.Y+6, badge.Max.X-6, badge.Max.Y-6), IconOptions{Color: theme.onAccent})
		tx += badgeSize + 12
	}
	if o.Subtitle != "" {
		drawText(screen, o.Title, float64(tx), float64(y+9), TextOptions{Size: textSmall, Weight: weightSemiBold, Color: theme.text})
		drawText(screen, o.Subtitle, float64(tx), float64(y+28), TextOptions{Size: textTiny, Color: theme.textMuted})
	} else {
		drawText(screen, o.Title, float64(tx), float64(vcenterY(y, pillH, textSmall, weightSemiBold)),
			TextOptions{Size: textSmall, Weight: weightSemiBold, Color: theme.text})
	}
}

// drawProgressBar paints a progress track with an accent fill fraction.
func drawProgressBar(dst *ebiten.Image, r image.Rectangle, frac float64) {
	frac = max(0, min(1, frac))
	drawSurface(dst, r, SurfaceOptions{Radius: radiusPill, Fill: theme.surfaceMuted})
	if frac <= 0 {
		return
	}
	fw := max(r.Dy(), int(float64(r.Dx())*frac))
	drawSurface(dst, image.Rect(r.Min.X, r.Min.Y, r.Min.X+fw, r.Max.Y), SurfaceOptions{Radius: radiusPill, Fill: theme.accent})
}

// indeterminateBarFrac returns a smoothly oscillating fill fraction for
// progress bars without a known completion (extraction, syncing).
func indeterminateBarFrac(now time.Time) float64 {
	const period = 1600 * time.Millisecond
	t := float64(now.UnixMilli()%int64(period)) / float64(period)
	return 0.30 + 0.15*math.Sin(t*2*math.Pi)
}

// --- Dialogs ---

// drawModal dims the screen and floats a near-white panel — the shared shell
// of the menus, dialogs, OSK and pickers.
func drawModal(dst *ebiten.Image, r image.Rectangle) {
	dst.Fill(theme.scrim)
	drawSurface(dst, r, SurfaceOptions{Radius: radiusPanel, Fill: theme.surface, Shadow: true})
}

// dialogEvent reports what one input poll did to an open dialog.
type dialogEvent uint8

const (
	dialogNone      dialogEvent = iota // no answer yet
	dialogMoved                        // the cursor moved between actions
	dialogConfirmed                    // the selected action was chosen
	dialogCancelled                    // B: the last action was chosen
)

// dialog is the shared blocking modal (mockup 04, system): a title, a body and
// stacked actions. It serves both live prompts — update routes input into it and
// onAnswer runs when it closes — and static confirmations, which set the fields
// and only draw.
type dialog struct {
	Title    string
	Body     string
	Actions  []string
	Selected int
	onAnswer func(choice int)
}

// update edge-detects navigation through the actions. A pulls the trigger,
// Start confirms the selection and B cancels, answering with the last action.
func (d *dialog) update(pressed uint32) dialogEvent {
	if len(d.Actions) > 1 && pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
		d.Selected = 1 - d.Selected
		return dialogMoved
	}
	switch {
	case pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0:
		return dialogConfirmed
	case pressed&(1<<DeviceIDJoypadB) != 0:
		d.Selected = max(0, len(d.Actions)-1)
		return dialogCancelled
	}
	return dialogNone
}

// draw renders the centered modal with stacked action buttons; the selected
// action is the accent pill, the others the muted pearl.
func (d *dialog) draw(dst *ebiten.Image) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	const (
		dialogW = 300
		rowH    = 40
		rowGap  = 8
	)
	titleH := int(textHeight("Ay", textTitle, weightSemiBold))
	subLineH := int(textHeight("Ay", textSmall, weightRegular)) + 4
	var subLines []string
	for line := range strings.SplitSeq(strings.TrimRight(d.Body, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			subLines = append(subLines, line)
		}
	}
	subH := len(subLines) * subLineH
	boxH := 24 + titleH + 4 + subH + 14 + len(d.Actions)*rowH + (len(d.Actions)-1)*rowGap + 24
	x, y := (w-dialogW)/2, (h-boxH)/2
	drawModal(dst, image.Rect(x, y, x+dialogW, y+boxH))

	cx := x + dialogW/2
	cy := y + 24
	drawText(dst, d.Title, float64(cx), float64(cy), TextOptions{Size: textTitle, Weight: weightSemiBold, Align: alignCenter})
	cy += titleH + 4
	for _, line := range subLines {
		drawText(dst, line, float64(cx), float64(cy), TextOptions{Size: textSmall, Color: theme.textMuted, Align: alignCenter})
		cy += subLineH
	}
	cy += 14
	ax := x + 24
	aw := dialogW - 48
	for i, a := range d.Actions {
		drawRow(dst, image.Rect(ax, cy, ax+aw, cy+rowH), RowOptions{
			Label:    a,
			Centered: true,
			Large:    true,
			Filled:   true,
			Selected: i == d.Selected,
		})
		cy += rowH + rowGap
	}
}

// --- Chrome ---

// StatusBar is the top-right system indicator row of the launcher (mockup 01).
type StatusBar struct {
	WiFi      bool
	Bluetooth bool
	Battery   int // percent; negative hides
	Charging  bool
	Time      string
	OnScrim   bool // drawn over the menu backdrop: use its foreground colors
}

// drawStatusBar draws the indicators right-aligned along the top edge,
// time rightmost.
func drawStatusBar(dst *ebiten.Image, w int, s StatusBar) {
	const (
		iconSize = 18
		margin   = 16
		gap      = 10
		// Tray icons hang lower so their centers line up with the menu title;
		// keeping the offset global stops them jumping between views.
		trayY = 22
	)
	right := w - margin
	band := iconSize + 8

	// The menu backdrop follows the palette, so the tray uses the menu's
	// foreground colors: dark indicators on the off-white Light backdrop and
	// light ones on the near-black Dark backdrop.
	fg, pctColor := theme.text, theme.textMuted
	if s.OnScrim {
		fg, pctColor = theme.menuText, theme.menuTextMuted
	}

	if s.Time != "" {
		tw := int(textWidth(s.Time, textSmall, weightRegular))
		drawText(dst, s.Time, float64(right-tw), float64(vcenterY(trayY, band, textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: fg})
		right -= tw + gap
	}
	if s.Battery >= 0 {
		pct := fmt.Sprintf("%d%%", s.Battery)
		pw := int(textWidth(pct, textSmall, weightRegular))
		drawText(dst, pct, float64(right-pw), float64(vcenterY(trayY, band, textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: pctColor})
		right -= pw + gap
		drawIcon(dst, batteryIcon(s.Battery, s.Charging),
			image.Rect(right-22, trayY, right, trayY+band), IconOptions{Color: fg})
		right -= 22 + gap
	}
	if s.Bluetooth {
		drawIcon(dst, IconBluetooth, image.Rect(right-iconSize, trayY, right, trayY+band), IconOptions{Color: fg})
		right -= iconSize + gap
	}
	if s.WiFi {
		drawIcon(dst, IconWifi, image.Rect(right-iconSize, trayY, right, trayY+band), IconOptions{Color: fg})
	}
}

// KeyHint pairs a button badge with its action label (mockup 01 bottom-left).
type KeyHint struct {
	Badge string // "A", "B", "MENU", "◀▶", ...
	Text  string
}

// drawKeyHints draws the hint row starting at (x, y). onScrim switches both
// labels and badges to the full-screen menu's palette foreground.
func drawKeyHints(dst *ebiten.Image, x, y int, hints []KeyHint, onScrim bool) {
	const badgeH = 24
	textColor := theme.textMuted
	if onScrim {
		textColor = theme.menuTextMuted
	}
	for _, hint := range hints {
		bw := drawKeyBadge(dst, x, y, hint.Badge, onScrim)
		drawText(dst, hint.Text, float64(x+bw+8), float64(vcenterY(y, badgeH, textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: textColor})
		x += bw + 8 + int(textWidth(hint.Text, textSmall, weightRegular)) + 18
	}
}

// drawKeyBadge draws one button badge — circle for single letters, pill for
// words, chevron pair for "◀▶" — returning its width.
func drawKeyBadge(dst *ebiten.Image, x, y int, badge string, onScrim bool) int {
	const badgeH = 24
	w := badgeH
	if badge == "◀▶" {
		w = 36
	} else if len(badge) > 1 {
		w = int(textWidth(badge, textTiny, weightSemiBold)) + 16
	}
	fill, glyph := theme.text, theme.onAccent
	if onScrim {
		// Badge in the menu foreground, glyph in the backdrop: the reference
		// menus' button chips, inverted automatically by the palette.
		fill, glyph = theme.menuText, theme.bg
	}
	drawSurface(dst, image.Rect(x, y, x+w, y+badgeH), SurfaceOptions{Radius: radiusPill, Fill: fill})
	switch badge {
	case "◀▶":
		drawIcon(dst, IconChevronLeft, image.Rect(x+6, y+7, x+16, y+17), IconOptions{Color: glyph})
		drawIcon(dst, IconChevronRight, image.Rect(x+20, y+7, x+30, y+17), IconOptions{Color: glyph})
	default:
		drawText(dst, badge, float64(x+w/2), float64(vcenterY(y, badgeH, textTiny, weightSemiBold)),
			TextOptions{Size: textTiny, Weight: weightSemiBold, Color: glyph, Align: alignCenter})
	}
	return w
}

// keyCapArrows maps the d-pad labels to icons. The bundled font has no arrow
// glyphs, so the tester draws these instead of text.
var keyCapArrows = map[string]IconName{
	"▲": IconShift,
	"▼": IconArrowDown,
	"◀": IconArrowLeft,
	"▶": IconArrowRight,
}

// keyCapWidth returns the keycap width needed for a label, using a fixed slot
// for the icon-only d-pad caps.
func keyCapWidth(label string) int {
	if _, ok := keyCapArrows[label]; ok {
		return 38
	}
	return max(38, int(textWidth(label, textTiny, weightSemiBold))+18)
}

// drawKeyCap draws one Key Tester keycap, filled in accent while pressed.
func drawKeyCap(dst *ebiten.Image, r image.Rectangle, label string, pressed bool) {
	fill, fg := theme.surfaceMuted, theme.text
	if pressed {
		fill, fg = theme.accent, theme.onAccent
	}
	drawSurface(dst, r, SurfaceOptions{Radius: radiusThumb, Fill: fill})
	if icon, ok := keyCapArrows[label]; ok {
		const size = 16
		cx, cy := (r.Min.X+r.Max.X)/2, (r.Min.Y+r.Max.Y)/2
		drawIcon(dst, icon, image.Rect(cx-size/2, cy-size/2, cx+size/2, cy+size/2), IconOptions{Color: fg})
		return
	}
	drawText(dst, label, float64((r.Min.X+r.Max.X)/2), float64(vcenterY(r.Min.Y, r.Dy(), textTiny, weightSemiBold)),
		TextOptions{Size: textTiny, Weight: weightSemiBold, Color: fg, Align: alignCenter})
}

// drawPageDots draws count round dots centered on centerX with the active one
// in accent. onScrim switches the idle dots to the menu's light foreground.
func drawPageDots(dst *ebiten.Image, centerX, y, count, active int, onScrim bool) {
	const dot = 5
	gap := 15
	if count > 16 {
		gap = 11
	}
	idle := theme.border
	if onScrim {
		idle = theme.menuTextMuted
	}
	startX := centerX - count*gap/2 + dot/2
	cy := float32(y + dot/2)
	for i := range count {
		c := idle
		if i == active {
			c = theme.accent
		}
		vector.FillCircle(dst, float32(startX+i*gap), cy, float32(dot)/2, c, true)
	}
}

// drawFPSOverlay renders the debug FPS counter using the OSD notice primitive.
func drawFPSOverlay(screen *ebiten.Image) {
	drawToastNotice(screen, screen.Bounds().Dx(), screen.Bounds().Dy(), NoticeOptions{
		Title:     fmt.Sprintf("FPS: %.1f", ebiten.ActualFPS()),
		Placement: noticeTopLeft,
	})
}

// --- Image utilities ---

// fitRect returns the uniform scale and centered top-left offset that place a
// srcW×srcH image in an availW×availH box: fitContain letterboxes, fitCover
// crops the overflow.
func fitRect(srcW, srcH, availW, availH int, fit imageFit) (scale float64, x, y int) {
	w, h := float64(availW)/float64(srcW), float64(availH)/float64(srcH)
	scale = min(w, h)
	if fit == fitCover {
		scale = max(w, h)
	}
	return scale, (availW - int(float64(srcW)*scale)) / 2, (availH - int(float64(srcH)*scale)) / 2
}

// decodeImageFile reads and decodes the image at path.
func decodeImageFile(path string) (image.Image, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return img, nil
}

// decodeFirstImage returns the first candidate path that reads and decodes,
// nil when none does.
func decodeFirstImage(paths []string) image.Image {
	for _, p := range paths {
		if img, err := decodeImageFile(p); err == nil {
			return img
		}
	}
	return nil
}

func decodeFirstNonBlackImage(paths []string) image.Image {
	for _, path := range paths {
		img, err := decodeImageFile(path)
		if err == nil && !isBlackImage(img) {
			return img
		}
	}
	return nil
}

func isBlackImage(img image.Image) bool {
	for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
		for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			if r != 0 || g != 0 || b != 0 {
				return false
			}
		}
	}
	return true
}

// --- Input helpers ---

// buttonRepeater edge-detects button presses and auto-repeats a held
// direction after 250ms, then every 60ms — the standard list-scroll feel.
type buttonRepeater struct {
	prevMask    uint32
	repeatDir   uint32
	repeatStart time.Time
	repeatLast  time.Time
	now         func() time.Time // nil: time.Now
}

// reset clears repeat state and seeds the mask so buttons already held don't
// register as newly pressed on the next poll.
func (r *buttonRepeater) reset(mask uint32) {
	r.prevMask = mask
	r.repeatDir = 0
}

// poll returns the pressed mask (edge-detected against the previous poll)
// with auto-repeat presses injected for the first held direction in dirs.
func (r *buttonRepeater) poll(mask uint32, dirs ...uint32) (pressed uint32) {
	pressed = mask & ^r.prevMask
	r.prevMask = mask

	nowFn := r.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	var dir uint32
	for _, b := range dirs {
		if mask&(1<<b) != 0 {
			dir = 1 << b
			break
		}
	}
	if dir == 0 {
		r.repeatDir = 0
		return pressed
	}
	if dir != r.repeatDir {
		r.repeatDir = dir
		r.repeatStart = now
		r.repeatLast = now
		return pressed
	}
	if now.Sub(r.repeatStart) >= 250*time.Millisecond && now.Sub(r.repeatLast) >= 60*time.Millisecond {
		r.repeatLast = now
		pressed |= dir
	}
	return pressed
}

// moveCursor advances cursor by the pressed prev/next buttons, rolling over at
// either end of count entries. prev and next are DeviceIDJoypad* indices: lists
// pass Up/Down, the OSK's columns pass Left/Right.
func moveCursor(cursor int, pressed uint32, count int, prev, next uint32) int {
	if count <= 0 {
		return cursor
	}
	if pressed&(1<<prev) != 0 {
		cursor = (cursor - 1 + count) % count
	}
	if pressed&(1<<next) != 0 {
		cursor = (cursor + 1) % count
	}
	return cursor
}

// scrollWindow returns the row window [start, start+maxRows) of a list viewH
// tall with rowH rows, keeping cursor visible.
func scrollWindow(cursor, viewH, rowH int) (start, maxRows int) {
	maxRows = max(1, viewH/rowH)
	start = max(0, cursor-maxRows+1)
	return start, maxRows
}

// --- On-screen keyboard ---

// oskEvent tells the host what the keyboard did this poll.
type oskEvent uint8

const (
	oskNone   oskEvent = iota // typing happened; keep the prompt open
	oskSubmit                 // OK or Start: the host takes the text
	oskCancel                 // B: close the prompt
)

// oskLayers covers all 95 printable ASCII chars (0x20..0x7E) in three layers.
var oskLayers = [3][][]string{
	// Layer 0: lowercase QWERTY
	{
		{"1", "2", "3", "4", "5", "6", "7", "8", "9", "0"},
		{"q", "w", "e", "r", "t", "y", "u", "i", "o", "p"},
		{"a", "s", "d", "f", "g", "h", "j", "k", "l", "BS"},
		{"SHF", "z", "x", "c", "v", "b", "n", "m", "123", "SPC", "OK"},
	},
	// Layer 1: uppercase QWERTY
	{
		{"1", "2", "3", "4", "5", "6", "7", "8", "9", "0"},
		{"Q", "W", "E", "R", "T", "Y", "U", "I", "O", "P"},
		{"A", "S", "D", "F", "G", "H", "J", "K", "L", "BS"},
		{"shf", "Z", "X", "C", "V", "B", "N", "M", "123", "SPC", "OK"},
	},
	// Layer 2: symbols (covers all remaining printable ASCII symbols)
	{
		{"!", "@", "#", "$", "%", "^", "&", "*", "(", ")"},
		{"-", "_", "=", "+", "[", "]", "{", "}", "\\", "|"},
		{";", ":", "'", "\"", ",", ".", "<", ">", "/", "?"},
		{"`", "~", "abc", "SPC", "BS", "OK"},
	},
}

// oskKeyBadges maps special keycap labels to their physical-button hints.
var oskKeyBadges = map[string]string{
	"SHF": "R2", "shf": "R2",
	"123": "L2", "abc": "L2",
	"SPC": "Y", "BS": "X", "OK": "START",
}

// oskKeyGlyphs maps modifier and action keycaps to the Lucide glyph drawn on
// them in place of their internal label.
var oskKeyGlyphs = map[string]IconName{
	"SHF": IconShift, "shf": IconShift,
	"123": IconSymbols, "abc": IconLetters,
	"BS": IconBackspace, "OK": IconCheck,
}

// osk is the on-screen keyboard widget: a 3-layer QWERTY with a 2D cursor
// and a text buffer. The host owns what happens to submitted text.
type osk struct {
	buf    []rune
	layer  int // 0=lower, 1=upper, 2=symbols
	row    int
	col    int
	reveal bool      // password shown in plain text (SELECT toggle)
	lastAt time.Time // last typed rune, drives the masked reveal
}

// open starts a fresh entry prefilled with initial.
func (k *osk) open(initial string) {
	k.buf = []rune(initial)
	k.layer = 0
	k.row = 1
	k.col = 0
	k.reveal = false
}

// text returns the current buffer.
func (k *osk) text() string { return string(k.buf) }

// clamp keeps the row/col within the bounds of the current keyboard layer.
func (k *osk) clamp() {
	rows := oskLayers[k.layer]
	k.row = min(k.row, len(rows)-1)
	k.col = min(k.col, len(rows[k.row])-1)
}

// update processes one input poll, including desktop physical-keyboard input.
func (k *osk) update(pressed uint32) oskEvent {
	for _, r := range ebiten.AppendInputChars(nil) {
		if r >= 0x20 && r <= 0x7E {
			k.buf = append(k.buf, r)
			k.lastAt = time.Now()
		}
	}
	if inpututil.IsKeyJustPressed(ebiten.KeyBackspace) && len(k.buf) > 0 {
		k.buf = k.buf[:len(k.buf)-1]
	}

	// D-pad rolls over within the row and between rows.
	rows := oskLayers[k.layer]
	k.row = moveCursor(k.row, pressed, len(rows), DeviceIDJoypadUp, DeviceIDJoypadDown)
	k.col = moveCursor(k.col, pressed, len(rows[k.row]), DeviceIDJoypadLeft, DeviceIDJoypadRight)

	// Physical shortcuts advertised on the modifier/action keycaps.
	if pressed&(1<<DeviceIDJoypadR2) != 0 {
		switch k.layer {
		case 0:
			k.layer = 1
		case 1:
			k.layer = 0
		}
	}
	if pressed&(1<<DeviceIDJoypadL2) != 0 {
		if k.layer == 2 {
			k.layer = 0
		} else {
			k.layer = 2
		}
	}
	if pressed&(1<<DeviceIDJoypadSelect) != 0 {
		k.reveal = !k.reveal
	}
	if pressed&(1<<DeviceIDJoypadY) != 0 {
		k.buf = append(k.buf, ' ')
		k.lastAt = time.Now()
	}
	if pressed&(1<<DeviceIDJoypadX) != 0 && len(k.buf) > 0 {
		k.buf = k.buf[:len(k.buf)-1]
	}
	k.clamp()

	if pressed&(1<<DeviceIDJoypadB) != 0 {
		return oskCancel
	}
	if pressed&(1<<DeviceIDJoypadStart) != 0 {
		return oskSubmit
	}

	if pressed&(1<<DeviceIDJoypadA) != 0 {
		key := oskLayers[k.layer][k.row][k.col]
		switch key {
		case "BS":
			if len(k.buf) > 0 {
				k.buf = k.buf[:len(k.buf)-1]
			}
		case "SPC":
			k.buf = append(k.buf, ' ')
			k.lastAt = time.Now()
		case "SHF":
			k.layer = 1
		case "shf", "abc":
			k.layer = 0
		case "123":
			k.layer = 2
		case "OK":
			return oskSubmit
		default:
			for _, r := range key {
				k.buf = append(k.buf, r)
				k.lastAt = time.Now()
			}
		}
		k.clamp()
	}
	return oskNone
}

// draw renders the input field and keycap grid inside r — the content rect of
// the keyboard's modal card. masked prompts hide characters, revealing only
// the last typed one for 700ms.
func (k *osk) draw(screen *ebiten.Image, r image.Rectangle, masked bool) {
	const (
		fieldH = 40
		keyH   = 42
		keyGap = 8
	)

	// Focused text field with accent border and blinking cursor.
	field := image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+fieldH)
	drawSurface(screen, field, SurfaceOptions{Radius: radiusKeycap, Fill: theme.surface, Border: theme.accent, BorderW: 2})

	var input strings.Builder
	hidden := masked && !k.reveal
	showLast := time.Since(k.lastAt) < 700*time.Millisecond
	for i, ch := range k.buf {
		if !hidden || (showLast && i == len(k.buf)-1) {
			input.WriteRune(ch)
		} else {
			input.WriteByte('*')
		}
	}
	drawText(screen, input.String(), float64(r.Min.X+14), float64(vcenterY(r.Min.Y, fieldH, textBody, weightRegular)),
		TextOptions{Size: textBody, Color: theme.text})

	if time.Now().UnixMilli()%800 < 400 {
		cx := r.Min.X + 14 + int(textWidth(input.String(), textBody, weightRegular)) + 2
		drawSurface(screen, image.Rect(cx, r.Min.Y+11, cx+2, r.Min.Y+fieldH-11),
			SurfaceOptions{Radius: radiusPill, Fill: theme.accent})
	}

	// Masked prompts advertise SELECT as a show/hide toggle on the field.
	if masked {
		label := "Show"
		if k.reveal {
			label = "Hide"
		}
		badgeW := int(textWidth("SELECT", textTiny, weightSemiBold)) + 16
		labelW := int(textWidth(label, textSmall, weightRegular))
		bx := field.Max.X - 12 - labelW - 8 - badgeW
		drawKeyBadge(screen, bx, field.Min.Y+(fieldH-24)/2, "SELECT", false)
		drawText(screen, label, float64(bx+badgeW+8), float64(vcenterY(field.Min.Y, fieldH, textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: theme.textMuted})
	}

	// Keycap grid.
	rows := oskLayers[k.layer]
	startY := r.Min.Y + fieldH + 14
	for rIdx, row := range rows {
		cols := len(row)
		keyW := (r.Dx() - (cols-1)*keyGap) / cols
		for cIdx, label := range row {
			x := r.Min.X + cIdx*(keyW+keyGap)
			y := startY + rIdx*(keyH+keyGap)
			keyRect := image.Rect(x, y, x+keyW, y+keyH)
			selected := rIdx == k.row && cIdx == k.col
			fill := theme.surface
			switch label {
			case "SHF", "shf", "123", "abc", "SPC", "BS", "OK":
				fill = theme.surfaceMuted
			}
			if selected {
				fill = theme.accent
			}
			drawSurface(screen, keyRect, SurfaceOptions{Radius: radiusKeycap, Fill: fill})
			labelColor := theme.text
			badgeColor := theme.textMuted
			if selected {
				labelColor = theme.onAccent
				badgeColor = theme.onAccent
			}
			switch {
			case label == "SPC":
				bar := image.Rect(x+keyW/2-16, y+keyH/2-3, x+keyW/2+16, y+keyH/2+3)
				drawSurface(screen, bar, SurfaceOptions{Radius: 3, Fill: labelColor})
			case oskKeyGlyphs[label] != "":
				const glyphSize = 24
				drawIcon(screen, oskKeyGlyphs[label], image.Rect(
					x+(keyW-glyphSize)/2, y+(keyH-glyphSize)/2,
					x+(keyW+glyphSize)/2, y+(keyH+glyphSize)/2), IconOptions{Color: labelColor})
			default:
				drawText(screen, label, float64(x+keyW/2), float64(vcenterY(y, keyH, textBody, weightRegular)),
					TextOptions{Size: textBody, Color: labelColor, Align: alignCenter})
			}
			if b := oskKeyBadges[label]; b != "" {
				drawText(screen, b, float64(x+keyW-7), float64(y+5),
					TextOptions{Size: 9, Weight: weightSemiBold, Color: badgeColor, Align: alignRight})
			}
		}
	}
}
