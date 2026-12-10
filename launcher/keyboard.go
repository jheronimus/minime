// keyboard.go owns the on-screen keyboard: QWERTY layers, keycap badges and
// glyphs, the 2D cursor, and the oskEvent interface its hosts consume. All
// drawing goes through the ui.go primitives.
package main

import (
	"image"
	"strings"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
)

// oskEvent tells the host what the keyboard did this poll.
type oskEvent uint8

const (
	oskNone   oskEvent = iota // typing happened; keep the prompt open
	oskSubmit                 // OK or Start: the host takes the text
	oskCancel                 // B: close the prompt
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

// oskKeyBadges maps special keycap labels to their physical-button hints.
var oskKeyBadges = map[string]string{
	"SHF": "R2", "shf": "R2",
	"123": "L2", "abc": "L2",
	"SPC": "Y", "BS": "X", "OK": "START",
}

// oskKeyGlyphs maps modifier and action keycaps to the Lucide glyph drawn on
// them in place of their internal label.
var oskKeyGlyphs = map[string]IconName{
	"SHF": IconShift, "shf": IconShift,
	"123": IconSymbols, "abc": IconLetters,
	"BS": IconBackspace, "OK": IconCheck,
}

// osk is the on-screen keyboard widget: a 3-layer QWERTY with a 2D cursor
// and a text buffer. The host owns what happens to submitted text.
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

	// D-pad rolls over within the row and between rows.
	rows := oskLayers[k.layer]
	k.row = moveCursor(k.row, pressed, len(rows), DeviceIDJoypadUp, DeviceIDJoypadDown)
	k.col = moveCursor(k.col, pressed, len(rows[k.row]), DeviceIDJoypadLeft, DeviceIDJoypadRight)

	// Physical shortcuts advertised on the modifier/action keycaps.
	if pressed&(1<<DeviceIDJoypadR2) != 0 {
		switch k.layer {
		case 0:
			k.layer = 1
		case 1:
			k.layer = 0
		}
	}
	if pressed&(1<<DeviceIDJoypadL2) != 0 {
		if k.layer == 2 {
			k.layer = 0
		} else {
			k.layer = 2
		}
	}
	if pressed&(1<<DeviceIDJoypadSelect) != 0 {
		k.reveal = !k.reveal
	}
	if pressed&(1<<DeviceIDJoypadY) != 0 {
		k.buf = append(k.buf, ' ')
		k.lastAt = time.Now()
	}
	if pressed&(1<<DeviceIDJoypadX) != 0 && len(k.buf) > 0 {
		k.buf = k.buf[:len(k.buf)-1]
	}
	k.clamp()

	if pressed&(1<<DeviceIDJoypadB) != 0 {
		return oskCancel
	}
	if pressed&(1<<DeviceIDJoypadStart) != 0 {
		return oskSubmit
	}

	if pressed&(1<<DeviceIDJoypadA) != 0 {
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

// draw renders the input field and keycap grid inside r — the content rect of
// the keyboard's modal card. masked prompts hide characters, revealing only
// the last typed one for 700ms.
func (k *osk) draw(screen *ebiten.Image, r image.Rectangle, masked bool) {
	const (
		fieldH = 40
		keyH   = 42
		keyGap = 8
	)

	// Focused text field with accent border and blinking cursor.
	field := image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+fieldH)
	drawSurface(screen, field, SurfaceOptions{Radius: radiusKeycap, Fill: theme.surface, Border: theme.accent, BorderW: 2})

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
	drawText(screen, input.String(), float64(r.Min.X+14), float64(vcenterY(r.Min.Y, fieldH, textBody, weightRegular)),
		TextOptions{Size: textBody, Color: theme.text})

	if time.Now().UnixMilli()%800 < 400 {
		cx := r.Min.X + 14 + int(textWidth(input.String(), textBody, weightRegular)) + 2
		drawSurface(screen, image.Rect(cx, r.Min.Y+11, cx+2, r.Min.Y+fieldH-11),
			SurfaceOptions{Radius: radiusPill, Fill: theme.accent})
	}

	// Masked prompts advertise SELECT as a show/hide toggle on the field.
	if masked {
		label := "Show"
		if k.reveal {
			label = "Hide"
		}
		badgeW := int(textWidth("SELECT", textTiny, weightSemiBold)) + 16
		labelW := int(textWidth(label, textSmall, weightRegular))
		bx := field.Max.X - 12 - labelW - 8 - badgeW
		drawKeyBadge(screen, bx, field.Min.Y+(fieldH-24)/2, "SELECT", false)
		drawText(screen, label, float64(bx+badgeW+8), float64(vcenterY(field.Min.Y, fieldH, textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: theme.textMuted})
	}

	// Keycap grid.
	rows := oskLayers[k.layer]
	startY := r.Min.Y + fieldH + 14
	for rIdx, row := range rows {
		cols := len(row)
		keyW := (r.Dx() - (cols-1)*keyGap) / cols
		for cIdx, label := range row {
			x := r.Min.X + cIdx*(keyW+keyGap)
			y := startY + rIdx*(keyH+keyGap)
			keyRect := image.Rect(x, y, x+keyW, y+keyH)
			selected := rIdx == k.row && cIdx == k.col
			fill := theme.surface
			switch label {
			case "SHF", "shf", "123", "abc", "SPC", "BS", "OK":
				fill = theme.surfaceMuted
			}
			if selected {
				fill = theme.accent
			}
			drawSurface(screen, keyRect, SurfaceOptions{Radius: radiusKeycap, Fill: fill})
			labelColor := theme.text
			badgeColor := theme.textMuted
			if selected {
				labelColor = theme.onAccent
				badgeColor = theme.onAccent
			}
			switch {
			case label == "SPC":
				bar := image.Rect(x+keyW/2-16, y+keyH/2-3, x+keyW/2+16, y+keyH/2+3)
				drawSurface(screen, bar, SurfaceOptions{Radius: 3, Fill: labelColor})
			case oskKeyGlyphs[label] != "":
				const glyphSize = 24
				drawIcon(screen, oskKeyGlyphs[label], image.Rect(
					x+(keyW-glyphSize)/2, y+(keyH-glyphSize)/2,
					x+(keyW+glyphSize)/2, y+(keyH+glyphSize)/2), IconOptions{Color: labelColor})
			default:
				drawText(screen, label, float64(x+keyW/2), float64(vcenterY(y, keyH, textBody, weightRegular)),
					TextOptions{Size: textBody, Color: labelColor, Align: alignCenter})
			}
			if b := oskKeyBadges[label]; b != "" {
				drawText(screen, b, float64(x+keyW-7), float64(y+5),
					TextOptions{Size: 9, Weight: weightSemiBold, Color: badgeColor, Align: alignRight})
			}
		}
	}
}
