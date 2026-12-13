package main

import (
	_ "embed"
	"fmt"
	"os"
	"sync"

	"github.com/hajimehoshi/ebiten/v2"
)

// smoothShaderSource is the Kage port of zadpos' Sharp-Shimmerless shader.
//
//go:embed shaders/sharp-shimmerless.kage
var smoothShaderSource []byte

var (
	smoothShaderOnce sync.Once
	smoothShader     *ebiten.Shader
)

// smoothShaderInstance compiles the Smooth shader once. It returns nil when the
// shader does not compile, which makes the caller fall back to Sharp.
func smoothShaderInstance() *ebiten.Shader {
	smoothShaderOnce.Do(func() {
		sh, err := ebiten.NewShader(smoothShaderSource)
		if err != nil {
			fmt.Fprintf(os.Stderr, "shader: compile sharp-shimmerless: %v\n", err)
			return
		}
		smoothShader = sh
	})
	return smoothShader
}

// drawSmooth draws frame into the rect at (ox, oy) with size (fw, fh) through
// the Sharp-Shimmerless shader. It draws with nearest sampling when the shader
// is not available.
func drawSmooth(screen, frame *ebiten.Image, fw, fh, ox, oy float64) {
	fb := frame.Bounds()
	cw, ch := float64(fb.Dx()), float64(fb.Dy())
	if cw <= 0 || ch <= 0 {
		return
	}
	sx, sy := fw/cw, fh/ch
	sh := smoothShaderInstance()
	if sh == nil {
		opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterNearest}
		opts.GeoM.Scale(sx, sy)
		opts.GeoM.Translate(ox, oy)
		screen.DrawImage(frame, opts)
		return
	}
	opts := &ebiten.DrawRectShaderOptions{}
	opts.Images[0] = frame
	opts.Uniforms = map[string]any{"Scale": []float32{float32(sx), float32(sy)}}
	opts.GeoM.Scale(sx, sy)
	opts.GeoM.Translate(ox, oy)
	screen.DrawRectShader(int(cw), int(ch), sh, opts)
}
