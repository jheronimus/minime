// video_test.go covers the TV canvas geometry: the logical surface has to take
// the shape of the output so the launcher fills it without leaving bars.
package platform

import (
	"image"
	"testing"
)

func TestCanvasSizeFollowsOutputAspect(t *testing.T) {
	cases := []struct {
		name string
		out  image.Rectangle
		w, h int
	}{
		// 16:9 TV: the canvas is 16:9, so the scale is uniform and nothing is
		// left over beside it. 1280*480/720 is 853.3, rounded up to 854 so the
		// scaled edge cannot fall short of the output.
		{"720p tv", image.Rect(0, 0, 1280, 720), 854, 480},
		{"1080p tv", image.Rect(0, 0, 1920, 1080), 854, 480},
		{"4k tv", image.Rect(0, 0, 3840, 2160), 854, 480},
		// A 3:2 handheld keeps its own shape instead of being letterboxed.
		{"3:2 panel", image.Rect(0, 0, 720, 480), 720, 480},
		// The handheld panel is 4:3 and lands on the historical canvas.
		{"4:3 panel", image.Rect(0, 0, 640, 480), 640, 480},
		// A degenerate output must not produce a zero-sized image.
		{"unset", image.Rect(0, 0, 0, 0), DefaultWidth, DefaultHeight},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			w, h := canvasSize(tt.out)
			if w != tt.w || h != tt.h {
				t.Fatalf("canvasSize(%v) = %dx%d, want %dx%d", tt.out, w, h, tt.w, tt.h)
			}
		})
	}
}

// TestCanvasSizeNeverUndershoots checks the rounding direction: a canvas that
// rounds down is scaled up by a hair more than the output and leaves the last
// column showing the previous frame, which is exactly the residue this change
// removes.
func TestCanvasSizeNeverUndershoots(t *testing.T) {
	for w := 1; w <= 3000; w++ {
		cw, ch := canvasSize(image.Rect(0, 0, w, 720))
		scale := float64(720) / float64(ch)
		if got := float64(cw) * scale; got < float64(w) {
			t.Fatalf("output %dx720: canvas %dx%d covers only %.2f columns", w, cw, ch, got)
		}
	}
}
