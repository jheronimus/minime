// widgets.go is the widget layer: the interactive elements every screen
// composes — List (row pages), Grid (media/key grids), Pill (chips), Bar
// (item strips), Dialog (modals) and osk (on-screen keyboard). Widgets own
// cursor, scroll window and input classification; screens own the domain
// data and what each event means. kit.go holds the rendering primitives
// widgets are built from.
package main

import (
	"fmt"
	"image"
	"math"
	"strings"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/vector"
)

// --- Pill ---

// PillOptions styles one chip: a key-hint badge, an on-art tag or a keycap.
// Badge selects the 24px hint metrics and palette; everything else is a
// keycap sized by the caller's rect.
type PillOptions struct {
	Label    string   // centered text
	Icon     IconName // centered glyph (takes precedence over Label)
	Bar      bool     // centered bar glyph instead of Label (the space bar)
	Corner   string   // tiny top-right key hint (OSK physical buttons)
	Compact  bool     // small metrics: tiny semibold label, 16px glyph
	Muted    bool     // surfaceMuted fill (modifier/action keys)
	Selected bool     // accent fill with onAccent content (cursor/pressed)
	Badge    bool     // 24px hint-badge chip
	OnScrim  bool     // badge palette for the menu backdrop
	Radius   float32  // 0 → kind default (radiusPill for badges, radiusKeycap else)
}

// drawPill renders one chip into r.
func drawPill(dst *ebiten.Image, r image.Rectangle, o PillOptions) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}

	fill, glyph := theme.surface, theme.text
	switch {
	case o.Badge && o.OnScrim:
		fill, glyph = theme.menuText, theme.bg
	case o.Badge:
		fill, glyph = theme.text, theme.onAccent
	case o.Selected:
		fill, glyph = theme.accent, theme.onAccent
	case o.Muted:
		fill = theme.surfaceMuted
	}
	radius := o.Radius
	if radius == 0 {
		radius = radiusKeycap
		if o.Badge {
			radius = radiusPill
		}
	}
	drawSurface(dst, r, SurfaceOptions{Radius: radius, Fill: fill})

	cx := (r.Min.X + r.Max.X) / 2
	cy := (r.Min.Y + r.Max.Y) / 2

	switch {
	case o.Bar:
		bw := min(32, r.Dx()-12)
		bar := image.Rect(cx-bw/2, cy-3, cx+bw/2, cy+3)
		drawSurface(dst, bar, SurfaceOptions{Radius: 3, Fill: glyph})
	case o.Icon != "":
		size := 24
		if o.Badge {
			size = 10
		} else if o.Compact {
			size = 16
		}
		drawIcon(dst, o.Icon, image.Rect(cx-size/2, cy-size/2, cx+size/2, cy+size/2), IconOptions{Color: glyph})
	case o.Label == "◀▶" && o.Badge:
		drawIcon(dst, IconChevronLeft, image.Rect(r.Min.X+6, r.Min.Y+7, r.Min.X+16, r.Min.Y+17), IconOptions{Color: glyph})
		drawIcon(dst, IconChevronRight, image.Rect(r.Min.X+20, r.Min.Y+7, r.Min.X+30, r.Min.Y+17), IconOptions{Color: glyph})
	case o.Label != "":
		size, weight := textBody, float64(weightRegular)
		if o.Badge || o.Compact {
			size, weight = textTiny, weightSemiBold
		}
		drawText(dst, o.Label, float64(cx), float64(vcenterY(r.Min.Y, r.Dy(), size, weight)),
			TextOptions{Size: size, Weight: weight, Color: glyph, Align: alignCenter})
	}

	if o.Corner != "" {
		cornerColor := theme.textMuted
		if o.Selected {
			cornerColor = theme.onAccent
		}
		drawText(dst, o.Corner, float64(r.Max.X-7), float64(r.Min.Y+5),
			TextOptions{Size: 9, Weight: weightSemiBold, Color: cornerColor, Align: alignRight})
	}
}

// keyBadgeWidth returns the width a hint badge needs for its text.
func keyBadgeWidth(badge string) int {
	const badgeH = 24
	if badge == "◀▶" {
		return 36
	}
	if len(badge) > 1 {
		return int(textWidth(badge, textTiny, weightSemiBold)) + 16
	}
	return badgeH
}

// drawKeyBadge draws one button badge and returns its width — circle for
// single letters, pill for words, chevron pair for "◀▶".
func drawKeyBadge(dst *ebiten.Image, x, y int, badge string, onScrim bool) int {
	const badgeH = 24
	w := keyBadgeWidth(badge)
	drawPill(dst, image.Rect(x, y, x+w, y+badgeH), PillOptions{Label: badge, Badge: true, OnScrim: onScrim})
	return w
}

// --- Bar ---

// barItem is one cell of a uiBar: a key-hint badge with optional label, a
// bare icon, or plain text. Primary lifts text to the foreground color —
// the status tray's clock uses it; everything else stays muted.
type barItem struct {
	Badge    string   // key-hint chip ("A", "◀▶", "MENU")
	Text     string   // label beside the badge, or standalone text
	Icon     IconName // bare glyph (status tray)
	IconSize int      // 0 → bar's icon size
	Primary  bool     // text in theme.text instead of the muted tone
}

// uiBar is a horizontal strip of barItems — the key-hint row and the status
// tray share the shape. It is stateless: the host rebuilds items each frame.
type uiBar struct {
	items    []barItem
	onScrim  bool // menu-backdrop palette
	band     int  // row height items center in; 0 → 24
	iconSize int  // default icon edge; 0 → 18
	gap      int  // gap between items; 0 → 10
}

func (b uiBar) metrics() (band, iconSize, gap int) {
	band, iconSize, gap = b.band, b.iconSize, b.gap
	if band == 0 {
		band = 24
	}
	if iconSize == 0 {
		iconSize = 18
	}
	if gap == 0 {
		gap = 10
	}
	return band, iconSize, gap
}

// contentWidth is the item's own width, excluding the inter-item gap.
func (b uiBar) contentWidth(it barItem) int {
	_, iconSize, _ := b.metrics()
	switch {
	case it.Badge != "":
		w := keyBadgeWidth(it.Badge) + 8
		if it.Text != "" {
			w += int(textWidth(it.Text, textSmall, weightRegular))
		}
		return w
	case it.Icon != "":
		if it.IconSize != 0 {
			return it.IconSize
		}
		return iconSize
	default:
		return int(textWidth(it.Text, textSmall, weightRegular))
	}
}

// width measures the strip including gaps between items.
func (b uiBar) width() int {
	_, _, gap := b.metrics()
	w := 0
	for i, it := range b.items {
		w += b.contentWidth(it)
		if i > 0 {
			w += gap
		}
	}
	return w
}

// draw renders the strip left-to-right starting at x.
func (b uiBar) draw(dst *ebiten.Image, x, y int) {
	for i, it := range b.items {
		if i > 0 {
			_, _, gap := b.metrics()
			x += gap
		}
		x += b.drawItem(dst, x, y, it)
	}
}

// drawRight renders the strip right-aligned, ending at right.
func (b uiBar) drawRight(dst *ebiten.Image, right, y int) {
	b.draw(dst, right-b.width(), y)
}

// drawItem renders one cell at x and returns its content width.
func (b uiBar) drawItem(dst *ebiten.Image, x, y int, it barItem) int {
	band, iconSize, _ := b.metrics()

	fg := theme.text
	muted := theme.textMuted
	if b.onScrim {
		fg, muted = theme.menuText, theme.menuTextMuted
	}
	textColor := muted
	if it.Primary {
		textColor = fg
	}

	switch {
	case it.Badge != "":
		bw := drawKeyBadge(dst, x, y+(band-24)/2, it.Badge, b.onScrim)
		x += bw + 8
		w := bw + 8
		if it.Text != "" {
			tw := int(textWidth(it.Text, textSmall, weightRegular))
			drawText(dst, it.Text, float64(x), float64(vcenterY(y, band, textSmall, weightRegular)),
				TextOptions{Size: textSmall, Color: textColor})
			w += tw
		}
		return w
	case it.Icon != "":
		size := it.IconSize
		if size == 0 {
			size = iconSize
		}
		drawIcon(dst, it.Icon, image.Rect(x, y, x+size, y+band), IconOptions{Color: fg})
		return size
	default:
		tw := int(textWidth(it.Text, textSmall, weightRegular))
		drawText(dst, it.Text, float64(x), float64(vcenterY(y, band, textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: textColor})
		return tw
	}
}

// --- Chrome ---

// StatusBar is the top-right system indicator row of the launcher (mockup 01).
type StatusBar struct {
	WiFi      bool
	Bluetooth bool
	Battery   int // percent; negative hides
	Charging  bool
	Time      string
	OnScrim   bool // drawn over the menu backdrop: use its foreground colors
}

// drawStatusBar draws the indicators right-aligned along the top edge, time rightmost.
func drawStatusBar(dst *ebiten.Image, w int, s StatusBar) {
	const (
		margin = 16
		// Tray icons hang lower so their centers line up with the menu title;
		// keeping the offset global stops them jumping between views.
		trayY = 22
		band  = 26
		igap  = 10
	)
	var items []barItem
	if s.WiFi {
		items = append(items, barItem{Icon: IconWifi})
	}
	if s.Bluetooth {
		items = append(items, barItem{Icon: IconBluetooth})
	}
	if s.Battery >= 0 {
		items = append(items,
			barItem{Icon: batteryIcon(s.Battery, s.Charging), IconSize: 22},
			barItem{Text: fmt.Sprintf("%d%%", s.Battery)})
	}
	if s.Time != "" {
		items = append(items, barItem{Text: s.Time, Primary: true})
	}
	uiBar{items: items, onScrim: s.OnScrim, band: band, iconSize: 18, gap: igap}.drawRight(dst, w-margin, trayY)
}

// drawKeyHints draws the hint row starting at (x, y). onScrim switches both
// labels and badges to the full-screen menu's palette foreground.
func drawKeyHints(dst *ebiten.Image, x, y int, hints []barItem, onScrim bool) {
	uiBar{items: hints, onScrim: onScrim, band: 24, gap: 18}.draw(dst, x, y)
}

// keyCapArrows maps the d-pad labels to icons. The bundled font has no arrow
// glyphs, so the tester draws these instead of text.
var keyCapArrows = map[string]IconName{
	"▲": IconShift,
	"▼": IconArrowDown,
	"◀": IconArrowLeft,
	"▶": IconArrowRight,
}

// keyCapWidth returns the keycap width needed for a label, using a fixed slot for the icon-only d-pad caps.
func keyCapWidth(label string) int {
	if _, ok := keyCapArrows[label]; ok {
		return 38
	}
	return max(38, int(textWidth(label, textTiny, weightSemiBold))+18)
}

// drawKeyCap draws one Key Tester keycap, filled in accent while pressed.
func drawKeyCap(dst *ebiten.Image, r image.Rectangle, label string, pressed bool) {
	drawPill(dst, r, PillOptions{
		Label:    label,
		Icon:     keyCapArrows[label],
		Muted:    true,
		Selected: pressed,
		Compact:  true,
		Radius:   radiusThumb,
	})
}

// drawPageDots draws count round dots centered on centerX with the active one in accent. onScrim switches the idle dots to the menu's light foreground.
func drawPageDots(dst *ebiten.Image, centerX, y, count, active int, onScrim bool) {
	const dot = 5
	gap := 15
	if count > 16 {
		gap = 11
	}
	idle := theme.border
	if onScrim {
		idle = theme.menuTextMuted
	}
	startX := centerX - count*gap/2 + dot/2
	cy := float32(y + dot/2)
	for i := range count {
		c := idle
		if i == active {
			c = theme.accent
		}
		vector.FillCircle(dst, float32(startX+i*gap), cy, float32(dot)/2, c, true)
	}
}

// drawFPSOverlay renders the debug FPS counter using the OSD notice primitive.
func drawFPSOverlay(screen *ebiten.Image, fps float64) {
	drawToastNotice(screen, screen.Bounds().Dx(), screen.Bounds().Dy(), NoticeOptions{
		Title:     fmt.Sprintf("FPS: %.1f", fps),
		Placement: noticeTopLeft,
	})
}

// --- Grid ---

// uiGrid is a spatial cursor over a fixed-column cell grid — the browser's
// game tiles. The host owns the cell count, rendering and activation; the
// grid owns cursor position and directional moves.
type uiGrid struct {
	cursor int
	cols   int // cells per row; up/down step by cols. 0 → horizontal strip
}

// Cursor returns the focused cell index.
func (g *uiGrid) Cursor() int { return g.cursor }

// Clamp keeps the cursor in range after the cell count changes.
func (g *uiGrid) Clamp(n int) {
	if n > 0 {
		g.cursor = min(g.cursor, n-1)
	} else {
		g.cursor = 0
	}
}

// Update applies directional moves over n cells and returns the previous
// cursor plus whether a direction was handled, so the host can react to
// navigation (sound, animation) separately from activation.
func (g *uiGrid) Update(pressed uint32, n int) (prev int, nav bool) {
	if n <= 0 {
		return g.cursor, false
	}
	prev = g.cursor
	if pressed&(1<<DeviceIDJoypadLeft) != 0 {
		g.cursor = (g.cursor - 1 + n) % n
		nav = true
	}
	if pressed&(1<<DeviceIDJoypadRight) != 0 {
		g.cursor = (g.cursor + 1) % n
		nav = true
	}
	if g.cols > 0 {
		if pressed&(1<<DeviceIDJoypadUp) != 0 {
			g.cursor = (g.cursor - g.cols + n) % n
			nav = true
		}
		if pressed&(1<<DeviceIDJoypadDown) != 0 {
			g.cursor = (g.cursor + g.cols) % n
			nav = true
		}
	}
	return prev, nav
}

// --- List ---

// uiItem is one row of a uiList. Rendering comes entirely from these fields
// through drawRow; there are no per-item callbacks — the host maps the
// returned event plus the focused item to domain actions.
type uiItem struct {
	Label       string
	Icon        IconName   // leading glyph before the label
	Value       string     // right-aligned secondary text
	ValueIcons  []IconName // glyphs between Value and the right edge, keyed first
	Stepper     bool       // ‹ value › around Value
	Chevron     bool       // value › — the row leads somewhere
	Checked     *bool      // radio state drawn before the label
	Destructive bool       // accent label (Quit, Delete)
	Disabled    bool
}

// listLayout selects the row presentation.
type listLayout uint8

const (
	// listPill hugs each row's pill to its label with large text — the
	// full-screen menu's main and Options pages.
	listPill listLayout = iota
	// listRow spans the content width — Wi-Fi, accounts, choice pages.
	listRow
	// listCard insets filled rows inside a drawCard panel — game options.
	listCard
)

// listPitch is the vertical distance between row tops.
func (l listLayout) pitch() int {
	if l == listCard {
		return 44
	}
	return 46
}

// listRowH is the drawn height of one row inside its pitch.
func (l listLayout) rowH() int {
	if l == listCard {
		return 36
	}
	return 40
}

// listEventKind reports what one input poll did to a uiList.
type listEventKind uint8

const (
	listNone    listEventKind = iota
	listConfirm               // A or Start on the focused row
	listLeft                  // ◀ on the focused row
	listRight                 // ▶ on the focused row
	listAux                   // X/Y/L/R/L2/R2/L3/R3/Select — host inspects pressed
)

// uiList is a scrolling row list with a wrapping cursor. The host rebuilds
// items each frame and routes events; B and page-modal input stay with the
// host, checked before Update is called.
type uiList struct {
	items  []uiItem
	cursor int
	layout listLayout
	fixed  int // leading rows pinned above the scroll window (e.g. a toggle row)
}

// Use selects the layout and pinned-row count; pages call it before SetItems.
func (l *uiList) Use(layout listLayout, fixed int) {
	l.layout = layout
	l.fixed = fixed
}

// SetItems swaps the row set and clamps the cursor into range.
func (l *uiList) SetItems(items []uiItem) {
	l.items = items
	l.cursor = min(l.cursor, max(0, len(items)-1))
}

// Cursor returns the focused row index.
func (l *uiList) Cursor() int { return l.cursor }

// Reset returns the cursor to the top — page entry does this.
func (l *uiList) Reset() { l.cursor = 0 }

// Capacity returns how many rows fit in viewH pixels — hosts size panels with it.
func (l *uiList) Capacity(viewH int) int {
	_, maxRows := scrollWindow(0, viewH, l.layout.pitch())
	return maxRows
}

// Update consumes an edge+repeat button mask and classifies what happened.
// moved reports whether the cursor changed, so the host can play its nav sound.
func (l *uiList) Update(pressed uint32) (ev listEventKind, moved bool) {
	if len(l.items) == 0 {
		return listNone, false
	}
	prev := l.cursor
	l.cursor = moveCursor(l.cursor, pressed, len(l.items), DeviceIDJoypadUp, DeviceIDJoypadDown)
	moved = l.cursor != prev

	switch {
	case pressed&(1<<DeviceIDJoypadLeft) != 0:
		return listLeft, moved
	case pressed&(1<<DeviceIDJoypadRight) != 0:
		return listRight, moved
	case pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0:
		return listConfirm, moved
	case pressed&(1<<DeviceIDJoypadX|1<<DeviceIDJoypadY|
		1<<DeviceIDJoypadL|1<<DeviceIDJoypadR|
		1<<DeviceIDJoypadL2|1<<DeviceIDJoypadR2|
		1<<DeviceIDJoypadL3|1<<DeviceIDJoypadR3|
		1<<DeviceIDJoypadSelect) != 0:
		return listAux, moved
	}
	return listNone, moved
}

// Draw renders the visible rows into r. The first l.fixed items stay pinned;
// the rest scroll through the remaining height.
func (l *uiList) Draw(dst *ebiten.Image, r image.Rectangle) {
	if len(l.items) == 0 || r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	pitch, rowH := l.layout.pitch(), l.layout.rowH()
	fixed := min(l.fixed, len(l.items))

	for i := range fixed {
		l.drawRow(dst, image.Rect(r.Min.X, r.Min.Y+i*pitch, r.Max.X, r.Min.Y+i*pitch+rowH), i)
	}

	rest := image.Rect(r.Min.X, r.Min.Y+fixed*pitch, r.Max.X, r.Max.Y)
	rel := max(0, l.cursor-fixed)
	start, maxRows := scrollWindow(rel, rest.Dy(), pitch)
	for j := start; j < len(l.items)-fixed && j-start < maxRows; j++ {
		l.drawRow(dst, image.Rect(rest.Min.X, rest.Min.Y+(j-start)*pitch, rest.Max.X, rest.Min.Y+(j-start)*pitch+rowH), fixed+j)
	}
}

// drawRow renders item i at rect r with the selected state for the cursor.
func (l *uiList) drawRow(dst *ebiten.Image, r image.Rectangle, i int) {
	switch l.layout {
	case listPill:
		l.drawPillRow(dst, r, i)
	case listCard:
		row := image.Rect(r.Min.X+16, r.Min.Y, r.Max.X-16, r.Max.Y)
		o := l.rowOptions(i, false)
		o.Filled = true
		drawRow(dst, row, o)
	default:
		drawRow(dst, r, l.rowOptions(i, true))
	}
}

// rowOptions maps a uiItem to RowOptions for the full-width layouts.
func (l *uiList) rowOptions(i int, onScrim bool) RowOptions {
	it := l.items[i]
	return RowOptions{
		Label:       it.Label,
		Icon:        it.Icon,
		Value:       it.Value,
		ValueIcons:  it.ValueIcons,
		Stepper:     it.Stepper,
		Chevron:     it.Chevron,
		Checked:     it.Checked,
		Destructive: it.Destructive,
		Selected:    i == l.cursor,
		OnScrim:     onScrim,
	}
}

// drawPillRow renders the hugging pill of the main/Options pages: the pill
// width follows the label (and value) text, minimum 168px.
func (l *uiList) drawPillRow(dst *ebiten.Image, r image.Rectangle, i int) {
	it := l.items[i]
	w := int(textWidth(it.Label, textBody+2, weightSemiBold)) + 48
	if it.Value != "" {
		w += int(textWidth(it.Value, textSmall, weightRegular)) + 26
	}
	r.Max.X = min(r.Max.X, r.Min.X+max(w, 168))
	o := l.rowOptions(i, true)
	o.Large = true
	drawRow(dst, r, o)
}

// --- Dialog ---
// --- Dialogs ---

// drawModal dims the screen and floats a near-white panel — the shared shell of the menus, dialogs, OSK and pickers.
func drawModal(dst *ebiten.Image, r image.Rectangle) {
	dst.Fill(theme.scrim)
	drawSurface(dst, r, SurfaceOptions{Radius: radiusPanel, Fill: theme.surface, Shadow: true})
}

// dialogEvent reports what one input poll did to an open dialog.
type dialogEvent uint8

const (
	dialogNone      dialogEvent = iota // no answer yet
	dialogMoved                        // the cursor moved between actions
	dialogConfirmed                    // the selected action was chosen
	dialogCancelled                    // B: the last action was chosen
)

// dialog is the shared blocking modal (mockup 04, system): a title, a body and
// stacked actions. It serves both live prompts — update routes input into it and
// onAnswer runs when it closes — and static confirmations, which set the fields
// and only draw.
type dialog struct {
	Title    string
	Body     string
	Actions  []string
	Selected int
	onAnswer func(choice int)
}

// update edge-detects navigation through the actions. A pulls the trigger, Start confirms the selection and B cancels, answering with the last action.
func (d *dialog) update(pressed uint32) dialogEvent {
	if len(d.Actions) > 1 && pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
		d.Selected = 1 - d.Selected
		return dialogMoved
	}
	switch {
	case pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0:
		return dialogConfirmed
	case pressed&(1<<DeviceIDJoypadB) != 0:
		d.Selected = max(0, len(d.Actions)-1)
		return dialogCancelled
	}
	return dialogNone
}

// draw renders the centered modal with stacked action buttons; the selected action is the accent pill, the others the muted pearl.
func (d *dialog) draw(dst *ebiten.Image) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	const (
		dialogW = 300
		rowH    = 40
		rowGap  = 8
	)
	titleH := int(textHeight("Ay", textTitle, weightSemiBold))
	subLineH := int(textHeight("Ay", textSmall, weightRegular)) + 4
	var subLines []string
	for line := range strings.SplitSeq(strings.TrimRight(d.Body, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			subLines = append(subLines, line)
		}
	}
	subH := len(subLines) * subLineH
	boxH := 24 + titleH + 4 + subH + 14 + len(d.Actions)*rowH + (len(d.Actions)-1)*rowGap + 24
	x, y := (w-dialogW)/2, (h-boxH)/2
	drawModal(dst, image.Rect(x, y, x+dialogW, y+boxH))

	cx := x + dialogW/2
	cy := y + 24
	drawText(dst, d.Title, float64(cx), float64(cy), TextOptions{Size: textTitle, Weight: weightSemiBold, Align: alignCenter})
	cy += titleH + 4
	for _, line := range subLines {
		drawText(dst, line, float64(cx), float64(cy), TextOptions{Size: textSmall, Color: theme.textMuted, Align: alignCenter})
		cy += subLineH
	}
	cy += 14
	ax := x + 24
	aw := dialogW - 48
	for i, a := range d.Actions {
		drawRow(dst, image.Rect(ax, cy, ax+aw, cy+rowH), RowOptions{
			Label:    a,
			Centered: true,
			Large:    true,
			Filled:   true,
			Selected: i == d.Selected,
		})
		cy += rowH + rowGap
	}
}

// --- On-screen keyboard ---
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

// update processes one input poll.
func (k *osk) update(pressed uint32) oskEvent {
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

// draw renders the input field and keycap grid inside r — the content rect of the keyboard's modal card. masked prompts hide characters, revealing only the last typed one for 700ms.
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
			drawPill(screen, keyRect, pill)
		}
	}
}

// --- OSD notices ---
// --- OSD notices ---

// osdVisibleFor is how long a notice stays up without an explicit duration.
const osdVisibleFor = 1500 * time.Millisecond

// noticePlacement anchors a notice pill to a screen edge.
type noticePlacement uint8

const (
	noticeTopCenter noticePlacement = iota
	noticeTopLeft
	noticeTopRight
	noticeBottomLeft
	noticeBottomCenter
	noticeBottomRight
)

// noticeTint picks the icon badge color of a toast.
type noticeTint uint8

const (
	noticeAccent  noticeTint = iota // DMG pink badge (State Saved)
	noticeNeutral                   // charcoal badge (Achievement, Bluetooth)
)

// NoticeOptions describes one transient pill: a hardware progress pill
// (Max > 0) or an icon toast with title and subtitle.
type NoticeOptions struct {
	Icon      IconName
	Tint      noticeTint
	Title     string
	Subtitle  string
	Value     int
	Max       int
	Placement noticePlacement
	Duration  time.Duration // 0: osdVisibleFor
}

// osd is the transient on-screen notice widget; the zero value renders
// nothing.
type osd struct {
	opts  NoticeOptions
	until time.Time
	now   func() time.Time // nil: time.Now
}

// show (re)displays a notice.
func (o *osd) show(opts NoticeOptions) {
	o.opts = opts
	d := opts.Duration
	if d == 0 {
		d = osdVisibleFor
	}
	o.until = o.currentTime().Add(d)
}

func (o *osd) currentTime() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// visible reports whether the notice should currently be on screen.
func (o *osd) visible() bool {
	return o.currentTime().Before(o.until)
}

// draw renders the notice while visible; call it last so it overlays whatever screen is up.
func (o *osd) draw(screen *ebiten.Image) {
	if !o.visible() {
		return
	}
	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	if o.opts.Max > 0 {
		drawProgressNotice(screen, w, h, o.opts)
		return
	}
	drawToastNotice(screen, w, h, o.opts)
}

// noticeOrigin anchors a pw×ph pill per its placement.
func noticeOrigin(w, h, pw, ph int, p noticePlacement) (int, int) {
	const margin = 20
	var x int
	switch p {
	case noticeTopLeft, noticeBottomLeft:
		x = margin
	case noticeTopCenter, noticeBottomCenter:
		x = (w - pw) / 2
	default:
		x = w - pw - margin
	}
	if p >= noticeBottomLeft {
		return x, h - ph - margin
	}
	return x, margin
}

// drawProgressNotice renders the volume/brightness pill: icon, accent bar, percentage readout (mockup 04).
func drawProgressNotice(screen *ebiten.Image, w, h int, o NoticeOptions) {
	const (
		iconSize = 20
		barW     = 96
		barH     = 8
		pillH    = 40
	)
	frac := 0.0
	if o.Max > 0 {
		frac = float64(o.Value) / float64(o.Max)
	}
	frac = max(0, min(1, frac))
	pct := fmt.Sprintf("%d%%", int(frac*100))
	pillW := 14 + iconSize + 10 + barW + 12 + int(textWidth(pct, textSmall, weightRegular)) + 16
	x, y := noticeOrigin(w, h, pillW, pillH, o.Placement)

	drawSurface(screen, image.Rect(x, y, x+pillW, y+pillH), SurfaceOptions{Radius: radiusPill, Fill: theme.surface})
	drawIcon(screen, o.Icon, image.Rect(x+14, y+10, x+14+iconSize, y+30), IconOptions{})
	bar := image.Rect(x+14+iconSize+10, y+pillH/2-barH/2, x+14+iconSize+10+barW, y+pillH/2+barH/2)
	drawProgressBar(screen, bar, frac)
	drawText(screen, pct, float64(bar.Max.X+12), float64(vcenterY(y, pillH, textSmall, weightRegular)),
		TextOptions{Size: textSmall, Color: theme.text})
}

// drawToastNotice renders the bottom-corner toast: tinted icon badge, title, subtitle (mockup 04).
func drawToastNotice(screen *ebiten.Image, w, h int, o NoticeOptions) {
	const (
		badgeSize = 32
		margin    = 14
	)
	pillH := 40
	if o.Subtitle != "" {
		pillH = 52
	}
	textW := max(int(textWidth(o.Title, textSmall, weightSemiBold)), int(textWidth(o.Subtitle, textTiny, weightRegular)))
	leading := 0
	if o.Icon != "" {
		leading = badgeSize + 12
	}
	pillW := margin + leading + textW + 18
	x, y := noticeOrigin(w, h, pillW, pillH, o.Placement)

	drawSurface(screen, image.Rect(x, y, x+pillW, y+pillH), SurfaceOptions{Radius: radiusPill, Fill: theme.surface})

	// An empty Icon renders a text-only pill.
	tx := x + margin
	if o.Icon != "" {
		badgeColor := theme.accent
		if o.Tint == noticeNeutral {
			badgeColor = theme.text
		}
		badge := image.Rect(x+margin, y+pillH/2-badgeSize/2, x+margin+badgeSize, y+pillH/2+badgeSize/2)
		drawSurface(screen, badge, SurfaceOptions{Radius: 10, Fill: badgeColor})
		drawIcon(screen, o.Icon, image.Rect(badge.Min.X+6, badge.Min.Y+6, badge.Max.X-6, badge.Max.Y-6), IconOptions{Color: theme.onAccent})
		tx += badgeSize + 12
	}
	if o.Subtitle != "" {
		drawText(screen, o.Title, float64(tx), float64(y+9), TextOptions{Size: textSmall, Weight: weightSemiBold, Color: theme.text})
		drawText(screen, o.Subtitle, float64(tx), float64(y+28), TextOptions{Size: textTiny, Color: theme.textMuted})
	} else {
		drawText(screen, o.Title, float64(tx), float64(vcenterY(y, pillH, textSmall, weightSemiBold)),
			TextOptions{Size: textSmall, Weight: weightSemiBold, Color: theme.text})
	}
}

// drawProgressBar paints a progress track with an accent fill fraction.
func drawProgressBar(dst *ebiten.Image, r image.Rectangle, frac float64) {
	frac = max(0, min(1, frac))
	drawSurface(dst, r, SurfaceOptions{Radius: radiusPill, Fill: theme.surfaceMuted})
	if frac <= 0 {
		return
	}
	fw := max(r.Dy(), int(float64(r.Dx())*frac))
	drawSurface(dst, image.Rect(r.Min.X, r.Min.Y, r.Min.X+fw, r.Max.Y), SurfaceOptions{Radius: radiusPill, Fill: theme.accent})
}

// indeterminateBarFrac returns a smoothly oscillating fill fraction for progress bars without a known completion (extraction, syncing).
func indeterminateBarFrac(now time.Time) float64 {
	const period = 1600 * time.Millisecond
	t := float64(now.UnixMilli()%int64(period)) / float64(period)
	return 0.30 + 0.15*math.Sin(t*2*math.Pi)
}
