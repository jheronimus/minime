// screen.go owns the whole video path: the Frame the core's pixels land in, the
// pixel-format conversion and lookup tables, the scratch slots the producer and
// the UI thread exchange through, the upload texture, and the presentation with
// scaling, effects and bezel artwork.

package game

import (
	"bytes"
	"embed"
	"fmt"
	"image"
	"image/color"
	_ "image/png"
	"io/fs"
	"math"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/jheronimus/minime/launcher/platform"
)

// bezelFS holds the 640x480 bezel artwork. The art comes from drkhrse's
// Miyoo bezel pack (drkhrse_miyoo_bezels); each PNG keeps a transparent window
// where the game frame is meant to sit.
//
//go:embed bezels
var bezelFS embed.FS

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

// Every filter mode runs as a Kage shader so all four share one draw path.
// Smooth is the Kage port of zadpos' Sharp-Shimmerless shader; the other three
// follow MinUI's Sharp, Crisp and Soft modes.

//go:embed shaders/nearest.kage
var sharpShaderSource []byte

//go:embed shaders/bilinear.kage
var softShaderSource []byte

//go:embed shaders/sharp-shimmerless.kage
var smoothShaderSource []byte

//go:embed shaders/crisp.kage
var crispShaderSource []byte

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

// Screen is one session's whole video path: the frame handover the core writes
// into, the pixel conversion, the texture the presenter uploads, and the
// effects that size and dress the picture. The core goroutine produces frames, the app goroutine presents
// them; mu guards only the handover, because both sides hold it for a few
// instructions rather than a whole draw.
type Screen struct {
	mu          sync.Mutex
	pending     Frame // newest complete frame, waiting for the presenter
	frame       Frame // the frame the presenter currently shows
	pendingSlot int   // scratch index pending aliases, 0 = none (slots are 1-based)
	frameSlot   int   // scratch index frame aliases, 0 = none
	writeSlot   int   // scratch index the producer is filling, 0 = none
	scratch     [3]Frame
	next        int // next scratch candidate, 0-based

	texture *ebiten.Image // the presenter's upload target, sized to the frame
	flipY   bool          // the presented frame's rows are bottom-up
	aspect  atomic.Uint64 // geometry the core published; written by its goroutine

	cfg      platform.EffectsConfig
	settings *platform.SettingsStore
	system   string
	panelW   int
	panelH   int
	// internal reports that gameplay is on the handheld panel rather than an
	// HDMI output. Bezel art is scaled for the panel only, so HDMI never
	// offers or draws it even when the panel mode is 640x480.
	internal bool

	bezelKey string
	bezel    *ebiten.Image
	bezelAt  image.Point // center of the artwork's transparent window

	// assetPath caches the embedded-art lookup for the current scaling mode:
	// BezelOn runs every frame and must not hit the embedded filesystem.
	assetScaling platform.ScalingMode
	assetPath    string
	assetReady   bool

	// overlayKey identifies the rasterized overlay so it is rebuilt only when
	// the picture geometry or effect changes.
	overlayKey struct {
		effect       platform.ScreenEffect
		w, h         int
		cellW, cellH int
	}
	overlay     *ebiten.Image
	overlayRect image.Rectangle

	sharp, soft, smooth, crisp *ebiten.Shader
}

// NewScreen builds the video path and restores the persisted effects. panelW
// and panelH are the internal panel's mode, and internal says whether gameplay
// is on that panel; together they decide whether bezel artwork applies.
func NewScreen(settings *platform.SettingsStore, system string, panelW, panelH int, internal bool) *Screen {
	s := &Screen{settings: settings, system: system, panelW: panelW, panelH: panelH, internal: internal}
	if settings != nil {
		s.cfg = settings.Snapshot().VideoEffects
	}
	s.cfg = normalizeEffects(s.cfg)
	s.sharp = compileShader("nearest", sharpShaderSource)
	s.soft = compileShader("bilinear", softShaderSource)
	s.smooth = compileShader("sharp-shimmerless", smoothShaderSource)
	s.crisp = compileShader("crisp", crispShaderSource)
	return s
}

// compileShader builds one shader and reports a failure on stderr.
func compileShader(name string, source []byte) *ebiten.Shader {
	sh, err := ebiten.NewShader(source)
	if err != nil {
		fmt.Fprintf(os.Stderr, "shader: compile %s: %v\n", name, err)
		return nil
	}
	return sh
}

// --- Frame handover ---

// begin returns the producer's buffer for a width×height frame. The slot it
// picks is recorded so end can publish the right one; only the producer calls
// begin/end, always paired on the emulation goroutine.
func (s *Screen) begin(width, height int) []byte {
	need := width * height * 4
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.scratch {
		idx := (s.next + i) % len(s.scratch)
		slot := idx + 1
		if slot == s.pendingSlot || slot == s.frameSlot {
			continue
		}
		s.writeSlot = slot
		s.next = (idx + 1) % len(s.scratch)
		if cap(s.scratch[idx].RGBA) < need {
			s.scratch[idx].RGBA = make([]byte, need)
		}
		return s.scratch[idx].RGBA[:need]
	}
	// Unreachable: three slots, at most two referenced. Fall back to the next
	// candidate rather than stall the core.
	idx := s.next
	s.writeSlot = idx + 1
	s.next = (idx + 1) % len(s.scratch)
	if cap(s.scratch[idx].RGBA) < need {
		s.scratch[idx].RGBA = make([]byte, need)
	}
	return s.scratch[idx].RGBA[:need]
}

// end publishes the frame the producer just converted.
func (s *Screen) end(f Frame) {
	s.mu.Lock()
	s.pending = f
	s.pendingSlot = s.writeSlot
	s.writeSlot = 0
	s.mu.Unlock()
}

// take hands the newest frame to the presenter and releases the previous one.
func (s *Screen) take() (Frame, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending.RGBA == nil {
		return Frame{}, false
	}
	s.frame, s.frameSlot = s.pending, s.pendingSlot
	s.pending, s.pendingSlot = Frame{}, 0
	return s.frame, true
}

// shown returns the frame the presenter is showing.
func (s *Screen) shown() Frame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frame
}

// --- Geometry ---

// applyGeometry records the aspect ratio the core published.
func (s *Screen) applyGeometry(geom GameGeometry) {
	if geom.AspectRatio > 0 {
		s.aspect.Store(math.Float64bits(geom.AspectRatio))
	} else if geom.BaseWidth > 0 && geom.BaseHeight > 0 {
		s.aspect.Store(math.Float64bits(float64(geom.BaseWidth) / float64(geom.BaseHeight)))
	}
}

// aspectRatio is the geometry the core most recently published.
func (s *Screen) aspectRatio() float64 {
	return math.Float64frombits(s.aspect.Load())
}

// --- Presentation ---

// draw uploads the newest completed frame, if one arrived, and presents it.
func (s *Screen) draw(dst *ebiten.Image) {
	// The screen is not cleared between frames, and Present letterboxes, so
	// the backdrop has to be painted here or stale pixels show around the game.
	dst.Fill(color.Black)
	if frame, ok := s.take(); ok {
		if s.texture == nil || s.texture.Bounds().Dx() != frame.Width || s.texture.Bounds().Dy() != frame.Height {
			// A core that changes resolution mid-session needs a new texture;
			// release the old one or every switch leaks a GPU allocation.
			if s.texture != nil {
				s.texture.Deallocate()
			}
			s.texture = ebiten.NewImage(frame.Width, frame.Height)
		}
		s.texture.WritePixels(frame.RGBA)
		s.flipY = frame.FlipY
	}
	if s.texture == nil {
		return
	}
	s.present(dst, s.texture)
}

// present draws one frame with the configured scaling, overlay and bezel.
func (s *Screen) present(dst, frame *ebiten.Image) {
	fb := frame.Bounds()
	cw, ch := float64(fb.Dx()), float64(fb.Dy())
	sb := dst.Bounds()
	if cw <= 0 || ch <= 0 || sb.Dx() <= 0 || sb.Dy() <= 0 {
		return
	}

	ar := s.aspectRatio()
	if ar <= 0 {
		ar = cw / ch
	}
	effW := ch * ar

	fw, fh := 0.0, 0.0
	switch s.cfg.Scaling {
	case platform.ScalingNative:
		f := s.integerScale(cw, ch, float64(sb.Dx()), float64(sb.Dy()))
		fw, fh = cw*f, ch*f
	case platform.ScalingStretch:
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
	if s.bezelApplies(sb) && s.loadBezel() {
		ox += float64(s.bezelAt.X - (sb.Min.X + sb.Dx()/2))
		oy += float64(s.bezelAt.Y - (sb.Min.Y + sb.Dy()/2))
	}

	s.drawFiltered(dst, frame, fw, fh, ox, oy)

	r := image.Rect(
		int(math.Round(ox)), int(math.Round(oy)),
		int(math.Round(ox+fw)), int(math.Round(oy+fh)),
	)
	s.drawEffect(dst, r, fw/cw, fh/ch)
	s.drawBezel(dst, sb)
}

// drawFiltered draws frame into the rect at (ox, oy) with size (fw, fh) through
// the shader for the configured filter. It draws with the nearest or linear
// filter when that shader is not available, so a compile failure still shows a
// picture.
//
// flipY renders the picture upside down, which is how a GL readback's bottom-up
// rows reach the screen without anyone reversing them on the CPU.
func (s *Screen) drawFiltered(dst, frame *ebiten.Image, fw, fh, ox, oy float64) {
	fb := frame.Bounds()
	cw, ch := float64(fb.Dx()), float64(fb.Dy())
	if cw <= 0 || ch <= 0 {
		return
	}
	filter := s.cfg.Filter
	flipY := s.flipY
	sx, sy := fw/cw, fh/ch

	sh := s.sharp
	var uniforms map[string]any
	switch filter {
	case "soft":
		sh = s.soft
	case "smooth":
		sh = s.smooth
		uniforms = map[string]any{"Scale": []float32{float32(sx), float32(sy)}}
	case "crisp":
		sh = s.crisp
		sb := dst.Bounds()
		n := crispFactor(cw, ch, float64(sb.Dx()), float64(sb.Dy()))
		if n < 2 {
			// The picture already fills the screen, so a whole-number step
			// adds nothing and a plain blend is the same result.
			sh = s.soft
		} else {
			uniforms = map[string]any{"Step": float32(n)}
		}
	}

	// GeoM composes in call order, so the flip sits between the source and the
	// screen: mirror the picture about its own middle row, then scale and place
	// it. DrawRectShader maps its rect onto the source independently of the
	// GeoM and a negative scale would emit inverted winding, so an upside-down
	// frame always goes through DrawImage.
	geom := ebiten.GeoM{}
	if flipY {
		geom.Translate(0, -ch/2)
		geom.Scale(1, -1)
		geom.Translate(0, ch/2)
	}
	geom.Scale(sx, sy)
	geom.Translate(ox, oy)

	if sh == nil || flipY {
		f := ebiten.FilterNearest
		if filter == "soft" || filter == "crisp" {
			f = ebiten.FilterLinear
		}
		dst.DrawImage(frame, &ebiten.DrawImageOptions{Filter: f, GeoM: geom})
		return
	}

	opts := &ebiten.DrawRectShaderOptions{}
	opts.Images[0] = frame
	opts.Uniforms = uniforms
	opts.GeoM = geom
	dst.DrawRectShader(int(cw), int(ch), sh, opts)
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

// integerScale returns the pixel multiple used by Native scaling: the forced
// factor when it fits, otherwise the largest one that does. Sources larger
// than the screen fall back to a fractional downscale.
func (s *Screen) integerScale(cw, ch, sw, sh float64) float64 {
	maxScale := math.Floor(math.Min(sw/cw, sh/ch))
	if maxScale < 1 {
		return math.Min(sw/cw, sh/ch)
	}
	if forced := float64(s.cfg.Scale); forced > 0 && forced <= maxScale {
		return forced
	}
	return maxScale
}

// --- Effects page ---

// normalizeEffects drops values this build does not understand so the menu and
// renderer never see an out-of-range setting.
func normalizeEffects(c platform.EffectsConfig) platform.EffectsConfig {
	switch c.Scaling {
	case platform.ScalingNative, platform.ScalingStretch:
	default:
		c.Scaling = platform.ScalingAspect
	}
	switch c.Effect {
	case platform.EffectGrid, platform.EffectScanlines:
	default:
		c.Effect = platform.EffectNone
	}
	switch c.Filter {
	case "soft", "smooth", "crisp":
	default:
		c.Filter = ""
	}
	c.Scale = max(0, min(4, c.Scale))
	return c
}

// BezelOn reports whether the persisted setting asks for a bezel this system
// has artwork for.
func (s *Screen) BezelOn() bool {
	return s.cfg.Bezel != nil && *s.cfg.Bezel && s.HasBezel()
}

// HasBezel reports whether the current system and scaling mode have artwork.
// The menu only offers the Bezel row when it does.
func (s *Screen) HasBezel() bool { return s.bezelAsset() != "" }

// bezelAsset returns the embedded PNG serving the current system and scaling
// mode, or "" when the pack has no art for it.
func (s *Screen) bezelAsset() string {
	if s.assetReady && s.assetScaling == s.cfg.Scaling {
		return s.assetPath
	}
	path := s.lookupBezelAsset()
	s.assetScaling = s.cfg.Scaling
	s.assetPath = path
	s.assetReady = true
	return path
}

// lookupBezelAsset resolves the artwork path without caching.
func (s *Screen) lookupBezelAsset() string {
	if !s.internal || s.panelW != platform.DefaultWidth || s.panelH != platform.DefaultHeight {
		return ""
	}
	name, ok := bezelAssets[s.system]
	if !ok {
		return ""
	}
	if s.cfg.Scaling == platform.ScalingNative {
		intName, hasInt := bezelIntAssets[s.system]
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

// Options snapshots the Effects page rows. It uses CoreOption so the menu
// renders it with the same choice-list primitives as core options.
func (s *Screen) Options() []CoreOption {
	opts := []CoreOption{{
		Key:         "scaling",
		Label:       "Scaling",
		Value:       string(s.cfg.Scaling),
		Default:     "",
		Description: "Native uses integer scaling.\nAspect preserves the core's aspect ratio.\nStretch fills the screen with non-square pixels.",
		Choices: []CoreOptionChoice{
			{Value: "", Label: "Aspect"},
			{Value: "native", Label: "Native"},
			{Value: "stretch", Label: "Stretch"},
		},
	}}

	if s.cfg.Scaling == platform.ScalingNative {
		opts = append(opts, CoreOption{
			Key:         "scale",
			Label:       "Scale factor",
			Value:       strconv.Itoa(s.cfg.Scale),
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
			Label:       "Screen effect",
			Value:       string(s.cfg.Effect),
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
			Label:       "Filter",
			Value:       s.cfg.Filter,
			Default:     "",
			Description: "Sharp keeps hard pixel edges. Pixels can look uneven and shimmer while the screen moves.\nCrisp uses whole-number pixels, then a light smooth. Even pixel sizes, slightly soft joins.\nSmooth keeps pixels sharp and smooths only their edges. No shimmer while the screen moves.\nSoft smooths the whole picture. Easiest on the eyes, least detail.",
			Choices: []CoreOptionChoice{
				{Value: "", Label: "Sharp"},
				{Value: "crisp", Label: "Crisp"},
				{Value: "smooth", Label: "Smooth"},
				{Value: "soft", Label: "Soft"},
			},
		},
	)

	if s.HasBezel() {
		bezel := "off"
		if s.BezelOn() {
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

// SetOption applies one Effects row change and persists it. Unknown keys and
// values are ignored.
func (s *Screen) SetOption(key, value string) {
	switch key {
	case "scaling":
		switch platform.ScalingMode(value) {
		case platform.ScalingNative, platform.ScalingStretch:
			s.cfg.Scaling = platform.ScalingMode(value)
		default:
			s.cfg.Scaling = platform.ScalingAspect
		}
	case "scale":
		n, err := strconv.Atoi(value)
		if err != nil {
			return
		}
		s.cfg.Scale = max(0, min(4, n))
	case "effect":
		switch platform.ScreenEffect(value) {
		case platform.EffectGrid, platform.EffectScanlines:
			s.cfg.Effect = platform.ScreenEffect(value)
		default:
			s.cfg.Effect = platform.EffectNone
		}
	case "sharpness":
		switch value {
		case "soft", "smooth", "crisp":
			s.cfg.Filter = value
		default:
			s.cfg.Filter = ""
		}
	case "bezel":
		on := value == "on"
		s.cfg.Bezel = &on
	default:
		return
	}
	s.save()
}

// save persists the effects for the next game and boot.
func (s *Screen) save() {
	if s.settings == nil {
		return
	}
	if err := s.settings.Update(func(cfg *platform.Settings) { cfg.VideoEffects = s.cfg }); err != nil {
		fmt.Fprintf(os.Stderr, "settings: persist video effects: %v\n", err)
	}
}

// --- Chrome ---

// bezelApplies reports whether the active artwork can be drawn on this output:
// the embedded art is 640x480, matching the handheld panel only. HDMI outputs
// and other panel modes skip both the art and its window offset.
func (s *Screen) bezelApplies(sb image.Rectangle) bool {
	return s.BezelOn() && s.internal && sb.Dx() == platform.DefaultWidth && sb.Dy() == platform.DefaultHeight
}

// drawEffect paints the cached grid/scanline overlay over the picture rect.
// Cells follow the on-screen size of one source pixel, so the grid tracks both
// integer multiples and aspect-corrected pixels.
func (s *Screen) drawEffect(dst *ebiten.Image, r image.Rectangle, cellW, cellH float64) {
	eff := s.cfg.Effect
	if eff == platform.EffectNone || r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	ix, iy := int(math.Round(cellW)), int(math.Round(cellH))
	if ix < 2 && iy < 2 {
		return // no room for a visible gap at this scale
	}
	key := s.overlayKey
	key.effect, key.w, key.h, key.cellW, key.cellH = eff, r.Dx(), r.Dy(), ix, iy
	if s.overlay == nil || s.overlayKey != key || s.overlayRect != r {
		if s.overlay != nil {
			s.overlay.Deallocate()
		}
		s.overlay = buildEffectOverlay(r.Dx(), r.Dy(), ix, iy, eff)
		s.overlayKey = key
		s.overlayRect = r
	}
	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterNearest}
	opts.GeoM.Translate(float64(r.Min.X), float64(r.Min.Y))
	dst.DrawImage(s.overlay, opts)
}

// buildEffectOverlay rasterizes the dark cell borders once; the result is
// drawn as a single GPU blit per frame.
func buildEffectOverlay(w, h, cellW, cellH int, eff platform.ScreenEffect) *ebiten.Image {
	const alpha = 0x60 // ~37% black
	buf := make([]byte, w*h*4)
	for y := range h {
		hLine := cellH > 1 && y%cellH == 0
		for x := range w {
			line := hLine
			if eff == platform.EffectGrid && !line {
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

// loadBezel decodes the active artwork and records its window centre. It loads
// at most one 640x480 bezel per session.
func (s *Screen) loadBezel() bool {
	path := s.bezelAsset()
	if path == "" {
		return false
	}
	if s.bezelKey == path && s.bezel != nil {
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
	if s.bezel != nil {
		s.bezel.Deallocate()
	}
	s.bezel = ebiten.NewImageFromImage(img)
	s.bezelAt = transparentCenter(img)
	s.bezelKey = path
	return true
}

// drawBezel draws the artwork 1:1 over the 640x480 panel.
func (s *Screen) drawBezel(dst *ebiten.Image, sb image.Rectangle) {
	if s.bezel == nil || !s.bezelApplies(sb) {
		return
	}
	bb := s.bezel.Bounds()
	if bb.Dx() != sb.Dx() || bb.Dy() != sb.Dy() {
		return
	}
	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterNearest}
	opts.GeoM.Translate(float64(sb.Min.X), float64(sb.Min.Y))
	dst.DrawImage(s.bezel, opts)
}

// transparentCenter returns the centre of a bezel's fully transparent window,
// which is the picture area the artwork is built around.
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

// Close releases the cached GPU images when the session ends.
func (s *Screen) Close() {
	if s.texture != nil {
		s.texture.Deallocate()
		s.texture = nil
	}
	if s.bezel != nil {
		s.bezel.Deallocate()
		s.bezel = nil
	}
	if s.overlay != nil {
		s.overlay.Deallocate()
		s.overlay = nil
	}
	s.overlayKey = struct {
		effect       platform.ScreenEffect
		w, h         int
		cellW, cellH int
	}{}
	s.bezelKey = ""
	s.assetReady = false
}
