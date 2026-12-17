package main

import (
	"image"
	"image/color"
	"testing"
)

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
		e := NewEffects(nil, tt.system, tt.panelW, tt.panelH, tt.internal)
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

	e := NewEffects(nil, "gba", 640, 480, true)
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
	plain := NewEffects(nil, "sfc", 640, 480, true)
	for _, it := range plain.Options() {
		if it.Key == "bezel" {
			t.Fatal("Bezel row offered for a system without artwork")
		}
	}
}

func TestMenuEffectsPage(t *testing.T) {
	e := NewEffects(nil, "gba", 640, 480, true)
	m := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})
	m.SetEffects(e)
	m.Open(true, "Test")

	// Without a session bound, Effects must not enter the page.
	plain := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})
	plain.Open(true, "Test")
	plain.cur().cursor = 3 // Options
	plain.updateMain(1 << DeviceIDJoypadA)
	plain.cur().cursor = 3 // Effects
	if act := plain.updateOptions(1 << DeviceIDJoypadA); act != MenuResultNone || plain.page != menuPageOptions {
		t.Fatalf("expected to stay on Options without effects, page=%v act=%v", plain.page, act)
	}

	m.cur().cursor = 3 // Options
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuResultNone || m.page != menuPageOptions {
		t.Fatalf("expected Options page, page=%v act=%v", m.page, act)
	}
	m.cur().cursor = 3 // Effects
	if act := m.updateOptions(1 << DeviceIDJoypadA); act != MenuResultNone || m.page != menuPageEffects {
		t.Fatalf("expected Effects page, page=%v act=%v", m.page, act)
	}
	if len(m.fx.items) != 4 { // scaling, effect, sharpness, bezel
		t.Fatalf("expected 4 rows in Aspect, got %d", len(m.fx.items))
	}

	// Aspect -> Native adds the Scale Factor row.
	m.cur().cursor = 0
	m.updateEffects(1 << DeviceIDJoypadRight)
	if e.cfg.Scaling != "native" {
		t.Fatalf("scaling = %q, want native", e.cfg.Scaling)
	}
	if len(m.fx.items) != 5 {
		t.Fatalf("expected 5 rows in Native, got %d", len(m.fx.items))
	}

	// The Bezel row is last and enables the artwork for the session.
	m.cur().cursor = len(m.fx.items) - 1
	m.updateEffects(1 << DeviceIDJoypadRight)
	if !e.bezelOn() {
		t.Fatal("expected the bezel to be enabled")
	}
}

func TestEffectsIntegerScale(t *testing.T) {
	e := &Effects{}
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
	got := normalizeEffects(EffectsConfig{Scaling: "fullscreen", Effect: "crt", Scale: 9})
	if got.Scaling != "" || got.Effect != "" || got.Scale != 4 {
		t.Fatalf("normalize = %+v, want zeroed scaling/effect and scale 4", got)
	}
	if got := normalizeEffects(EffectsConfig{Scaling: "native", Effect: "grid", Scale: 2}); got.Scaling != "native" || got.Effect != "grid" || got.Scale != 2 {
		t.Fatalf("valid config was changed: %+v", got)
	}
}
