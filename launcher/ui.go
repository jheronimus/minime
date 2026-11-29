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
	"strings"
	"time"

	_ "image/jpeg"
	_ "image/png"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/ebitenutil"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
	"github.com/hajimehoshi/ebiten/v2/vector"
)

// Default window size used when the display cannot be probed (desktop,
// simulator) and no game session overrides the layout.
const (
	defaultWidth  = 640
	defaultHeight = 480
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

// --- OSD ---

// osdVisibleFor is how long the indicator stays up after the last update.
const osdVisibleFor = 1500 * time.Millisecond

// osd is the transient on-screen indicator for hardware controls (volume,
// brightness): a label and a level bar over the current screen, hidden
// osdVisibleFor after the last show. The zero value is ready to use and
// renders nothing.
type osd struct {
	label string
	value int
	max   int
	until time.Time
	now   func() time.Time // nil: time.Now
}

// show (re)displays the indicator for a control at value/max.
func (o *osd) show(label string, value, max int) {
	o.label, o.value, o.max = label, value, max
	o.until = o.currentTime().Add(osdVisibleFor)
}

func (o *osd) currentTime() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// visible reports whether the indicator should currently be on screen.
func (o *osd) visible() bool {
	return o.currentTime().Before(o.until)
}

// draw renders the indicator while visible; call it last so it overlays
// whatever screen is up.
func (o *osd) draw(screen *ebiten.Image) {
	if !o.visible() {
		return
	}
	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	panelW := min(320, w-40)
	const panelH = 48
	x := (w - panelW) / 2
	y := h - panelH - 36

	drawPanel(screen, x, y, panelW, panelH, 1, colSurface, colBorder)
	drawTextCentered(screen, o.label, w/2, y+8)

	const (
		barH   = 12
		barPad = 12
		barY   = 28
	)
	barW := panelW - barPad*2
	vector.FillRect(screen, float32(x+barPad), float32(y+barY), float32(barW), barH, colBorder, false)
	frac := 0.0
	if o.max > 0 {
		frac = max(0, min(1, float64(o.value)/float64(o.max)))
	}
	if fillW := int(float64(barW) * frac); fillW > 0 {
		vector.FillRect(screen, float32(x+barPad), float32(y+barY), float32(fillW), barH, colAccent, false)
	}
}

// --- On-screen keyboard ---

// oskEvent tells the host what the keyboard did this poll.
type oskEvent uint8

const (
	oskNone   oskEvent = iota // typing happened; keep the prompt open
	oskSubmit                 // OK or Start: the host takes the text
	oskCancel                 // X, or backspace on empty text: close the prompt
)

// oskLayers covers all 95 printable ASCII chars (0x20..0x7E) in three layers.
var oskLayers = [3][][]string{
	// Layer 0: lowercase QWERTY
	{
		{"1", "2", "3", "4", "5", "6", "7", "8", "9", "0"},
		{"q", "w", "e", "r", "t", "y", "u", "i", "o", "p"},
		{"a", "s", "d", "f", "g", "h", "j", "k", "l", "BS"},
		{"SHF", "z", "x", "c", "v", "b", "n", "m", "123", "SPC", "OK"},
	},
	// Layer 1: uppercase QWERTY
	{
		{"1", "2", "3", "4", "5", "6", "7", "8", "9", "0"},
		{"Q", "W", "E", "R", "T", "Y", "U", "I", "O", "P"},
		{"A", "S", "D", "F", "G", "H", "J", "K", "L", "BS"},
		{"shf", "Z", "X", "C", "V", "B", "N", "M", "123", "SPC", "OK"},
	},
	// Layer 2: symbols (covers all remaining printable ASCII symbols)
	{
		{"!", "@", "#", "$", "%", "^", "&", "*", "(", ")"},
		{"-", "_", "=", "+", "[", "]", "{", "}", "\\", "|"},
		{";", ":", "'", "\"", ",", ".", "<", ">", "/", "?"},
		{"`", "~", "abc", "SPC", "BS", "OK"},
	},
}

// osk is the on-screen keyboard widget: a 3-layer QWERTY with a 2D cursor
// and a text buffer. The host owns what happens to submitted text.
type osk struct {
	buf    []rune
	layer  int // 0=lower, 1=upper, 2=symbols
	row    int
	col    int
	lastAt time.Time // last typed rune, drives the masked reveal
}

// open starts a fresh entry prefilled with initial.
func (k *osk) open(initial string) {
	k.buf = []rune(initial)
	k.layer = 0
	k.row = 1
	k.col = 0
}

// text returns the current buffer.
func (k *osk) text() string { return string(k.buf) }

// clamp keeps the row/col within the bounds of the current keyboard layer.
func (k *osk) clamp() {
	rows := oskLayers[k.layer]
	k.row = min(k.row, len(rows)-1)
	k.col = min(k.col, len(rows[k.row])-1)
}

// update processes one input poll, including desktop physical-keyboard input.
func (k *osk) update(pressed uint32) oskEvent {
	for _, r := range ebiten.AppendInputChars(nil) {
		if r >= 0x20 && r <= 0x7E {
			k.buf = append(k.buf, r)
			k.lastAt = time.Now()
		}
	}
	if inpututil.IsKeyJustPressed(ebiten.KeyBackspace) && len(k.buf) > 0 {
		k.buf = k.buf[:len(k.buf)-1]
	}

	rows := oskLayers[k.layer]
	if pressed&(1<<DeviceIDJoypadUp) != 0 && k.row > 0 {
		k.row--
	}
	if pressed&(1<<DeviceIDJoypadDown) != 0 && k.row < len(rows)-1 {
		k.row++
	}
	if pressed&(1<<DeviceIDJoypadLeft) != 0 && k.col > 0 {
		k.col--
	}
	if pressed&(1<<DeviceIDJoypadRight) != 0 && k.col < len(rows[k.row])-1 {
		k.col++
	}

	if pressed&(1<<DeviceIDJoypadY) != 0 {
		k.layer = (k.layer + 1) % len(oskLayers)
	}
	k.clamp()

	if pressed&(1<<DeviceIDJoypadX) != 0 {
		return oskCancel
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		if len(k.buf) > 0 {
			k.buf = k.buf[:len(k.buf)-1]
			return oskNone
		}
		return oskCancel
	}
	if pressed&(1<<DeviceIDJoypadStart) != 0 {
		return oskSubmit
	}

	if pressed&(1<<DeviceIDJoypadA) != 0 {
		key := rows[k.row][k.col]
		switch key {
		case "BS":
			if len(k.buf) > 0 {
				k.buf = k.buf[:len(k.buf)-1]
			}
		case "SPC":
			k.buf = append(k.buf, ' ')
			k.lastAt = time.Now()
		case "SHF":
			k.layer = 1
		case "shf", "abc":
			k.layer = 0
		case "123":
			k.layer = 2
		case "OK":
			return oskSubmit
		default:
			for _, r := range key {
				k.buf = append(k.buf, r)
				k.lastAt = time.Now()
			}
		}
		k.clamp()
	}
	return oskNone
}

// draw renders the input box and key grid. masked prompts hide characters,
// revealing only the last typed one for 700ms.
func (k *osk) draw(screen *ebiten.Image, w int, masked bool) {
	drawPanel(screen, 20, 56, w-40, 34, 1, colSurface, colBorder)

	var input strings.Builder
	showLast := time.Since(k.lastAt) < 700*time.Millisecond
	for i, r := range k.buf {
		if !masked || (showLast && i == len(k.buf)-1) {
			input.WriteRune(r)
		} else {
			input.WriteByte('*')
		}
	}
	input.WriteByte('_')
	ebitenutil.DebugPrintAt(screen, input.String(), 30, 66)

	rows := oskLayers[k.layer]
	const (
		startY = 106
		rowH   = 42
	)
	for rIdx, row := range rows {
		cols := len(row)
		keyW := (w - 40 - (cols-1)*6) / cols
		for cIdx, label := range row {
			x := 20 + cIdx*(keyW+6)
			y := startY + rIdx*(rowH+6)
			bg := colSurface
			selected := rIdx == k.row && cIdx == k.col
			if selected {
				bg = colSelected
			}
			vector.FillRect(screen, float32(x), float32(y), float32(keyW), float32(rowH), bg, false)
			if selected {
				vector.StrokeRect(screen, float32(x), float32(y), float32(keyW), float32(rowH), 2, colAccent, false)
			}
			drawTextCentered(screen, label, x+keyW/2, y+13)
		}
	}
}
