package main

import (
	"bytes"
	"embed"
	"fmt"
	"image"
	_ "image/png"
	"io/fs"
	"math"
	"os"
	"strconv"

	"github.com/hajimehoshi/ebiten/v2"
)

// bezelFS holds the 640x480 bezel artwork. The art comes from drkhrse's
// Miyoo bezel pack (drkhrse_miyoo_bezels); each PNG keeps a transparent window
// where the game frame is meant to sit.
//
//go:embed bezels
var bezelFS embed.FS

// ScalingMode selects how a core frame is sized on the panel.
type ScalingMode int

const (
	// ScalingAspect preserves the core's reported aspect ratio
	ScalingAspect ScalingMode = iota
	// ScalingNative uses an integer pixel multiple
	ScalingNative
	// ScalingStretch fills the panel with non-square pixels
	ScalingStretch
)

// ScreenEffect overlays a simulated LCD grid or CRT scanlines.
type ScreenEffect int

const (
	EffectNone ScreenEffect = iota
	EffectGrid
	EffectScanlines
)

// EffectsConfig is the persisted Effects page state.
type EffectsConfig struct {
	Scaling string `json:"scaling,omitempty"` // "" aspect, "native", "stretch"
	Scale   int    `json:"scale,omitempty"`   // 0 = auto, else forced integer factor
	Effect  string `json:"effect,omitempty"`  // "", "grid", "scanlines"
	Filter  string `json:"filter,omitempty"`  // "" sharp, "soft", "smooth", "crisp"
	Bezel   *bool  `json:"bezel,omitempty"`   // nil = off
}

// bezelAssets maps a system folder to its bezel artwork. A dedicated _int
// variant is used with Native scaling because its window matches an
// integer-scaled picture instead of a stretched one; systems without one get
// no bezel in Native mode.
var bezelAssets = map[string]string{
	"gb":   "gb",
	"gbc":  "gbc",
	"gba":  "gba",
	"gg":   "gg",
	"ngp":  "ngp",
	"ws":   "ws",
	"lynx": "lynx",
}

// bezelIntAssets notes which systems ship separate integer-scaled art. GBA only
// ships the offset version, which is already drawn for an integer-scaled
// picture, so it serves both modes.
var bezelIntAssets = map[string]string{
	"gb":  "gb_int",
	"gbc": "gbc_int",
	"gg":  "gg_int",
	"gba": "gba",
}

// Effects owns the display-side video effects: scaling, integer factor, the
// grid/scanline overlay and the optional bezel. A session creates one and the
// menu edits it through Options and SetOption.
type Effects struct {
	settings *SettingsStore
	system   string
	panelW   int
	panelH   int
	// internal reports that gameplay is on the handheld panel rather than an
	// HDMI output. Bezel art is scaled for the panel only, so HDMI never
	// offers or draws it even when the panel mode is 640x480.
	internal bool
	cfg      EffectsConfig

	bezelKey string
	bezel    *ebiten.Image
	bezelAt  image.Point // center of the artwork's transparent window

	// assetPath caches the embedded-art lookup for the current scaling mode:
	// bezelOn runs every frame and must not hit the embedded filesystem.
	assetScaling ScalingMode
	assetPath    string
	assetReady   bool

	overlayKey  effectOverlayKey
	overlay     *ebiten.Image
	overlayRect image.Rectangle

	// crisp holds the integer-scaled intermediate picture used by Crisp.
	crisp *ebiten.Image
}

// effectOverlayKey identifies a rasterized overlay so it is rebuilt only when
// the picture geometry or effect changes.
type effectOverlayKey struct {
	effect       ScreenEffect
	w, h         int
	cellW, cellH int
}

// NewEffects restores the persisted effects for a system. panelW/panelH are the internal panel's mode and internal says whether gameplay is on that panel; together they decide whether bezel artwork applies.
func NewEffects(settings *SettingsStore, system string, panelW, panelH int, internal bool) *Effects {
	e := &Effects{settings: settings, system: system, panelW: panelW, panelH: panelH, internal: internal}
	if settings != nil {
		e.cfg = settings.Snapshot().VideoEffects
	}
	e.cfg = normalizeEffects(e.cfg)
	return e
}

// normalizeEffects drops values this build does not understand so the menu and renderer never see an out-of-range setting.
func normalizeEffects(c EffectsConfig) EffectsConfig {
	switch c.Scaling {
	case "native", "stretch":
	default:
		c.Scaling = ""
	}
	switch c.Effect {
	case "grid", "scanlines":
	default:
		c.Effect = ""
	}
	switch c.Filter {
	case "soft", "smooth", "crisp":
	default:
		c.Filter = ""
	}
	c.Scale = max(0, min(4, c.Scale))
	return c
}

func (e *Effects) scaling() ScalingMode {
	switch e.cfg.Scaling {
	case "native":
		return ScalingNative
	case "stretch":
		return ScalingStretch
	}
	return ScalingAspect
}

func (e *Effects) effect() ScreenEffect {
	switch e.cfg.Effect {
	case "grid":
		return EffectGrid
	case "scanlines":
		return EffectScanlines
	}
	return EffectNone
}

func (e *Effects) filter() string {
	return e.cfg.Filter
}

func (e *Effects) bezelOn() bool {
	return e.cfg.Bezel != nil && *e.cfg.Bezel && e.HasBezel()
}

// bezelAsset returns the embedded PNG serving the current system and scaling mode, or "" when the pack has no art for it.
func (e *Effects) bezelAsset() string {
	if e.assetReady && e.assetScaling == e.scaling() {
		return e.assetPath
	}
	path := e.lookupBezelAsset()
	e.assetScaling = e.scaling()
	e.assetPath = path
	e.assetReady = true
	return path
}

// lookupBezelAsset resolves the artwork path without caching.
func (e *Effects) lookupBezelAsset() string {
	if !e.internal || e.panelW != defaultWidth || e.panelH != defaultHeight {
		return ""
	}
	name, ok := bezelAssets[e.system]
	if !ok {
		return ""
	}
	if e.scaling() == ScalingNative {
		intName, hasInt := bezelIntAssets[e.system]
		if !hasInt {
			return ""
		}
		name = intName
	}
	path := "bezels/" + name + ".png"
	if _, err := fs.Stat(bezelFS, path); err != nil {
		return ""
	}
	return path
}

// HasBezel reports whether the current system and scaling mode have artwork. The menu only offers the Bezel row when it does.
func (e *Effects) HasBezel() bool { return e.bezelAsset() != "" }

// Options snapshots the page rows. It uses CoreOption so the menu renders it with the same choice-list primitives as core options.
func (e *Effects) Options() []CoreOption {
	opts := []CoreOption{{
		Key:         "scaling",
		Label:       "Scaling",
		Value:       e.cfg.Scaling,
		Default:     "",
		Description: "Native uses integer scaling.\nAspect preserves the core's aspect ratio.\nStretch fills the screen with non-square pixels.",
		Choices: []CoreOptionChoice{
			{Value: "", Label: "Aspect"},
			{Value: "native", Label: "Native"},
			{Value: "stretch", Label: "Stretch"},
		},
	}}

	if e.scaling() == ScalingNative {
		opts = append(opts, CoreOption{
			Key:         "scale",
			Label:       "Scale Factor",
			Value:       strconv.Itoa(e.cfg.Scale),
			Default:     "0",
			Description: "Force the integer multiple used by Native scaling.\nAuto picks the largest that fits the screen.",
			Choices: []CoreOptionChoice{
				{Value: "0", Label: "Auto"},
				{Value: "1", Label: "1x"},
				{Value: "2", Label: "2x"},
				{Value: "3", Label: "3x"},
				{Value: "4", Label: "4x"},
			},
		})
	}

	opts = append(opts,
		CoreOption{
			Key:         "effect",
			Label:       "Screen Effect",
			Value:       e.cfg.Effect,
			Default:     "",
			Description: "Grid simulates an LCD pixel grid.\nScanlines simulate CRT lines.\nEffects look best with Native scaling.",
			Choices: []CoreOptionChoice{
				{Value: "", Label: "Off"},
				{Value: "grid", Label: "Grid"},
				{Value: "scanlines", Label: "Scanlines"},
			},
		},
		CoreOption{
			Key:         "sharpness",
			Label:       "Sharpness",
			Value:       e.cfg.Filter,
			Default:     "",
			Description: "Soft smooths the whole picture.\nSmooth keeps pixels sharp and stops shimmer while the screen moves.\nCrisp upscales by a whole number, then smooths into the screen.\nSharp uses nearest-neighbour sampling.",
			Choices: []CoreOptionChoice{
				{Value: "soft", Label: "Soft"},
				{Value: "smooth", Label: "Smooth"},
				{Value: "crisp", Label: "Crisp"},
				{Value: "", Label: "Sharp"},
			},
		},
	)

	if e.HasBezel() {
		bezel := "off"
		if e.bezelOn() {
			bezel = "on"
		}
		opts = append(opts, CoreOption{
			Key:         "bezel",
			Label:       "Bezel",
			Value:       bezel,
			Default:     "off",
			Description: "Frame the game with the system's 640x480 bezel artwork.",
			Choices: []CoreOptionChoice{
				{Value: "off", Label: "Off"},
				{Value: "on", Label: "On"},
			},
		})
	}
	return opts
}

// SetOption applies one Effects row change and persists it. Unknown keys and values are ignored.
func (e *Effects) SetOption(key, value string) {
	switch key {
	case "scaling":
		switch value {
		case "native", "stretch":
			e.cfg.Scaling = value
		default:
			e.cfg.Scaling = ""
		}
	case "scale":
		n, err := strconv.Atoi(value)
		if err != nil {
			return
		}
		e.cfg.Scale = max(0, min(4, n))
	case "effect":
		switch value {
		case "grid", "scanlines":
			e.cfg.Effect = value
		default:
			e.cfg.Effect = ""
		}
	case "sharpness":
		switch value {
		case "soft", "smooth", "crisp":
			e.cfg.Filter = value
		default:
			e.cfg.Filter = ""
		}
	case "bezel":
		on := value == "on"
		e.cfg.Bezel = &on
	default:
		return
	}
	e.save()
}

// save persists the effects for the next game and boot.
func (e *Effects) save() {
	if e.settings == nil {
		return
	}
	if err := e.settings.Update(func(s *Settings) { s.VideoEffects = e.cfg }); err != nil {
		fmt.Fprintf(os.Stderr, "settings: persist video effects: %v\n", err)
	}
}

// Draw presents one frame with the configured scaling, overlay and bezel.
func (e *Effects) Draw(screen, frame *ebiten.Image, aspectRatio float64) {
	fb := frame.Bounds()
	cw, ch := float64(fb.Dx()), float64(fb.Dy())
	sb := screen.Bounds()
	if cw <= 0 || ch <= 0 || sb.Dx() <= 0 || sb.Dy() <= 0 {
		return
	}

	ar := aspectRatio
	if ar <= 0 {
		ar = cw / ch
	}
	effW := ch * ar

	fw, fh := 0.0, 0.0
	switch e.scaling() {
	case ScalingNative:
		f := e.integerScale(cw, ch, float64(sb.Dx()), float64(sb.Dy()))
		fw, fh = cw*f, ch*f
	case ScalingStretch:
		fw, fh = float64(sb.Dx()), float64(sb.Dy())
	default:
		scale := math.Min(float64(sb.Dx())/effW, float64(sb.Dy())/ch)
		fw, fh = effW*scale, ch*scale
	}

	ox := float64(sb.Min.X) + (float64(sb.Dx())-fw)/2
	oy := float64(sb.Min.Y) + (float64(sb.Dy())-fh)/2
	// The bezel's artwork is not necessarily centred: GBA's offset version
	// places its window 24px above the screen centre. Shift the picture by the
	// same amount so the art frames it instead of overlapping it.
	if e.bezelApplies(sb) && e.loadBezel() {
		ox += float64(e.bezelAt.X - (sb.Min.X + sb.Dx()/2))
		oy += float64(e.bezelAt.Y - (sb.Min.Y + sb.Dy()/2))
	}

	switch e.filter() {
	case "soft":
		opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
		opts.GeoM.Scale(fw/cw, fh/ch)
		opts.GeoM.Translate(ox, oy)
		screen.DrawImage(frame, opts)
	case "smooth":
		drawSmooth(screen, frame, fw, fh, ox, oy)
	case "crisp":
		e.drawCrisp(screen, frame, fw, fh, ox, oy)
	default:
		opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterNearest}
		opts.GeoM.Scale(fw/cw, fh/ch)
		opts.GeoM.Translate(ox, oy)
		screen.DrawImage(frame, opts)
	}

	r := image.Rect(
		int(math.Round(ox)), int(math.Round(oy)),
		int(math.Round(ox+fw)), int(math.Round(oy+fh)),
	)
	e.drawEffect(screen, r, fw/cw, fh/ch)
	e.drawBezel(screen, sb)
}

// crispFactor mirrors MinUI's Crisp mode: two times for pictures 160 or more
// pixels tall, four times for shorter ones, and never more than the panel fits.
// One means the picture is already larger than the screen and stays linear.
func crispFactor(cw, ch, sw, sh float64) int {
	n := 2
	if ch < 160 {
		n = 4
	}
	for n > 1 && (cw*float64(n) > sw || ch*float64(n) > sh) {
		n--
	}
	return n
}

// drawCrisp draws frame into the rect at (ox, oy) with size (fw, fh) by first
// scaling it by a whole number with nearest sampling, then resampling that
// picture with linear filtering. The whole-number step keeps the pixels square
// and even; the linear step fits the panel without hard uneven borders.
func (e *Effects) drawCrisp(screen, frame *ebiten.Image, fw, fh, ox, oy float64) {
	fb := frame.Bounds()
	cw, ch := float64(fb.Dx()), float64(fb.Dy())
	sb := screen.Bounds()
	if cw <= 0 || ch <= 0 {
		return
	}
	n := crispFactor(cw, ch, float64(sb.Dx()), float64(sb.Dy()))
	if n < 2 {
		opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
		opts.GeoM.Scale(fw/cw, fh/ch)
		opts.GeoM.Translate(ox, oy)
		screen.DrawImage(frame, opts)
		return
	}
	iw, ih := int(cw)*n, int(ch)*n
	if e.crisp == nil || e.crisp.Bounds().Dx() != iw || e.crisp.Bounds().Dy() != ih {
		if e.crisp != nil {
			e.crisp.Deallocate()
		}
		e.crisp = ebiten.NewImage(iw, ih)
	}
	up := &ebiten.DrawImageOptions{Filter: ebiten.FilterNearest}
	up.GeoM.Scale(float64(n), float64(n))
	e.crisp.DrawImage(frame, up)

	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
	opts.GeoM.Scale(fw/float64(iw), fh/float64(ih))
	opts.GeoM.Translate(ox, oy)
	screen.DrawImage(e.crisp, opts)
}

// bezelApplies reports whether the active artwork can be drawn on this output: the embedded art is 640x480, matching the handheld panel only. HDMI outputs and other panel modes skip both the art and its window offset.
func (e *Effects) bezelApplies(sb image.Rectangle) bool {
	return e.bezelOn() && e.internal && sb.Dx() == defaultWidth && sb.Dy() == defaultHeight
}

// integerScale returns the pixel multiple used by Native scaling: the forced factor when it fits, otherwise the largest one that does. Sources larger than the screen fall back to a fractional downscale.
func (e *Effects) integerScale(cw, ch, sw, sh float64) float64 {
	maxScale := math.Floor(math.Min(sw/cw, sh/ch))
	if maxScale < 1 {
		return math.Min(sw/cw, sh/ch)
	}
	if forced := float64(e.cfg.Scale); forced > 0 && forced <= maxScale {
		return forced
	}
	return maxScale
}

// drawEffect paints the cached grid/scanline overlay over the picture rect. Cells follow the on-screen size of one source pixel, so the grid tracks both integer multiples and aspect-corrected pixels.
func (e *Effects) drawEffect(screen *ebiten.Image, r image.Rectangle, cellW, cellH float64) {
	eff := e.effect()
	if eff == EffectNone || r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	ix, iy := int(math.Round(cellW)), int(math.Round(cellH))
	if ix < 2 && iy < 2 {
		return // no room for a visible gap at this scale
	}
	key := effectOverlayKey{effect: eff, w: r.Dx(), h: r.Dy(), cellW: ix, cellH: iy}
	if e.overlay == nil || e.overlayKey != key || e.overlayRect != r {
		if e.overlay != nil {
			e.overlay.Deallocate()
		}
		e.overlay = buildEffectOverlay(r.Dx(), r.Dy(), ix, iy, eff)
		e.overlayKey = key
		e.overlayRect = r
	}
	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterNearest}
	opts.GeoM.Translate(float64(r.Min.X), float64(r.Min.Y))
	screen.DrawImage(e.overlay, opts)
}

// buildEffectOverlay rasterizes the dark cell borders once; the result is drawn as a single GPU blit per frame.
func buildEffectOverlay(w, h, cellW, cellH int, eff ScreenEffect) *ebiten.Image {
	const alpha = 0x60 // ~37% black
	buf := make([]byte, w*h*4)
	for y := range h {
		hLine := cellH > 1 && y%cellH == 0
		for x := range w {
			line := hLine
			if eff == EffectGrid && !line {
				line = cellW > 1 && x%cellW == 0
			}
			if line {
				buf[(y*w+x)*4+3] = alpha
			}
		}
	}
	img := ebiten.NewImage(w, h)
	img.WritePixels(buf)
	return img
}

// Close releases the cached GPU images when the session ends.
func (e *Effects) Close() {
	if e.bezel != nil {
		e.bezel.Deallocate()
		e.bezel = nil
	}
	if e.overlay != nil {
		e.overlay.Deallocate()
		e.overlay = nil
	}
	if e.crisp != nil {
		e.crisp.Deallocate()
		e.crisp = nil
	}
	e.overlayKey = effectOverlayKey{}
	e.bezelKey = ""
	e.assetReady = false
}

// loadBezel decodes the active artwork and records its window centre. It loads at most one 640x480 bezel per session.
func (e *Effects) loadBezel() bool {
	path := e.bezelAsset()
	if path == "" {
		return false
	}
	if e.bezelKey == path && e.bezel != nil {
		return true
	}
	data, err := bezelFS.ReadFile(path)
	if err != nil {
		return false
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		fmt.Fprintf(os.Stderr, "bezel: decode %s: %v\n", path, err)
		return false
	}
	if e.bezel != nil {
		e.bezel.Deallocate()
	}
	e.bezel = ebiten.NewImageFromImage(img)
	e.bezelAt = transparentCenter(img)
	e.bezelKey = path
	return true
}

// drawBezel draws the artwork 1:1 over the 640x480 panel.
func (e *Effects) drawBezel(screen *ebiten.Image, sb image.Rectangle) {
	if e.bezel == nil || !e.bezelApplies(sb) {
		return
	}
	bb := e.bezel.Bounds()
	if bb.Dx() != sb.Dx() || bb.Dy() != sb.Dy() {
		return
	}
	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterNearest}
	opts.GeoM.Translate(float64(sb.Min.X), float64(sb.Min.Y))
	screen.DrawImage(e.bezel, opts)
}

// transparentCenter returns the centre of a bezel's fully transparent window, which is the picture area the artwork is built around.
func transparentCenter(img image.Image) image.Point {
	b := img.Bounds()
	minX, minY, maxX, maxY := b.Max.X, b.Max.Y, b.Min.X-1, b.Min.Y-1
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a != 0 {
				continue
			}
			minX = min(minX, x)
			minY = min(minY, y)
			maxX = max(maxX, x)
			maxY = max(maxY, y)
		}
	}
	if maxX < minX || maxY < minY {
		return image.Pt(b.Min.X+b.Dx()/2, b.Min.Y+b.Dy()/2)
	}
	return image.Pt((minX+maxX)/2, (minY+maxY)/2)
}
