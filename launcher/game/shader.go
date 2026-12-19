package game

import (
	_ "embed"
	"fmt"
	"os"
	"sync"

	"github.com/hajimehoshi/ebiten/v2"
)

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

// filterShaderSet holds one compiled shader per filter mode. A mode whose
// shader did not compile keeps a nil entry and falls back to a plain draw.
type filterShaderSet struct {
	sharp  *ebiten.Shader
	soft   *ebiten.Shader
	smooth *ebiten.Shader
	crisp  *ebiten.Shader
}

var (
	filterShaderOnce sync.Once
	filterShaders    filterShaderSet
)

// filterShaderSetInstance compiles the filter shaders once.
func filterShaderSetInstance() filterShaderSet {
	filterShaderOnce.Do(func() {
		filterShaders.sharp = compileShader("nearest", sharpShaderSource)
		filterShaders.soft = compileShader("bilinear", softShaderSource)
		filterShaders.smooth = compileShader("sharp-shimmerless", smoothShaderSource)
		filterShaders.crisp = compileShader("crisp", crispShaderSource)
	})
	return filterShaders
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

// drawFiltered draws frame into the rect at (ox, oy) with size (fw, fh) through
// the shader for filter. It draws with the nearest or linear filter when that
// shader is not available, so a compile failure still shows a picture.
//
// flipY renders the picture upside down, which is how a GL readback's bottom-up
// rows reach the screen without anyone reversing them on the CPU.
func drawFiltered(screen, frame *ebiten.Image, fw, fh, ox, oy float64, filter string, flipY bool) {
	fb := frame.Bounds()
	cw, ch := float64(fb.Dx()), float64(fb.Dy())
	if cw <= 0 || ch <= 0 {
		return
	}
	sx, sy := fw/cw, fh/ch

	set := filterShaderSetInstance()
	sh := set.sharp
	var uniforms map[string]any
	switch filter {
	case "soft":
		sh = set.soft
	case "smooth":
		sh = set.smooth
		uniforms = map[string]any{"Scale": []float32{float32(sx), float32(sy)}}
	case "crisp":
		sh = set.crisp
		sb := screen.Bounds()
		n := crispFactor(cw, ch, float64(sb.Dx()), float64(sb.Dy()))
		if n < 2 {
			// The picture already fills the screen, so a whole-number step
			// adds nothing and a plain blend is the same result.
			sh = set.soft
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
		screen.DrawImage(frame, &ebiten.DrawImageOptions{Filter: f, GeoM: geom})
		return
	}

	opts := &ebiten.DrawRectShaderOptions{}
	opts.Images[0] = frame
	opts.Uniforms = uniforms
	opts.GeoM = geom
	screen.DrawRectShader(int(cw), int(ch), sh, opts)
}
