package main

import (
	"testing"

	"github.com/hajimehoshi/ebiten/v2"
)

// TestSmoothShaderCompiles checks the embedded Kage source without a GPU.
func TestSmoothShaderCompiles(t *testing.T) {
	if _, err := ebiten.NewShader(smoothShaderSource); err != nil {
		t.Fatalf("sharp-shimmerless: %v", err)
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
