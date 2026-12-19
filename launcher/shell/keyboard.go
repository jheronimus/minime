// keyboard.go owns the on-screen keyboard: the QWERTY layers, the keycap
// badges and glyphs, and the 2D cursor over a text buffer. A Dialog hosts one
// as its text-entry field; the keyboard itself knows nothing about dialogs.
package shell

import (
	"image"
	"strings"
	"time"

	"github.com/jheronimus/minime/launcher/platform"

	"github.com/hajimehoshi/ebiten/v2"
)

// oskEvent tells the dialog what the keyboard did this poll.
type oskEvent uint8

const (
	oskNone   oskEvent = iota // typing happened; keep the prompt open
	oskSubmit                 // OK or Start: the dialog takes the text
	oskCancel                 // B: close the prompt
)

// oskInput is a dialog's text-entry field.
type oskInput struct {
	heading string
	hint    string // optional line above the entry field explaining the prompt
	initial string // prefilled text; OK without edits keeps it
	masked  bool   // hide typed characters (passwords)
	status  string // status message shown on entry
	submit  func(value string)
	kb      osk
}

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

// oskKeyBadges maps special keycap labels to their physical-button hints.
var oskKeyBadges = map[string]string{
	"SHF": "R2", "shf": "R2",
	"123": "L2", "abc": "L2",
	"SPC": "Y", "BS": "X", "OK": "START",
}

// oskKeyGlyphs maps modifier and action keycaps to the glyph drawn on them in
// place of their internal label.
var oskKeyGlyphs = map[string]IconName{
	"SHF": IconShift, "shf": IconShift,
	"123": IconSymbols, "abc": IconLetters,
	"BS": IconBackspace, "OK": IconCheck,
}

// Keycap grid metrics, shared by the keyboard and the dialogs that size it.
const (
	fieldHeight = 40
	oskKeyH     = 42
	oskKeyGap   = 8
)

// osk is the on-screen keyboard widget: a 3-layer QWERTY with a 2D cursor and
// a text buffer. The dialog owns what happens to submitted text.
type osk struct {
	buf    []rune
	layer  int // 0=lower, 1=upper, 2=symbols
	row    int
	col    int
	reveal bool      // password shown in plain text (SELECT toggle)
	lastAt time.Time // last typed rune, drives the masked reveal
}

// open starts a fresh entry prefilled with initial.
func (k *osk) open(initial string) {
	k.buf = []rune(initial)
	k.layer = 0
	k.row = 1
	k.col = 0
	k.reveal = false
}

// text returns the current buffer.
func (k *osk) text() string { return string(k.buf) }

// clamp keeps the row/col within the bounds of the current keyboard layer.
func (k *osk) clamp() {
	rows := oskLayers[k.layer]
	k.row = min(k.row, len(rows)-1)
	k.col = min(k.col, len(rows[k.row])-1)
}

// update processes one input poll.
func (k *osk) update(pressed uint32) oskEvent {
	// D-pad rolls over within the row and between rows.
	rows := oskLayers[k.layer]
	k.row = moveCursor(k.row, pressed, len(rows), platform.DeviceIDJoypadUp, platform.DeviceIDJoypadDown)
	k.col = moveCursor(k.col, pressed, len(rows[k.row]), platform.DeviceIDJoypadLeft, platform.DeviceIDJoypadRight)

	// Physical shortcuts advertised on the modifier/action keycaps.
	if pressed&(1<<platform.DeviceIDJoypadR2) != 0 {
		switch k.layer {
		case 0:
			k.layer = 1
		case 1:
			k.layer = 0
		}
	}
	if pressed&(1<<platform.DeviceIDJoypadL2) != 0 {
		if k.layer == 2 {
			k.layer = 0
		} else {
			k.layer = 2
		}
	}
	if pressed&(1<<platform.DeviceIDJoypadSelect) != 0 {
		k.reveal = !k.reveal
	}
	if pressed&(1<<platform.DeviceIDJoypadY) != 0 {
		k.buf = append(k.buf, ' ')
		k.lastAt = time.Now()
	}
	if pressed&(1<<platform.DeviceIDJoypadX) != 0 && len(k.buf) > 0 {
		k.buf = k.buf[:len(k.buf)-1]
	}
	k.clamp()

	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		return oskCancel
	}
	if pressed&(1<<platform.DeviceIDJoypadStart) != 0 {
		return oskSubmit
	}

	if pressed&(1<<platform.DeviceIDJoypadA) != 0 {
		key := oskLayers[k.layer][k.row][k.col]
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

// draw renders the input field and keycap grid inside r. A masked prompt hides
// characters, revealing only the last typed one for 700ms.
func (k *osk) draw(dst *ebiten.Image, r image.Rectangle, masked bool) {
	// Focused text field with accent border and blinking cursor.
	field := image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+fieldHeight)
	DrawSurface(dst, field, SurfaceOptions{Radius: radiusKeycap, Fill: theme.surface, Border: theme.accent, BorderW: 2})

	var input strings.Builder
	hidden := masked && !k.reveal
	showLast := time.Since(k.lastAt) < 700*time.Millisecond
	for i, ch := range k.buf {
		if !hidden || (showLast && i == len(k.buf)-1) {
			input.WriteRune(ch)
		} else {
			input.WriteByte('*')
		}
	}
	DrawText(dst, input.String(), float64(r.Min.X+14), float64(vcenterY(r.Min.Y, fieldHeight, textBody, weightRegular)),
		TextOptions{Size: textBody, Color: theme.text})

	if time.Now().UnixMilli()%800 < 400 {
		cx := r.Min.X + 14 + int(TextWidth(input.String(), textBody, weightRegular)) + 2
		DrawSurface(dst, image.Rect(cx, r.Min.Y+11, cx+2, r.Min.Y+fieldHeight-11),
			SurfaceOptions{Radius: RadiusPill, Fill: theme.accent})
	}

	// Masked prompts advertise SELECT as a show/hide toggle on the field.
	if masked {
		label := "Show"
		if k.reveal {
			label = "Hide"
		}
		badgeW := int(TextWidth("SELECT", textTiny, weightSemiBold)) + 16
		labelW := int(TextWidth(label, textSmall, weightRegular))
		bx := field.Max.X - 12 - labelW - 8 - badgeW
		drawKeyBadge(dst, bx, field.Min.Y+(fieldHeight-24)/2, "SELECT")
		DrawText(dst, label, float64(bx+badgeW+8), float64(vcenterY(field.Min.Y, fieldHeight, textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: theme.textMuted})
	}

	// Keycap grid.
	startY := r.Min.Y + fieldHeight + 14
	for rIdx, keys := range oskLayers[k.layer] {
		cols := len(keys)
		keyW := (r.Dx() - (cols-1)*oskKeyGap) / cols
		for cIdx, label := range keys {
			x := r.Min.X + cIdx*(keyW+oskKeyGap)
			y := startY + rIdx*(oskKeyH+oskKeyGap)
			pill := PillOptions{
				Label:    label,
				Icon:     oskKeyGlyphs[label],
				Bar:      label == "SPC",
				Corner:   oskKeyBadges[label],
				Selected: rIdx == k.row && cIdx == k.col,
				Radius:   radiusKeycap,
			}
			switch label {
			case "SHF", "shf", "123", "abc", "SPC", "BS", "OK":
				pill.Muted = true
			}
			drawPill(dst, image.Rect(x, y, x+keyW, y+oskKeyH), pill)
		}
	}
}
