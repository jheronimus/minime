// dialogs.go owns every modal in the shell: the focused Dialog window and the
// on-screen keyboard it hosts. A confirmation, the game resume prompt and the
// OTA flow are all one Dialog, so every modal navigates and draws the same way.
package shell

import (
	"image"
	"strings"
	"time"

	"github.com/jheronimus/minime/launcher/platform"

	"github.com/hajimehoshi/ebiten/v2"
)

// DialogEvent reports what one input poll did to an open dialog.
type DialogEvent uint8

const (
	DialogNone      DialogEvent = iota // no answer yet
	DialogMoved                        // the cursor moved between actions
	DialogConfirmed                    // the selected action was chosen
	DialogCancelled                    // B: the dialog was dismissed
)

// dialogAction marks a dialog whose answer implies a shell or page behaviour;
// afterDialog runs it. A plain confirmation leaves it zero.
type dialogAction uint8

const (
	dialogPlain     dialogAction = iota
	dialogTray                   // the disc picker: A inserts, anything else backs out
	dialogSaveScope              // the core-option save prompt: A applies, anything else drops
)

// Dialog is a focused modal window: a title, a body, a list of actions and the
// cursor over them. With a field attached it becomes a text-entry prompt and
// the on-screen keyboard takes over the body.
type Dialog struct {
	title   string
	body    string // the message above the actions
	actions []string
	sel     int // focused action
	action  dialogAction

	// onAnswer runs with the focused action index and the closing event once
	// the dialog closes.
	onAnswer func(choice int, ev DialogEvent)

	// field, when set, replaces the actions with interactive text entry.
	field *oskInput
}

// NewDialog builds a modal with the given actions.
func NewDialog(title, body string, actions ...string) *Dialog {
	return &Dialog{title: title, body: body, actions: actions}
}

// WithField makes the dialog a text-entry prompt instead of a question.
func (d *Dialog) WithField(f *oskInput) *Dialog {
	f.kb.open(f.initial)
	d.field = f
	return d
}

// Cursor returns the focused action.
func (d *Dialog) Cursor() int { return d.sel }

// Classify turns one input poll into a dialog answer: A and Start confirm,
// arrows move between actions and B dismisses. A dialog with a field routes the
// poll to its keyboard instead.
func (d *Dialog) Classify(pressed uint32) DialogEvent {
	if d.field != nil {
		switch d.field.kb.update(pressed) {
		case oskCancel:
			return DialogCancelled
		case oskSubmit:
			return DialogConfirmed
		}
		return DialogNone
	}
	if len(d.actions) == 0 {
		return DialogNone
	}
	prev := d.sel
	d.sel = moveCursor(d.sel, pressed, len(d.actions), platform.DeviceIDJoypadUp, platform.DeviceIDJoypadDown)
	d.sel = moveCursor(d.sel, pressed, len(d.actions), platform.DeviceIDJoypadLeft, platform.DeviceIDJoypadRight)
	switch {
	case pressed&(1<<platform.DeviceIDJoypadA|1<<platform.DeviceIDJoypadStart) != 0:
		return DialogConfirmed
	case d.sel != prev:
		return DialogMoved
	case pressed&(1<<platform.DeviceIDJoypadB) != 0:
		d.sel = len(d.actions) - 1
		return DialogCancelled
	}
	return DialogNone
}

// Typed returns the field's submitted text. An empty field keeps the prefilled
// value when there is one; ok is false when there is nothing to submit.
func (d *Dialog) Typed() (text string, ok bool) {
	if d.field == nil {
		return "", false
	}
	text = d.field.kb.text()
	if text == "" {
		text = d.field.initial
	}
	return text, text != ""
}

// Draw renders the dialog centered over the screen, after dimming it.
func (d *Dialog) Draw(dst *ebiten.Image) {
	dst.Fill(theme.scrim)
	if d.field != nil {
		d.drawEntry(dst)
		return
	}
	d.drawQuestion(dst)
}

// drawQuestion floats the modal: the title, the wrapped body and the stacked
// actions, the cursor's action filled.
func (d *Dialog) drawQuestion(dst *ebiten.Image) {
	const (
		panelW = 300
		rowH   = 40
		rowGap = 8
		inset  = 24
		lineH  = 20 // one line of body text, DrawText's LineSpacing
	)
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	innerW := float64(panelW - 2*inset)
	// Both the title and the body wrap to the panel, so a long game name or a
	// long question grows the box instead of running past its edge.
	var titleLines, bodyLines []string
	if d.title != "" {
		titleLines = TextLines(d.title, innerW, textTitle, weightSemiBold)
	}
	if d.body != "" {
		bodyLines = TextLines(d.body, innerW, textSmall, weightRegular)
	}
	titleH := len(titleLines) * lineH
	bodyH := len(bodyLines) * lineH
	if titleH > 0 && bodyH > 0 {
		bodyH += 4
	}

	rows := len(d.actions)
	rowsH := rows*rowH + max(0, rows-1)*rowGap
	boxH := inset + titleH + bodyH + 14 + rowsH + inset
	x, y := (w-panelW)/2, (h-boxH)/2
	drawPanel(dst, image.Rect(x, y, x+panelW, y+boxH))

	cy := y + inset
	for _, line := range titleLines {
		DrawText(dst, line, float64(x+panelW/2), float64(cy),
			TextOptions{Size: textTitle, Weight: weightSemiBold, Align: AlignCenter})
		cy += lineH
	}
	if len(bodyLines) > 0 {
		cy += 4
		for _, line := range bodyLines {
			DrawText(dst, line, float64(x+panelW/2), float64(cy),
				TextOptions{Size: textSmall, Color: theme.textMuted, Align: AlignCenter})
			cy += lineH
		}
	}
	cy += 14
	for i, action := range d.actions {
		ty := cy + i*(rowH+rowGap)
		drawRow(dst, image.Rect(x+inset, ty, x+panelW-inset, ty+rowH), row{name: action}, i == d.sel, rowStyle{centered: true, filled: true})
	}
}

// drawEntry renders the field modal: the heading, an optional hint line and
// the keyboard centered in a panel.
func (d *Dialog) drawEntry(dst *ebiten.Image) {
	const (
		panelW  = 560
		padding = 16
		inset   = 14
	)
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	f := d.field
	titleH := int(TextHeight("Ay", textBody, weightSemiBold))
	hintH := 0
	if f.hint != "" {
		hintH = int(TextHeight("Ay", textSmall, weightRegular)) + 6
	}
	boxH := inset + titleH + 8 + hintH + fieldHeight + inset + oskKeyGap + 4*oskKeyH + 3*oskKeyGap
	x, y := (w-panelW)/2, (h-boxH)/2
	drawPanel(dst, image.Rect(x, y, x+panelW, y+boxH))

	cx := x + panelW/2
	cy := y + inset
	DrawText(dst, f.heading, float64(cx), float64(cy), TextOptions{Size: textBody, Weight: weightSemiBold, Align: AlignCenter})
	cy += titleH + 8
	if f.hint != "" {
		DrawText(dst, f.hint, float64(cx), float64(cy), TextOptions{Size: textSmall, Color: theme.textMuted, Align: AlignCenter})
		cy += hintH
	}
	f.kb.draw(dst, image.Rect(x+padding, cy, x+panelW-padding, cy+fieldHeight), f.masked)
}

// --- The on-screen keyboard ---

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

// --- OTA flow ---

// Update represents both the installed build and an available release.
type Update struct {
	Board        string    `json:"board"`
	Release      string    `json:"release"`
	MinimeCommit string    `json:"minime_commit"`
	Timestamp    string    `json:"timestamp"`
	Available    bool      `json:"-"`
	DownloadURL  string    `json:"-"`
	AssetSize    int64     `json:"-"`
	UpdatedAt    time.Time `json:"-"`
}

// UpdateProgress reports ApplyUpdate state to UI callers.
type UpdateProgress struct {
	Phase   string // "download", "extract", "sync"
	Message string // display-ready status line
	Percent int    // 0-100 while known, -1 when indeterminate
}

// Updater is the slice of the OTA machinery the update page drives.
type Updater interface {
	Check(navigate func())
	Pending() *Update
	Apply(start func(), fail func(error), reboot func())
	Progress() UpdateProgress
}
