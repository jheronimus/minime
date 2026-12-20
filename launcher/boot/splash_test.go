package boot

import (
	"image"
	"testing"

	"github.com/jheronimus/minime/launcher/shell"
)

func TestPreferredSplashMode(t *testing.T) {
	mode := func(w, h uint16, preferred bool) drmModeModeInfo {
		m := drmModeModeInfo{hdisplay: w, vdisplay: h}
		if preferred {
			m.typ = drmModeTypePreferred
		}
		return m
	}

	// A TV advertises 4K as preferred; the splash must not take it.

	tests := []struct {
		name  string
		modes []drmModeModeInfo
		want  [2]uint16
	}{
		{"tv prefers 4k", []drmModeModeInfo{mode(3840, 2160, true), mode(1920, 1080, false), mode(1280, 720, false), mode(640, 480, false)}, [2]uint16{1280, 720}},
		{"panel is already small", []drmModeModeInfo{mode(640, 480, true)}, [2]uint16{640, 480}},
		// A preferred mode inside the cap wins over a larger unreferenced one.
		{"preferred within cap", []drmModeModeInfo{mode(1920, 1080, false), mode(1280, 720, true)}, [2]uint16{1280, 720}},
		// Nothing fits: take the preferred mode rather than go dark.
		{"nothing fits", []drmModeModeInfo{mode(3840, 2160, false), mode(2560, 1440, true)}, [2]uint16{2560, 1440}},
		// No flag at all and nothing fits: the first mode is the fallback.
		{"no preferred flag", []drmModeModeInfo{mode(3840, 2160, false), mode(1920, 1080, false)}, [2]uint16{3840, 2160}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := preferredSplashMode(tt.modes)
			if [2]uint16{got.hdisplay, got.vdisplay} != tt.want {
				t.Fatalf("preferredSplashMode = %dx%d, want %dx%d", got.hdisplay, got.vdisplay, tt.want[0], tt.want[1])
			}
		})
	}
}

func TestCPUFontMatchesEbitenSplashMetrics(t *testing.T) {
	cpu, err := newCPUFont(shell.UIFontData(), 68, shell.WeightBold)
	if err != nil {
		t.Fatalf("newCPUFont: %v", err)
	}
	ebFace := shell.TextFace(68, shell.WeightBold)
	ebMetrics := ebFace.Metrics()

	if diff := cpu.ascent - ebMetrics.HAscent; diff < -0.5 || diff > 0.5 {
		t.Fatalf("ascent mismatch: cpu=%.2f ebiten=%.2f", cpu.ascent, ebMetrics.HAscent)
	}
	for _, s := range []string{"mi", "ni", "me", "m", "good", "bye", "by"} {
		cw := cpu.width(s)
		ew := shell.TextWidth(s, 68, shell.WeightBold)
		if diff := cw - ew; diff < -0.5 || diff > 0.5 {
			t.Fatalf("width(%q) mismatch: cpu=%.2f ebiten=%.2f", s, cw, ew)
		}
	}

	// Ensure CPU rasterization produces visible pixels for the bold logo.
	dst := image.NewRGBA(image.Rect(0, 0, 640, 480))
	cpu.draw(dst, "me", 100, 100, shell.Palette.Text)
	lit := 0
	for i := 3; i < len(dst.Pix); i += 4 {
		if dst.Pix[i] != 0 {
			lit++
		}
	}
	if lit == 0 {
		t.Fatal("cpu.draw produced no non-transparent pixels")
	}
}
