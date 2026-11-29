// ui.go holds the shared UI element library: theme, text drawing, input
// repeat and cursor helpers, and the row/panel/dots/image-fit widgets.
// menu.go, browser.go and the launch prompt compose these elements into
// layouts; no screen defines its own.
package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"os"
	"time"

	_ "image/jpeg"
	_ "image/png"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/ebitenutil"
	"github.com/hajimehoshi/ebiten/v2/vector"
)

// Theme palette shared by every screen.
var (
	colBg       = color.RGBA{16, 16, 20, 255}
	colSurface  = color.RGBA{28, 29, 36, 255}
	colSelected = color.RGBA{48, 72, 112, 255}
	colAccent   = color.RGBA{96, 180, 255, 255}
	colBorder   = color.RGBA{50, 52, 62, 255}
)

// The debug font renders 6px per ASCII character; textWidth is the one place
// that assumption lives.
const textCharW = 6

func textWidth(s string) int { return len(s) * textCharW }

// drawTextCentered draws s horizontally centered on centerX.
func drawTextCentered(screen *ebiten.Image, s string, centerX, y int) {
	ebitenutil.DebugPrintAt(screen, s, centerX-textWidth(s)/2, y)
}

// drawTextRight draws s with its right edge at rightX.
func drawTextRight(screen *ebiten.Image, s string, rightX, y int) {
	ebitenutil.DebugPrintAt(screen, s, rightX-textWidth(s), y)
}

// buttonRepeater edge-detects button presses and auto-repeats a held
// direction after 250ms, then every 60ms — the standard list-scroll feel.
type buttonRepeater struct {
	prevMask    uint32
	repeatDir   uint32
	repeatStart time.Time
	repeatLast  time.Time
	now         func() time.Time // nil: time.Now
}

// reset clears repeat state and seeds the mask so buttons already held don't
// register as newly pressed on the next poll.
func (r *buttonRepeater) reset(mask uint32) {
	r.prevMask = mask
	r.repeatDir = 0
}

// poll returns the pressed mask (edge-detected against the previous poll)
// with auto-repeat presses injected for the first held direction in dirs.
func (r *buttonRepeater) poll(mask uint32, dirs ...uint32) (pressed uint32) {
	pressed = mask & ^r.prevMask
	r.prevMask = mask

	nowFn := r.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	var dir uint32
	for _, b := range dirs {
		if mask&(1<<b) != 0 {
			dir = 1 << b
			break
		}
	}
	if dir == 0 {
		r.repeatDir = 0
		return pressed
	}
	if dir != r.repeatDir {
		r.repeatDir = dir
		r.repeatStart = now
		r.repeatLast = now
		return pressed
	}
	if now.Sub(r.repeatStart) >= 250*time.Millisecond && now.Sub(r.repeatLast) >= 60*time.Millisecond {
		r.repeatLast = now
		pressed |= dir
	}
	return pressed
}

// moveCursor advances cursor by the pressed up/down buttons, clamped to a
// list of count rows.
func moveCursor(cursor int, pressed uint32, count int) int {
	if pressed&(1<<DeviceIDJoypadUp) != 0 && cursor > 0 {
		cursor--
	}
	if pressed&(1<<DeviceIDJoypadDown) != 0 && cursor < count-1 {
		cursor++
	}
	return cursor
}

// scrollWindow returns the row window [start, start+maxRows) of a list
// viewH tall with rowH rows, keeping cursor visible.
func scrollWindow(cursor, viewH, rowH int) (start, maxRows int) {
	maxRows = max(1, viewH/rowH)
	start = max(0, cursor-maxRows+1)
	return start, maxRows
}

// drawRow draws one list row: padded fill, accent bar when selected, and
// left/right-aligned labels.
func drawRow(screen *ebiten.Image, w, y int, selected bool, left, right string) {
	const rowH = 34
	const padX = 16
	bg := colSurface
	if selected {
		bg = colSelected
	}
	vector.FillRect(screen, float32(padX), float32(y), float32(w-padX*2), rowH, bg, false)
	if selected {
		vector.FillRect(screen, float32(padX), float32(y), 4, rowH, colAccent, false)
	}
	ebitenutil.DebugPrintAt(screen, left, padX+12, y+10)
	if right != "" {
		drawTextRight(screen, right, w-padX-12, y+10)
	}
}

// drawPanel draws a filled panel with a border.
func drawPanel(screen *ebiten.Image, x, y, w, h int, borderW float32, bg, border color.RGBA) {
	vector.FillRect(screen, float32(x), float32(y), float32(w), float32(h), bg, false)
	vector.StrokeRect(screen, float32(x), float32(y), float32(w), float32(h), borderW, border, false)
}

// drawPageDots draws count 6px dots centered on centerX, 15px apart, with the
// active one highlighted.
func drawPageDots(screen *ebiten.Image, centerX, y, count, active int) {
	startX := centerX - count*15/2
	for i := range count {
		c := colBorder
		if i == active {
			c = colAccent
		}
		vector.FillRect(screen, float32(startX+i*15), float32(y), 6, 6, c, false)
	}
}

// fitRect returns the uniform scale and centered top-left offset that fit a
// srcW×srcH image inside an availW×availH box.
func fitRect(srcW, srcH, availW, availH int) (scale float64, x, y int) {
	scale = min(float64(availW)/float64(srcW), float64(availH)/float64(srcH))
	return scale, (availW - int(float64(srcW)*scale)) / 2, (availH - int(float64(srcH)*scale)) / 2
}

// drawImageFit draws img aspect-fit and centered inside the box at (x, y),
// with an accent border around the drawn area when borderW > 0.
func drawImageFit(screen *ebiten.Image, img *ebiten.Image, x, y, availW, availH int, filter ebiten.Filter, borderW float32) {
	b := img.Bounds()
	scale, ox, oy := fitRect(b.Dx(), b.Dy(), availW, availH)
	opts := &ebiten.DrawImageOptions{Filter: filter}
	opts.GeoM.Scale(scale, scale)
	opts.GeoM.Translate(float64(x+ox), float64(y+oy))
	screen.DrawImage(img, opts)
	if borderW > 0 {
		vector.StrokeRect(screen, float32(x+ox), float32(y+oy),
			float32(int(float64(b.Dx())*scale)), float32(int(float64(b.Dy())*scale)), borderW, colAccent, false)
	}
}

// decodeImageFile reads and decodes the image at path.
func decodeImageFile(path string) (image.Image, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return img, nil
}

// decodeFirstImage returns the first candidate path that reads and decodes,
// nil when none does.
func decodeFirstImage(paths []string) image.Image {
	for _, p := range paths {
		if img, err := decodeImageFile(p); err == nil {
			return img
		}
	}
	return nil
}

// drawFPSOverlay renders the debug FPS counter HUD.
func drawFPSOverlay(screen *ebiten.Image) {
	vector.FillRect(screen, 8, 6, 84, 18, color.RGBA{0, 0, 0, 180}, false)
	ebitenutil.DebugPrintAt(screen, fmt.Sprintf("FPS: %.1f", ebiten.ActualFPS()), 12, 8)
}
