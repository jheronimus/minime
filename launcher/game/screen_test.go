package game

import (
	"bytes"
	"image"
	"image/color"
	"testing"
	"unsafe"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/jheronimus/minime/launcher/platform"
)

func TestVideoConverterConvert(t *testing.T) {
	tests := []struct {
		name   string
		format uint32
		width  int
		height int
		pitch  int
		src    []byte
		want   []byte
	}{
		{
			name:   "RGB565 pure red and green with pitch padding",
			format: PixelFormatRGB565,
			width:  2,
			height: 1,
			pitch:  6, // 4 bytes pixel data + 2 bytes padding
			// Pixel 0: 0xF800 (R=31,G=0,B=0); Pixel 1: 0x07E0 (R=0,G=63,B=0)
			src:  []byte{0x00, 0xF8, 0xE0, 0x07, 0xAA, 0xBB},
			want: []byte{255, 0, 0, 255, 0, 255, 0, 255},
		},
		{
			name:   "0RGB1555 pure red and blue",
			format: PixelFormat0RGB1555,
			width:  2,
			height: 1,
			pitch:  4,
			// Pixel 0: 0x7C00 (R=31,G=0,B=0); Pixel 1: 0x001F (R=0,G=0,B=31)
			src:  []byte{0x00, 0x7C, 0x1F, 0x00},
			want: []byte{255, 0, 0, 255, 0, 0, 255, 255},
		},
		{
			name:   "XRGB8888 BGRA little-endian to RGBA",
			format: PixelFormatXRGB8888,
			width:  1,
			height: 1,
			pitch:  4,
			src:    []byte{0x10, 0x20, 0x30, 0x00}, // B=0x10, G=0x20, R=0x30
			want:   []byte{0x30, 0x20, 0x10, 255},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dst := make([]byte, tt.width*tt.height*4)
			frame := convertFrame(dst, unsafe.Pointer(&tt.src[0]), tt.width, tt.height, tt.pitch, tt.format)
			if frame.Width != tt.width || frame.Height != tt.height {
				t.Fatalf("got %dx%d, want %dx%d", frame.Width, frame.Height, tt.width, tt.height)
			}
			if !bytes.Equal(frame.RGBA, tt.want) {
				t.Fatalf("RGBA = %v, want %v", frame.RGBA, tt.want)
			}
		})
	}

	dst := make([]byte, 16)
	if got := convertFrame(dst, nil, 2, 2, 4, PixelFormatRGB565); got.Width != 0 || got.RGBA != nil {
		t.Fatalf("expected empty Frame on nil data, got %+v", got)
	}
}

// TestFrameBufferNeverTears pins the contract thumbnails and screenshots rely
// on: the published frame is never a buffer the producer writes into, so a
// reader that copies it under the lock always sees one whole frame.
func TestFrameBufferNeverTears(t *testing.T) {
	var b Screen
	for gen := range 4 {
		buf := b.begin(2, 2)
		for i := range buf {
			buf[i] = byte(gen)
		}
		b.end(convertFrame(buf, unsafe.Pointer(&buf[0]), 2, 2, 8, PixelFormatXRGB8888))
	}
	if _, ok := b.take(); !ok {
		t.Fatal("take should report the published frame")
	}

	shown := b.shown()
	if len(shown.RGBA) == 0 {
		t.Fatal("shown should report the presented frame")
	}
	// Converting through every scratch slot must not disturb the frame the
	// presenter shows: with only two buffers the producer laps back onto it.
	copyOfShown := append([]byte(nil), shown.RGBA...)
	for gen := range 6 {
		buf := b.begin(2, 2)
		for i := range buf {
			buf[i] = byte(gen + 1)
		}
		b.end(convertFrame(buf, unsafe.Pointer(&buf[0]), 2, 2, 8, PixelFormatXRGB8888))
	}
	if !bytes.Equal(shown.RGBA, copyOfShown) {
		t.Fatal("a new conversion overwrote the frame the presenter shows")
	}

	var empty Screen
	if _, ok := empty.take(); ok {
		t.Fatal("take on a fresh buffer should report nothing")
	}
	if empty.shown().RGBA != nil {
		t.Fatal("shown on a fresh buffer should be empty")
	}
}

// TestFilterShadersCompile checks the embedded Kage sources without a GPU.
func TestFilterShadersCompile(t *testing.T) {
	sources := map[string][]byte{
		"nearest":           sharpShaderSource,
		"bilinear":          softShaderSource,
		"crisp":             crispShaderSource,
		"sharp-shimmerless": smoothShaderSource,
	}
	for name, src := range sources {
		if _, err := ebiten.NewShader(src); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestCrispFactor pins the integer multiple used before the linear step.
func TestCrispFactor(t *testing.T) {
	tests := []struct {
		cw, ch, sw, sh float64
		want           int
	}{
		{256, 224, 640, 480, 2}, // 240p: two times
		{320, 240, 640, 480, 2}, // 320x240 at two times
		{160, 144, 640, 480, 3}, // GB: four would not fit the height
		{640, 480, 640, 480, 1}, // already panel size
	}
	for _, tt := range tests {
		if got := crispFactor(tt.cw, tt.ch, tt.sw, tt.sh); got != tt.want {
			t.Errorf("crispFactor(%vx%v) = %d, want %d", tt.cw, tt.ch, got, tt.want)
		}
	}
}

// fillOpaque fills an image with opaque black and punches a transparent hole.
func fillOpaque(img *image.RGBA, hole image.Rectangle) {
	for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
		for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
			img.SetRGBA(x, y, color.RGBA{A: 0xFF})
		}
	}
	for y := hole.Min.Y; y < hole.Max.Y; y++ {
		for x := hole.Min.X; x < hole.Max.X; x++ {
			img.SetRGBA(x, y, color.RGBA{})
		}
	}
}

func TestTransparentCenter(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 640, 480))
	fillOpaque(img, image.Rect(200, 100, 500, 400))
	if got, want := transparentCenter(img), image.Pt(349, 249); got != want {
		t.Fatalf("transparentCenter = %v, want %v", got, want)
	}

	// A bezel with no transparent pixel falls back to the image centre.
	opaque := image.NewRGBA(image.Rect(0, 0, 20, 10))
	fillOpaque(opaque, image.Rect(0, 0, 0, 0))
	if got, want := transparentCenter(opaque), image.Pt(10, 5); got != want {
		t.Fatalf("opaque centre = %v, want %v", got, want)
	}
}

func TestEffectsBezelAvailability(t *testing.T) {
	tests := []struct {
		system    string
		panelW    int
		panelH    int
		internal  bool
		scaling   string
		wantBezel bool
	}{
		{"gba", 640, 480, true, "", true},         // offset art serves aspect
		{"gba", 640, 480, true, "native", true},   // and integer scaling
		{"gba", 640, 480, false, "", false},       // never on HDMI
		{"gba", 640, 480, false, "native", false}, // even with art for the mode
		{"gb", 640, 480, true, "native", true},    // gb_int art
		{"gb", 640, 480, true, "stretch", true},   // standard art
		{"ngp", 640, 480, true, "", true},         // no integer art...
		{"ngp", 640, 480, true, "native", false},  // ...so no bezel when integer-scaled
		{"sfc", 640, 480, true, "", false},        // system has no art
		{"gba", 1280, 720, true, "", false},       // bezels are 640x480 only
	}
	for _, tt := range tests {
		e := NewScreen(nil, tt.system, tt.panelW, tt.panelH, tt.internal)
		e.SetOption("scaling", tt.scaling)
		if got := e.HasBezel(); got != tt.wantBezel {
			t.Errorf("%s %dx%d scaling=%q: HasBezel = %v, want %v",
				tt.system, tt.panelW, tt.panelH, tt.scaling, got, tt.wantBezel)
		}
	}
}

func TestEffectsOptionsRows(t *testing.T) {
	keys := func(items []CoreOption) []string {
		out := make([]string, len(items))
		for i, it := range items {
			out[i] = it.Key
		}
		return out
	}
	equal := func(a, b []string) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}

	e := NewScreen(nil, "gba", 640, 480, true)
	if got, want := keys(e.Options()), []string{"scaling", "effect", "sharpness", "bezel"}; !equal(got, want) {
		t.Fatalf("aspect rows = %v, want %v", got, want)
	}
	e.SetOption("scaling", "native")
	if got, want := keys(e.Options()), []string{"scaling", "scale", "effect", "sharpness", "bezel"}; !equal(got, want) {
		t.Fatalf("native rows = %v, want %v", got, want)
	}
	e.SetOption("scaling", "stretch")
	if got, want := keys(e.Options()), []string{"scaling", "effect", "sharpness", "bezel"}; !equal(got, want) {
		t.Fatalf("stretch rows = %v, want %v", got, want)
	}

	// No artwork: the Bezel row is not offered at all.
	plain := NewScreen(nil, "sfc", 640, 480, true)
	for _, it := range plain.Options() {
		if it.Key == "bezel" {
			t.Fatal("Bezel row offered for a system without artwork")
		}
	}
}

func TestEffectsIntegerScale(t *testing.T) {
	e := &Screen{}
	// Game Boy 160x144 on a 640x480 panel: three whole multiples fit.
	if got := e.integerScale(160, 144, 640, 480); got != 3 {
		t.Fatalf("auto scale = %v, want 3", got)
	}
	e.cfg.Scale = 2
	if got := e.integerScale(160, 144, 640, 480); got != 2 {
		t.Fatalf("forced scale = %v, want 2", got)
	}
	// A forced factor that does not fit is clamped to the largest that does.
	e.cfg.Scale = 4
	if got := e.integerScale(160, 144, 640, 480); got != 3 {
		t.Fatalf("clamped scale = %v, want 3", got)
	}
	// Sources larger than the panel fall back to a fractional downscale.
	if got := e.integerScale(800, 600, 640, 480); got != 0.8 {
		t.Fatalf("downscale = %v, want 0.8", got)
	}
}

func TestNormalizeEffects(t *testing.T) {
	got := normalizeEffects(platform.EffectsConfig{Scaling: "fullscreen", Effect: "crt", Scale: 9})
	if got.Scaling != "" || got.Effect != "" || got.Scale != 4 {
		t.Fatalf("normalize = %+v, want zeroed scaling/effect and scale 4", got)
	}
	if got := normalizeEffects(platform.EffectsConfig{Scaling: "native", Effect: "grid", Scale: 2}); got.Scaling != "native" || got.Effect != "grid" || got.Scale != 2 {
		t.Fatalf("valid config was changed: %+v", got)
	}
}
