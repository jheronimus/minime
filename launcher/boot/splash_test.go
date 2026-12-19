package boot

import (
	"image"
	"testing"

	"github.com/jheronimus/minime/launcher/shell"
)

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
	cpu.draw(dst, "me", 100, 100, shell.ActiveTheme().Text())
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
