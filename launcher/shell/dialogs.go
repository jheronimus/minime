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

// Draw paints the whole modal in one call: the light canvas, the card and the
// dialog's own key hints. A host draws a Dialog instead of drawing a card and
// then remembering to lay a bar under it.
func (d *Dialog) Draw(dst *ebiten.Image) {
	dst.Fill(theme.bg)
	drawModalCard(dst, d.card())
	drawBottomBar(dst, 16, "", d.hints())
}

// hints is the footer the dialog advertises: a modal owns input while it is up,
// so the hints describe its own keys, never the host's.
func (d *Dialog) hints() []barItem {
	switch {
	case d.progress != nil:
		return nil // locked: no key does anything until it closes
	case d.field != nil:
		return []barItem{{Badge: "A", Text: "Type"}, {Badge: "B", Text: "Cancel"}}
	}
	return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Cancel"}}
}

// card describes the dialog's body for the shared modal chrome. The three
// kinds — question, text entry and locked progress — differ only in their
// body, so the panel, header and note stay one layout.
func (d *Dialog) card() modalCard {
	c := modalCard{title: d.title, panelW: 420}
	switch {
	case d.progress != nil:
		p := d.progress()
		c.subtitle = p.Message
		c.bodyH = progressBarH
		c.note = "Do not power off the device."
		if p.Phase == "reboot" {
			// The reboot is a message, not more work: no bar, no warning.
			c.bodyH, c.note = 0, ""
		}
		c.drawBody = d.drawProgress
	case d.field != nil:
		c.title = d.field.heading
		c.subtitle = d.field.hint
		c.panelW = 560
		c.bodyH = fieldHeight + 14 + 4*oskKeyH + 3*oskKeyGap
		c.drawBody = d.drawEntry
	default:
		c.subtitle = d.body
		c.bodyH = len(d.actions) * cardPitch
		c.drawBody = d.drawQuestion
	}
	return c
}

// drawProgress renders the install bar; an unknown percentage pulses so the
// window never looks frozen.
func (d *Dialog) drawProgress(dst *ebiten.Image, body image.Rectangle) {
	p := d.progress()
	frac := 0.3 + 0.15*math.Sin(float64(time.Now().UnixMilli()%1600)/1600*2*math.Pi)
	if p.Percent >= 0 {
		frac = float64(p.Percent) / 100
	}
	drawProgressBar(dst, image.Rect(body.Min.X, body.Min.Y, body.Max.X, body.Min.Y+progressBarH), max(0.02, frac))
}

// drawQuestion stacks the actions, the cursor's action filled.
func (d *Dialog) drawQuestion(dst *ebiten.Image, body image.Rectangle) {
	for i, action := range d.actions {
		ty := body.Min.Y + i*cardPitch
		drawRow(dst, image.Rect(body.Min.X, ty, body.Max.X, ty+cardRowH), row{name: action}, i == d.sel, rowStyle{filled: true})
	}
}

// drawEntry hosts the on-screen keyboard's text field.
func (d *Dialog) drawEntry(dst *ebiten.Image, body image.Rectangle) {
	d.field.kb.draw(dst, image.Rect(body.Min.X, body.Min.Y, body.Max.X, body.Min.Y+fieldHeight), d.field.masked)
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
