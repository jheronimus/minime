package game

import (
	"testing"

	"github.com/hajimehoshi/ebiten/v2"
)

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
