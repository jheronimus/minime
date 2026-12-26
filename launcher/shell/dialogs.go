// dialogs.go owns every modal in the shell: the focused Dialog window and the
// on-screen keyboard it hosts. A confirmation, the game resume prompt and the
// OTA flow are all one Dialog, so every modal navigates and draws the same way.
package shell

import (
	"image"
	"math"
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
// the update handler runs it. A plain confirmation leaves it zero.
type dialogAction uint8

const (
	dialogTray      dialogAction = iota + 1 // the disc picker: A inserts, anything else backs out
	dialogSaveScope                         // the core-option save prompt: A applies, anything else drops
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

	// progress, when set, replaces the body and actions with a live progress
	// bar. The window is locked: no input reaches it until it closes.
	progress func() UpdateProgress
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

// WithProgress makes the dialog a locked progress window fed by p.
func (d *Dialog) WithProgress(p func() UpdateProgress) *Dialog {
	d.progress = p
	return d
}

// Cursor returns the focused action.
func (d *Dialog) Cursor() int { return d.sel }

// offline reports whether a task that needs the internet is blocked by the
// Wi-Fi radio. A missing or unavailable backend counts as online, so the
// request itself reports the failure, matching the scraper's own gate.
func offline(wifi platform.WiFiBackend) bool {
	if wifi == nil {
		return false
	}
	st := wifi.State()
	return st.Available && st.ConnectedSSID == ""
}

// setupDialog builds the shared two-button prompt for an action blocked by a
// missing precondition: Set up runs setup, while Ignore or B closes it.
func setupDialog(title, body string, setup func()) *Dialog {
	d := NewDialog(title, body, "Set up", "Ignore")
	d.onAnswer = func(choice int, ev DialogEvent) {
		if ev == DialogConfirmed && choice == 0 && setup != nil {
			setup()
		}
	}
	return d
}

// playDialogEvent plays the interface cue for ev and reports whether the
// dialog finished; a moved cursor or an idle poll keeps it open.
func playDialogEvent(sfx *SoundEffects, ev DialogEvent) bool {
	switch ev {
	case DialogMoved:
		sfx.PlayNav()
		return false
	case DialogConfirmed:
		sfx.PlayEnter()
	case DialogCancelled:
		sfx.PlayBack()
	default:
		return false
	}
	return true
}

// Classify turns one input poll into a dialog answer: A and Start confirm,
// arrows move between actions and B dismisses. A dialog with a field routes the
// poll to its keyboard instead.
func (d *Dialog) Classify(pressed uint32) DialogEvent {
	if d.progress != nil {
		return DialogNone
	}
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
	switch {
	case d.progress != nil:
		d.drawProgress(dst)
	case d.field != nil:
		d.drawEntry(dst)
	default:
		d.drawQuestion(dst)
	}
}

// drawProgress renders the install window: the wrapping status line, one bar
// for the whole job and the power-off warning. The reboot phase is a message,
// not more work, so it drops the bar.
func (d *Dialog) drawProgress(dst *ebiten.Image) {
	const (
		panelW = 420
		inset  = 24
		lineH  = 20
		barH   = 16
	)
	p := d.progress()
	msg := TextLines(p.Message, float64(panelW-2*inset), textBody, weightSemiBold)
	boxH := inset + len(msg)*lineH + inset
	if p.Phase != "reboot" {
		boxH += 14 + barH + 10 + lineH
	}
	w, h := DesignSize(dst.Bounds().Dx(), dst.Bounds().Dy())
	x, y := (w-panelW)/2, (h-boxH)/2
	drawPanel(dst, image.Rect(x, y, x+panelW, y+boxH))

	cx, cy := x+panelW/2, y+inset
	for _, line := range msg {
		DrawText(dst, line, float64(cx), float64(cy),
			TextOptions{Size: textBody, Weight: weightSemiBold, Align: AlignCenter})
		cy += lineH
	}
	if p.Phase == "reboot" {
		return
	}
	cy += 14
	// An unknown percentage pulses so the window never looks frozen.
	frac := 0.3 + 0.15*math.Sin(float64(time.Now().UnixMilli()%1600)/1600*2*math.Pi)
	if p.Percent >= 0 {
		frac = float64(p.Percent) / 100
	}
	drawProgressBar(dst, image.Rect(x+inset, cy, x+panelW-inset, cy+barH), max(0.02, frac))
	DrawText(dst, "Do not power off the device.", float64(cx), float64(cy+barH+10),
		TextOptions{Size: textSmall, Color: theme.textMuted, Align: AlignCenter})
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
	w, h := DesignSize(dst.Bounds().Dx(), dst.Bounds().Dy())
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
	w, h := DesignSize(dst.Bounds().Dx(), dst.Bounds().Dy())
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
