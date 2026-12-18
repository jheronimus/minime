// ui.go is the launcher's whole UI: the model (MenuItem, MenuList, Media,
// MenuKind, ListStack), the one render path from a list to pixels, the theme
// and text pipeline, icons, surfaces, chrome, dialogs and OSD notices.
// Screens build MenuLists; nothing else draws.
package main

import (
	"bytes"
	"embed"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
	textv2 "github.com/hajimehoshi/ebiten/v2/text/v2"
	"github.com/hajimehoshi/ebiten/v2/vector"
	"github.com/srwiley/oksvg"
	"github.com/srwiley/rasterx"
)

// Media is the artwork a row or a screen carries. Both are optional: the
// renderer draws whatever is present and nothing when both are nil.
type Media struct {
	Image *ebiten.Image // screenshot, box art or savestate thumbnail
	Logo  *ebiten.Image // scraped title logo drawn over Image
}

// MenuKind selects one of the six presentations a MenuList can take. It is
// a tag, not a strategy: every kind sets the same fields and goes through
// the same renderer.
type MenuKind uint8

const (
	// MenuList hugs each row's pill to its label over the screen scrim —
	// the system menu and Options pages.
	ListPill MenuKind = iota
	// MenuRow draws full-width rows on the panel — Wi-Fi, Bluetooth, pickers.
	ListRow
	// MenuCard insets filled rows inside a card below the screen's own
	// media header — the game editor.
	ListCard
	// MenuGrid lays art cells out in fixed columns — the TV library.
	ListGrid
	// MenuCarousel is the full-bleed sliding art strip — the handheld library.
	ListCarousel
	// ListDialog is a modal: a title, a body and stacked actions.
	ListDialog
)

// pitch is the vertical distance between row tops.
func (k MenuKind) pitch() int {
	switch k {
	case ListCard:
		return 44
	case ListGrid, ListCarousel:
		return 0
	case ListDialog:
		return 48
	}
	return 46
}

// rowH is the drawn height of one row inside its pitch.
func (k MenuKind) rowH() int {
	if k == ListCard {
		return 36
	}
	return 40
}

// art reports whether the kind lays out media instead of text rows.
func (k MenuKind) art() bool { return k == ListGrid || k == ListCarousel }

// MenuItem is one row: what it shows and what it does. open runs on A and
// returns the signal that leaves the menu; cycle runs on ◀/▶ and receives
// the direction.
type MenuItem struct {
	name        string
	value       string     // right-aligned secondary text
	icon        IconName   // leading glyph before the name
	valueIcons  []IconName // glyphs before the value, keyed first
	media       Media      // artwork for art kinds and preview strips
	checked     bool       // radio state drawn before the name
	chevron     bool       // value › — the row leads somewhere
	destructive bool       // accent label (Quit, Power Off)
	fixed       bool       // pinned above the scroll window

	// What the row does. open runs on A, cycle on ◀/▶, aux on X/Y — a row
	// carries its own behaviour instead of a tag the host has to switch on.
	// focus runs when the row takes the cursor; preview paints any side band
	// the row owns. Both are nil for ordinary rows.
	open    func() Signal
	cycle   func(dir int)
	aux     func()
	focus   func()
	preview func(dst *ebiten.Image, r image.Rectangle)

	hints []barItem // footer hints while this row is focused; nil → Select/Back
}

// MenuList is one screen: a heading, the rows it shows, and the cursor and
// scroll window those rows move in.
type MenuList struct {
	title    string
	subtitle string
	body     string // ListDialog: the message above the actions
	kind     MenuKind
	media    Media                                      // the screen's own header art (game editor, rescraper)
	empty    string                                     // centered line when there are no items
	extra    func(dst *ebiten.Image, r image.Rectangle) // page-specific chrome under the list
	cols     int                                        // MenuGrid: cards per row
	glide    float64                                    // MenuCarousel: where the strip sits, in cards
	gliding  bool                                       // MenuCarousel: the strip is still catching up
	maxRows  int                                        // MenuDialog: actions visible before they scroll
	vfooter  int                                        // reserved band under the rows, in pixels
	footer   TextBlock                                  // help text painted in that band
	items    []MenuItem
	sel      int // selected row
	start    int // first row of the scroll window
	end      int // one past the last row of the scroll window
}

// SetItems swaps the rows and keeps the cursor and window in range.
// Clamp keeps the cursor in range after the row count changes.
func (l *MenuList) Clamp(n int) {
	if n > 0 {
		l.sel = min(l.sel, n-1)
	} else {
		l.sel = 0
	}
}

func (l *MenuList) SetItems(items []MenuItem) {
	l.items = items
	l.sel = min(l.sel, max(0, len(items)-1))
	l.clampWindow()
}

// Selected returns the focused row, or the zero row for an empty list.
func (l *MenuList) Selected() MenuItem {
	if len(l.items) == 0 {
		return MenuItem{}
	}
	return l.items[l.sel]
}

// Cursor returns the focused row index.
func (l *MenuList) Cursor() int { return l.sel }

// FocusedHints returns the footer hints the focused row advertises, nil when
// it advertises none and the host's default applies.
func (l *MenuList) FocusedHints() []barItem {
	if len(l.items) == 0 {
		return nil
	}
	return l.items[l.sel].hints
}

// Reset returns the cursor to the top — page entry does this.
func (l *MenuList) Reset() { l.sel, l.start, l.end = 0, 0, 0 }

// Capacity returns how many rows fit in viewH pixels.
func (l *MenuList) Capacity(viewH int) int {
	if l.kind.art() {
		return 0
	}
	_, maxRows := scrollWindow(0, viewH, l.kind.pitch())
	return maxRows
}

// clampWindow keeps the scroll window around the cursor.
func (l *MenuList) clampWindow() {
	rows := l.Capacity(1 << 20) // whole list: the window spans every row when it fits
	if rows == 0 {
		return
	}
	n := len(l.items)
	if l.end > n || l.end <= l.start {
		l.start, l.end = 0, min(n, rows)
	}
	for l.sel < l.start {
		l.start--
		l.end--
	}
	for l.sel >= l.end {
		l.start++
		l.end++
	}
}

// Move applies one input poll to an art list: left/right step a carousel,
// and a grid also steps by row. It reports whether the cursor moved.
func (l *MenuList) Move(pressed uint32) (moved bool) {
	if len(l.items) == 0 {
		return false
	}
	prev := l.sel
	left := pressed&(1<<DeviceIDJoypadLeft) != 0
	right := pressed&(1<<DeviceIDJoypadRight) != 0
	up := pressed&(1<<DeviceIDJoypadUp) != 0
	down := pressed&(1<<DeviceIDJoypadDown) != 0
	n := len(l.items)

	switch l.kind {
	case ListGrid:
		switch {
		case left:
			l.sel = (l.sel - 1 + n) % n
		case right:
			l.sel = (l.sel + 1) % n
		case up:
			l.sel = (l.sel - l.cols + n) % n
		case down:
			l.sel = (l.sel + l.cols) % n
		}
	default:
		switch {
		case left:
			l.sel = (l.sel - 1 + n) % n
		case right:
			l.sel = (l.sel + 1) % n
		}
	}
	return l.sel != prev
}

// moveCursorIn steps the cursor by one row, wrapping at either end.
func (l *MenuList) moveCursorIn(pressed uint32) (moved bool) {
	prev := l.sel
	if l.kind == ListDialog {
		// A dialog's actions are stacked, so ◀/▶ step them like ▲/▼.
		l.sel = moveCursor(l.sel, pressed, len(l.items), DeviceIDJoypadUp, DeviceIDJoypadDown)
		l.sel = moveCursor(l.sel, pressed, len(l.items), DeviceIDJoypadLeft, DeviceIDJoypadRight)
	} else {
		l.sel = moveCursor(l.sel, pressed, len(l.items), DeviceIDJoypadUp, DeviceIDJoypadDown)
	}
	if l.sel != prev && !l.kind.art() {
		l.clampWindow()
	}
	return l.sel != prev
}

// --- ListStack: the navigation stack ---

// ListStack is a stack of MenuLists. Back unwinds it; the top list owns the
// cursor. The system menu and the game editor both embed one.
type ListStack struct {
	lists []MenuList
	stack []int
	page  int
}

// NewListStack builds a stack over n lists, all MenuList kind, at the root.
func NewListStack(n int) ListStack { return ListStack{lists: make([]MenuList, n)} }

// Cur returns the list on screen.
func (s *ListStack) Cur() *MenuList { return &s.lists[s.page] }

// Enter pushes the current screen and switches to p.
func (s *ListStack) Enter(p int) {
	s.stack = append(s.stack, s.page)
	s.page = p
}

// Back pops to the screen that opened the current one, or to fallback at the
// top level. It returns false when the menu is already at its root.
func (s *ListStack) Back(fallback int) (popped bool) {
	if n := len(s.stack); n > 0 {
		s.page = s.stack[n-1]
		s.stack = s.stack[:n-1]
		return true
	}
	s.page = fallback
	return false
}

// Depth is the number of screens below the current one.
func (s *ListStack) Depth() int { return len(s.stack) }

// Reset empties the stack and returns to the root screen.
func (s *ListStack) Reset(root int) { s.stack = s.stack[:0]; s.page = root }

// root empties the stack without the caller naming a screen.
func (s *ListStack) root(page int) { s.stack = s.stack[:0]; s.page = page }

// --- renderer: the one path from MenuList to pixels ---

// rowStyle is how one row is painted. The list kind decides it; a screen
// never sets one.
type rowStyle struct {
	filled   bool
	centered bool
	onScrim  bool
}

// drawRow paints one row into r. The same routine renders menu rows, list
// rows, card rows and dialog action buttons.
func drawRow(dst *ebiten.Image, r image.Rectangle, it MenuItem, sel bool, st rowStyle) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	const padX = 16
	h := r.Dy()
	size, weight := textBody+2, float64(weightSemiBold)

	var fill color.RGBA
	switch {
	case sel:
		fill = theme.accent
	case st.filled:
		fill = theme.surfaceMuted
	}
	drawSurface(dst, r, SurfaceOptions{Radius: radiusPill, Fill: fill})

	nameColor, valueColor := theme.text, theme.textMuted
	if st.onScrim {
		nameColor, valueColor = theme.menuText, theme.menuTextMuted
	}
	if it.destructive {
		nameColor = theme.accent
	}
	if sel {
		nameColor, valueColor = theme.onAccent, theme.onAccent
	}

	rc := r.Min.Y + h/2
	x := r.Min.X + padX
	if it.checked {
		drawRadio(dst, x, rc, true, sel)
		x += 26
	}
	if it.icon != "" {
		drawIcon(dst, it.icon, image.Rect(x, rc-9, x+18, rc+9), IconOptions{Color: nameColor})
		x += 26
	}
	if st.centered {
		drawText(dst, it.name, float64((r.Min.X+r.Max.X)/2), float64(vcenterY(r.Min.Y, h, size, weight)),
			TextOptions{Size: size, Weight: weight, Color: nameColor, Align: alignCenter})
		return
	}
	drawText(dst, it.name, float64(x), float64(vcenterY(r.Min.Y, h, size, weight)),
		TextOptions{Size: size, Weight: weight, Color: nameColor})

	vx := r.Max.X - padX
	if it.value != "" {
		if it.chevron {
			drawIcon(dst, IconChevronRight, image.Rect(vx-12, rc-6, vx, rc+6), IconOptions{Color: valueColor})
			vx -= 16
		}
		// The value sits on the label's baseline, not on its own box center.
		drawText(dst, it.value, float64(vx),
			float64(alignBaseline(r.Min.Y, h, textSmall, weightRegular, size, weight)),
			TextOptions{Size: textSmall, Color: valueColor, Align: alignRight})
	}
	ix := vx
	if it.value != "" {
		ix -= int(textWidth(it.value, textSmall, weightRegular)) + 4
	}
	for _, icon := range slices.Backward(it.valueIcons) {
		drawIcon(dst, icon, image.Rect(ix-18, rc-9, ix, rc+9), IconOptions{Color: valueColor})
		ix -= 22
	}
}

// drawMedia paints artwork into r: the image cropped to fill, the logo
// centered over it, and the caption pill along the bottom. With no image it
// paints nothing.
func drawMedia(dst *ebiten.Image, r image.Rectangle, m Media, title, caption string, focused, nearest bool) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	// Tall cards — the carousel, the editor preview, savestate thumbs — take
	// the softer card radius; the grid cells and row headers stay tight.
	radius := radiusThumb
	if r.Dy() >= 160 {
		radius = radiusCard
	}
	filter := ebiten.FilterLinear
	if nearest {
		filter = ebiten.FilterNearest
	}

	// No art at all: a bordered card with the game's name as text, so an
	// unscraped library still reads as a library.
	if m.Image == nil && m.Logo == nil {
		drawSurface(dst, r, SurfaceOptions{Radius: radius, Fill: theme.surface, Border: theme.border, BorderW: 1})
		if title != "" {
			lines := wrapText(title, float64(r.Dx()-20), func(s string) float64 {
				return textWidth(s, textBody, weightRegular)
			})
			totalH := int(float64(len(lines)-1)*textBody*1.25 + textHeight("Ay", textBody, weightRegular))
			drawText(dst, strings.Join(lines, "\n"), float64(r.Min.X+r.Dx()/2), float64(r.Min.Y+(r.Dy()-totalH)/2),
				TextOptions{Size: textBody, Color: theme.textMuted, Align: alignCenter})
		}
		drawFocusRing(dst, r, radius, focused)
		return
	}
	if m.Image != nil {
		drawArtwork(dst, m.Image, r, fitCover, filter, radius, m.Logo == nil)
	}
	if m.Logo != nil {
		drawWheelLogo(dst, r, m.Logo)
	}
	// A wheel logo already names the game; a card without one keeps the title
	// over the scrim so art-only and unscraped cards still read.
	if caption == "" && m.Logo == nil {
		caption = title
	}
	if caption != "" {
		drawScrimBadge(dst, r, caption)
	}
	drawFocusRing(dst, r, radius, focused)
}

// drawWheelLogo centers a scraped wheel logo in the lower band of a card. The
// band keeps the art above it visible and leaves room for the caption, and the
// logo is only ever scaled down so it fills the width it is given.
func drawWheelLogo(dst *ebiten.Image, r image.Rectangle, logo *ebiten.Image) {
	box := image.Rect(r.Min.X+16, r.Min.Y+r.Dy()*55/100, r.Max.X-16, r.Max.Y-16)
	b := logo.Bounds()
	scale, ox, oy := fitRect(b.Dx(), b.Dy(), box.Dx(), box.Dy(), fitContain)
	x, y := float64(box.Min.X+ox), float64(box.Min.Y+oy)
	// A short black offset copy under the logo gives pale and dark wheel art
	// alike a readable edge over a busy screenshot.
	shadow := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
	shadow.GeoM.Scale(scale, scale)
	shadow.GeoM.Translate(x+2, y+3)
	shadow.ColorScale.Scale(0, 0, 0, 1)
	dst.DrawImage(logo, shadow)

	op := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
	op.GeoM.Scale(scale, scale)
	op.GeoM.Translate(x, y)
	dst.DrawImage(logo, op)
}

// drawFocusRing strokes the accent outline around the focused card.
func drawFocusRing(dst *ebiten.Image, r image.Rectangle, radius float32, focused bool) {
	if !focused {
		return
	}
	var cs ebiten.ColorScale
	cs.ScaleWithColor(theme.accent)
	path := roundedPath(float32(r.Min.X)+1.5, float32(r.Min.Y)+1.5, float32(r.Dx())-3, float32(r.Dy())-3, radius-1.5)
	vector.StrokePath(dst, path, &vector.StrokeOptions{Width: 3, LineJoin: vector.LineJoinRound},
		&vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
}

// drawList paints the visible rows of l into r.
func drawList(dst *ebiten.Image, l *MenuList, r image.Rectangle) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	if len(l.items) == 0 {
		drawEmptyState(dst, l, r)
		return
	}
	if l.kind.art() {
		drawArtList(dst, l, r)
		return
	}
	if l.kind == ListDialog {
		drawDialog(dst, l)
		return
	}
	if l.kind == ListCard {
		r = drawCard(dst, l)
	}
	if l.vfooter > 0 {
		drawFooter(dst, l, image.Rect(r.Min.X, r.Max.Y-l.vfooter, r.Max.X, r.Max.Y))
		r.Max.Y -= l.vfooter
	}

	pitch, rowH := l.kind.pitch(), l.kind.rowH()
	fixed := 0
	for fixed < len(l.items) && l.items[fixed].fixed {
		fixed++
	}
	paint := func(i int, y int) {
		row := image.Rect(r.Min.X, y, r.Max.X, y+rowH)
		switch l.kind {
		case ListPill:
			// The pill hugs its label, minimum 168px.
			w := int(textWidth(l.items[i].name, textBody+2, weightSemiBold)) + 48
			if v := l.items[i].value; v != "" {
				w += int(textWidth(v, textSmall, weightRegular)) + 26
			}
			row.Max.X = min(row.Max.X, row.Min.X+max(w, 168))
			drawRow(dst, row, l.items[i], i == l.sel, rowStyle{onScrim: true})
		case ListCard:
			inset := image.Rect(row.Min.X+16, row.Min.Y, row.Max.X-16, row.Max.Y)
			drawRow(dst, inset, l.items[i], i == l.sel, rowStyle{filled: true, onScrim: true})
		default:
			drawRow(dst, row, l.items[i], i == l.sel, rowStyle{onScrim: true})
		}
	}

	for i := range fixed {
		paint(i, r.Min.Y+i*pitch)
	}
	rest := image.Rect(r.Min.X, r.Min.Y+fixed*pitch, r.Max.X, r.Max.Y)
	rel := max(0, l.sel-fixed)
	start, maxRows := scrollWindow(rel, rest.Dy(), pitch)
	for j := start; j < len(l.items)-fixed && j-start < maxRows; j++ {
		paint(fixed+j, rest.Min.Y+(j-start)*pitch)
	}
	if l.extra != nil {
		l.extra(dst, r)
	}
}

// drawEmptyState paints the centered empty-state message over the screen, or
// the page's own chrome when the screen has no rows to show. A message whose
// second line is indented is a title plus a muted detail line.
func drawEmptyState(dst *ebiten.Image, l *MenuList, r image.Rectangle) {
	if l.extra != nil {
		l.extra(dst, r)
		return
	}
	if l.empty == "" {
		return
	}
	title, detail, _ := strings.Cut(l.empty, "\n")
	if detail == "" {
		drawText(dst, title, float64(r.Min.X), float64(vcenterY(r.Min.Y, r.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.menuTextMuted})
		return
	}

	// Title over detail, the block centered as a whole.
	const titleSize, detailSize, gap = textTitle + 6, textBody, 8
	titleH := int(textHeight(title, titleSize, weightSemiBold))
	detailH := int(textHeight(detail, detailSize, weightRegular))
	cx := float64(r.Min.X + r.Dx()/2)
	y := float64(r.Min.Y + (r.Dy()-titleH-gap-detailH)/2)
	drawText(dst, title, cx, y, TextOptions{Size: titleSize, Weight: weightSemiBold, Color: theme.text, Align: alignCenter})
	drawText(dst, detail, cx, y+float64(titleH+gap),
		TextOptions{Size: detailSize, Color: theme.textMuted, Align: alignCenter})
}

// TextBlock is a block of text a list reserves a band for and paints under its
// rows: plain static text, or the focused row's text scrolling a line at a
// time when AutoScroll is set.
//
// Only the clock is live, so the block is passed to the list directly rather
// than through a closure (no allocation per frame) or the pixel-level extra
// hook (which bypasses the one render path).
// A list of art-cards has no rows to scroll, so it renders nothing.
type TextBlock struct {
	Text       string
	AutoScroll bool       // scroll long text a line at a time
	Since      time.Time  // when the text appeared, for the scroll clock
	Color      color.RGBA // zero: theme.textMuted
	Align      textAlign
}

// drawFooter paints a list's reserved band.
func drawFooter(dst *ebiten.Image, l *MenuList, r image.Rectangle) {
	t := l.footer
	if t.Text == "" || r.Dy() <= 0 {
		return
	}
	clr := t.Color
	if clr == (color.RGBA{}) {
		clr = theme.textMuted
	}
	if t.AutoScroll {
		drawAutoScrollText(dst, r, t.Text, time.Since(t.Since), AutoScrollOptions{Color: clr})
		return
	}
	drawText(dst, t.Text, float64(r.Min.X), float64(r.Min.Y+2), TextOptions{Size: textSmall, Color: clr, Align: t.Align})
}

// drawDialog floats a modal: the title, the wrapped body and the stacked
// actions, the cursor's action filled.
func drawDialog(dst *ebiten.Image, l *MenuList) {
	const (
		panelW  = 300
		rowH    = 40
		rowGap  = 8
		inset   = 24
		lineGap = 4
	)
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	titleH := int(textHeight("Ay", textTitle, weightSemiBold))
	lineH := int(textHeight("Ay", textSmall, weightRegular)) + lineGap

	// A dialog showing more rows than fit scrolls them inside its panel.
	maxRows := l.maxRows
	if maxRows <= 0 || maxRows > len(l.items) {
		maxRows = len(l.items)
	}
	if l.sel < maxRows {
		l.start = 0
	} else {
		l.start = l.sel - maxRows + 1
	}

	var lines []string
	for line := range strings.SplitSeq(strings.TrimRight(l.body, "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		lines = append(lines, wrapText(line, float64(panelW-2*inset), func(s string) float64 {
			return textWidth(s, textSmall, weightRegular)
		})...)
	}

	boxH := inset + titleH + 4 + len(lines)*lineH + 14 +
		maxRows*rowH + max(0, maxRows-1)*rowGap + inset
	x, y := (w-panelW)/2, (h-boxH)/2
	drawModal(dst, image.Rect(x, y, x+panelW, y+boxH))

	cx := x + panelW/2
	cy := y + inset
	drawText(dst, l.title, float64(cx), float64(cy), TextOptions{Size: textTitle, Weight: weightSemiBold, Align: alignCenter})
	cy += titleH + 4
	for _, line := range lines {
		drawText(dst, line, float64(cx), float64(cy), TextOptions{Size: textSmall, Color: theme.textMuted, Align: alignCenter})
		cy += lineH
	}
	cy += 14
	for i := l.start; i < len(l.items) && i < l.start+maxRows; i++ {
		ty := cy + (i-l.start)*(rowH+rowGap)
		drawRow(dst, image.Rect(x+inset, ty, x+panelW-inset, ty+rowH), l.items[i],
			i == l.sel, rowStyle{centered: true, filled: true})
	}
}

// drawCard floats the editor's modal: a game header over the rows, and
// returns the rect those rows are drawn in.
func drawCard(dst *ebiten.Image, l *MenuList) image.Rectangle {
	const (
		panelW  = 420
		headerH = 84
		rowH    = 44
	)
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	panelH := headerH + len(l.items)*rowH + 12
	x, y := (w-panelW)/2, (h-panelH)/2
	drawModal(dst, image.Rect(x, y, x+panelW, y+panelH))

	drawMedia(dst, image.Rect(x+20, y+16, x+72, y+68), l.media, l.title, "", false, false)
	drawText(dst, l.title, float64(x+88), float64(y+18), TextOptions{Size: textTitle, Weight: weightSemiBold})
	drawText(dst, l.subtitle, float64(x+88), float64(y+22+int(textHeight("Ay", textTitle, weightSemiBold))),
		TextOptions{Size: textSmall, Color: theme.textMuted})
	drawSurface(dst, image.Rect(x+20, y+76, x+panelW-20, y+77), SurfaceOptions{Fill: theme.border})
	return image.Rect(x, y+headerH, x+panelW, y+headerH+len(l.items)*rowH)
}

// glideTau is how quickly the carousel strip catches up to the cursor. A
// fixed time constant keeps the motion frame-rate independent and lets a
// held arrow retarget the strip mid-flight instead of restarting it.
const glideTau = 55 * time.Millisecond

// Glide advances the carousel strip toward the cursor by one frame. It
// reports whether the strip is still moving, so the view keeps redrawing.
func (l *MenuList) Glide(dt time.Duration) bool {
	target := float64(l.sel)
	if !l.gliding {
		l.glide = target
		return false
	}
	k := 1 - math.Exp(-dt.Seconds()/glideTau.Seconds())
	l.glide += (target - l.glide) * k
	if math.Abs(target-l.glide) < 0.002 {
		l.glide, l.gliding = target, false
		return false
	}
	return true
}

// GlideTo moves the strip to the cursor, taking the short way round when the
// cursor wraps past either end of the list.
func (l *MenuList) GlideTo(prev, n int) {
	target := float64(l.sel)
	if !l.gliding {
		l.glide = float64(prev)
	}
	switch {
	case l.sel == n-1 && prev == 0:
		l.glide = target + 1 // arrive from the right
	case l.sel == 0 && prev == n-1:
		l.glide = target - 1 // arrive from the left
	}
	l.gliding = true
}

// visible is the item range the view currently draws: three cards around the
// cursor on a carousel, one grid page on the TV.
func (l *MenuList) visible(n int) (from, to int) {
	if l.kind == ListGrid {
		per := max(1, l.cols) * max(1, gridRows)
		start := (l.sel / per) * per
		return start, min(n, start+per)
	}
	// The carousel draws around the strip's animated position, which trails the
	// cursor mid-glide; request art for what is actually on screen.
	base := int(math.Round(l.glide))
	return max(0, base-1), min(n, base+2)
}

// drawArtList paints an art list into r: a column grid for MenuGrid, the
// full-bleed sliding strip for MenuCarousel.
func drawArtList(dst *ebiten.Image, l *MenuList, r image.Rectangle) {
	if l.kind == ListCarousel {
		drawCarousel(dst, l, r)
		return
	}
	r = gridBounds(r.Dx(), r.Dy())
	cols := max(1, l.cols)
	rows := max(1, gridRows)
	cellW, cellH := r.Dx()/cols, r.Dy()/rows
	per := cols * rows
	start := (l.sel / per) * per
	for i := start; i < min(len(l.items), start+per); i++ {
		j := i - start
		x := r.Min.X + (j%cols)*cellW
		y := r.Min.Y + (j/cols)*cellH
		cell := image.Rect(x+7, y+7, x+cellW-7, y+cellH-7)
		drawMedia(dst, cell, l.items[i].media, l.items[i].name, "", i == l.sel, false)
	}
}

// gridBounds insets a view for the TV card grid: the key-hint band along the
// bottom and an even margin around the cards.
func gridBounds(w, h int) image.Rectangle {
	return image.Rect(0, 0, w, h-54).Inset(22)
}

// drawCarousel paints the centre card and its two neighbours, gliding from
// the cursor it last sat on.
func drawCarousel(dst *ebiten.Image, l *MenuList, r image.Rectangle) {
	const gap = 48
	cardW, cardH := r.Dx()*68/100, r.Dy()*70/100
	unit := cardW + gap
	cx := r.Min.X + (r.Dx()-cardW)/2
	cardY := r.Min.Y + r.Dy()*15/100

	base := int(math.Round(l.glide))
	for off := -1; off <= 1; off++ {
		i := base + off
		if i < 0 || i >= len(l.items) {
			continue
		}
		x := cx + int((float64(i)-l.glide)*float64(unit))
		drawMedia(dst, image.Rect(x, cardY, x+cardW, cardY+cardH),
			l.items[i].media, l.items[i].name, "", i == l.sel, false)
	}
}

// --- input classification ---

// listEventKind reports what one input poll did to a MenuList.
type listEventKind uint8

const (
	listNone    listEventKind = iota
	listConfirm               // A or Start on the focused row
	listLeft                  // ◀ on the focused row
	listRight                 // ▶ on the focused row
	listAux                   // X/Y/L/R/L2/R2/L3/R3/Select — host inspects pressed
)

// Update consumes an edge+repeat button mask and classifies what happened.
// moved reports whether the cursor changed, so the host can play its nav sound.
func (l *MenuList) Update(pressed uint32) (ev listEventKind, moved bool) {
	if len(l.items) == 0 {
		return listNone, false
	}
	moved = l.moveCursorIn(pressed)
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

// Draw renders the list into r through the single render path.
func (l *MenuList) Draw(dst *ebiten.Image, r image.Rectangle) { drawList(dst, l, r) }

// --- Surfaces ---

// Corner radii shared across the design. radiusPill selects the stadium
// (fully-rounded) shape used by rows, pills and toasts.
const (
	radiusPill   float32 = -1
	radiusPanel  float32 = 12
	radiusCard   float32 = 16
	radiusThumb  float32 = 8
	radiusKeycap float32 = 10
)

// SurfaceOptions styles one rounded surface. A Fill with alpha 0 skips the
// fill; BorderW 0 skips the outline.
type SurfaceOptions struct {
	Radius  float32
	Fill    color.RGBA
	Border  color.RGBA
	BorderW float32
	Shadow  bool
}

// drawSurface fills and/or outlines a rounded rectangle.
func drawSurface(dst *ebiten.Image, r image.Rectangle, o SurfaceOptions) {
	if o.Shadow {
		drawShadow(dst, r, o.Radius)
	}
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	radius := o.Radius
	if radius == radiusPill {
		radius = float32(r.Dy()) / 2
	}
	path := roundedPath(float32(r.Min.X), float32(r.Min.Y), float32(r.Dx()), float32(r.Dy()), radius)
	if o.Fill.A > 0 {
		var cs ebiten.ColorScale
		cs.ScaleWithColor(o.Fill)
		vector.FillPath(dst, path, &vector.FillOptions{}, &vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
	}
	if o.BorderW > 0 && o.Border.A > 0 {
		var cs ebiten.ColorScale
		cs.ScaleWithColor(o.Border)
		vector.StrokePath(dst, path, &vector.StrokeOptions{Width: o.BorderW, LineJoin: vector.LineJoinRound}, &vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
	}
}

// roundedPath traces a closed rounded rectangle.
func roundedPath(x, y, w, h, radius float32) *vector.Path {
	radius = min(radius, w/2, h/2)
	p := &vector.Path{}
	p.MoveTo(x+radius, y)
	p.LineTo(x+w-radius, y)
	p.ArcTo(x+w, y, x+w, y+radius, radius)
	p.LineTo(x+w, y+h-radius)
	p.ArcTo(x+w, y+h, x+w-radius, y+h, radius)
	p.LineTo(x+radius, y+h)
	p.ArcTo(x, y+h, x, y+h-radius, radius)
	p.LineTo(x, y+radius)
	p.ArcTo(x, y, x+radius, y, radius)
	p.Close()
	return p
}

// drawShadow paints a soft drop shadow under r as three inset fills with decreasing reach and increasing opacity. Only surfaces that request it pay for it — rows inside panels draw without shadows.
func drawShadow(dst *ebiten.Image, r image.Rectangle, radius float32) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	layer := func(grow, dy, alpha float32) {
		clr := color.RGBA{theme.shadow.R, theme.shadow.G, theme.shadow.B,
			uint8(float32(theme.shadow.A) * alpha)}
		p := roundedPath(float32(r.Min.X)-grow, float32(r.Min.Y)-grow+dy,
			float32(r.Dx())+grow*2, float32(r.Dy())+grow*2, radius+grow)
		var cs ebiten.ColorScale
		cs.ScaleWithColor(clr)
		vector.FillPath(dst, p, &vector.FillOptions{}, &vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
	}
	layer(10, 5, 0.30)
	layer(6, 3, 0.45)
	layer(3, 1, 0.65)
}

// cache is a memo table for render assets. A max of 0 leaves the table
// unbounded — fine for keys drawn from a fixed set (fonts, masks, icons). A
// positive max bounds growth from dynamic keys (clock, battery percent): at
// the cap the whole table is cleared, which is cheaper than eviction
// bookkeeping for caches that refill quickly.
type cache[K comparable, V any] struct {
	max int
	m   map[K]V
}

func newCache[K comparable, V any](max int) *cache[K, V] {
	return &cache[K, V]{max: max, m: make(map[K]V)}
}

func (c *cache[K, V]) get(k K) (V, bool) { v, ok := c.m[k]; return v, ok }

// put stores v, dropping one entry first when the table is at its cap. Only
// one goes: clearing the table would throw away every sprite at once and make
// the next frame re-rasterize all of them, which is the stall it exists to
// avoid. Go map iteration is unordered, so the victim is arbitrary — entries
// here are interchangeable rasterizations, not stateful records.
func (c *cache[K, V]) put(k K, v V) {
	if c.max > 0 && len(c.m) >= c.max {
		if _, ok := c.m[k]; !ok {
			for old := range c.m {
				if d, ok := any(c.m[old]).(interface{ Deallocate() }); ok {
					d.Deallocate()
				}
				delete(c.m, old)
				break
			}
		}
	}
	c.m[k] = v
}

// roundedMask caches the white rounded-rect alpha mask used to clip images to
// their card corners (BlendDestinationIn).
var roundedMasks = newCache[[3]int, *ebiten.Image](0)

func roundedMask(w, h int, radius float32) *ebiten.Image {
	key := [3]int{w, h, int(radius * 4)}
	if m, ok := roundedMasks.get(key); ok {
		return m
	}
	m := ebiten.NewImage(w, h)
	var cs ebiten.ColorScale
	cs.ScaleWithColor(color.RGBA{255, 255, 255, 255})
	vector.FillPath(m, roundedPath(0, 0, float32(w), float32(h), radius),
		&vector.FillOptions{}, &vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
	roundedMasks.put(key, m)
	return m
}

// gradientSprite caches a 1px-wide vertical gradient, stretched over the
// target box at draw time.
var gradientSprites = newCache[[2]uint32, *ebiten.Image](0)

func gradientSprite(top, bottom color.RGBA) *ebiten.Image {
	pack := func(c color.RGBA) uint32 {
		return uint32(c.R)<<24 | uint32(c.G)<<16 | uint32(c.B)<<8 | uint32(c.A)
	}
	key := [2]uint32{pack(top), pack(bottom)}
	if g, ok := gradientSprites.get(key); ok {
		return g
	}
	img := image.NewNRGBA(image.Rect(0, 0, 1, 256))
	for y := range 256 {
		lerp := func(a, b uint8) uint8 {
			return uint8(int(a) + (int(b)-int(a))*y/255)
		}
		img.SetNRGBA(0, y, color.NRGBA{lerp(top.R, bottom.R), lerp(top.G, bottom.G), lerp(top.B, bottom.B), lerp(top.A, bottom.A)})
	}
	sprite := ebiten.NewImageFromImage(img)
	gradientSprites.put(key, sprite)
	return sprite
}

// drawImageRounded draws src scaled per fit into r, clipped to a rounded rect.
// Renderings are cached per source+box; drawing runs every frame,
// rasterization once.
// mediaKey identifies one composited card: the source artwork and the box it is
// drawn into. The source pointer is compared by identity, so forgetArt must be
// called the moment a slot's image is released or a new image allocated at the
// same address would inherit a stale composite.
type mediaKey struct {
	src    *ebiten.Image
	w, h   int
	radius float32
	fit    imageFit
	filter ebiten.Filter
	scrim  bool
}

var artCache = newCache[mediaKey, *ebiten.Image](16)

// forgetArt drops every composite built from src. The library calls it before
// deallocating a slot's images, so the cache never holds a released pointer.
func forgetArt(src *ebiten.Image) {
	if src == nil {
		return
	}
	for k := range artCache.m {
		if k.src == src {
			artCache.m[k].Deallocate()
			delete(artCache.m, k)
		}
	}
}

// drawArtwork blits src into r, cropped to fill, rounded and optionally
// scrimmed along the bottom. The composite is cached per card box.
func drawArtwork(dst *ebiten.Image, src *ebiten.Image, r image.Rectangle, fit imageFit, filter ebiten.Filter, radius float32, scrim bool) {
	if r.Dx() <= 0 || r.Dy() <= 0 || src == nil {
		return
	}
	key := mediaKey{src, r.Dx(), r.Dy(), radius, fit, filter, scrim}
	content, ok := artCache.get(key)
	if !ok {
		content = ebiten.NewImage(r.Dx(), r.Dy())
		b := src.Bounds()
		opts := &ebiten.DrawImageOptions{Filter: filter}
		if fit == fitStretch {
			opts.GeoM.Scale(float64(r.Dx())/float64(b.Dx()), float64(r.Dy())/float64(b.Dy()))
		} else {
			scale, dx, dy := fitRect(b.Dx(), b.Dy(), r.Dx(), r.Dy(), fit)
			opts.GeoM.Scale(scale, scale)
			opts.GeoM.Translate(float64(dx), float64(dy))
		}
		content.DrawImage(src, opts)
		if scrim {
			// Fade the lower part of the artwork so title and badge text stays legible.
			sprite := scrimSprite()
			sb := sprite.Bounds()
			opts = &ebiten.DrawImageOptions{}
			opts.GeoM.Scale(float64(r.Dx())/float64(sb.Dx()), float64(r.Dy())/float64(sb.Dy()))
			content.DrawImage(sprite, opts)
		}
		content.DrawImage(roundedMask(r.Dx(), r.Dy(), radius), &ebiten.DrawImageOptions{Blend: ebiten.BlendDestinationIn})
		artCache.put(key, content)
	}
	opts := &ebiten.DrawImageOptions{}
	opts.GeoM.Translate(float64(r.Min.X), float64(r.Min.Y))
	dst.DrawImage(content, opts)
}

// scrimSprite fades the lower half of card artwork enough to keep the wheel
// logo and the caption readable without dimming the screenshot at the top.
func scrimSprite() *ebiten.Image {
	return gradientSprite(color.RGBA{0, 0, 0, 0}, color.RGBA{0, 0, 0, 232})
}

// --- Image fit ---

// imageFit selects how an image fills its box: fitContain letterboxes,
// fitCover crops to fill, fitStretch stretches to fill without preserving aspect.
type imageFit uint8

const (
	fitCover imageFit = iota
	fitContain
	fitStretch
)

// drawScrimBadge paints the bottom-left pill used on savestate previews ("Saved 2h ago · Slot 1").
func drawScrimBadge(dst *ebiten.Image, r image.Rectangle, s string) {
	const badgeH = 24
	w := int(textWidth(s, textSmall, weightRegular)) + 20
	x := r.Min.X + 12
	y := r.Max.Y - badgeH - 12
	drawSurface(dst, image.Rect(x, y, x+w, y+badgeH), SurfaceOptions{Radius: radiusPill, Fill: color.RGBA{20, 18, 16, 0xAA}})
	drawText(dst, s, float64(x+10), float64(vcenterY(y, badgeH, textSmall, weightRegular)),
		TextOptions{Size: textSmall, Color: theme.onAccent})
}

// --- Row controls ---

// drawRadio paints a small radio indicator centered at (x, y).
func drawRadio(dst *ebiten.Image, x, y int, on, selected bool) {
	cx, cy := float32(x+8), float32(y)
	if on {
		fill := theme.accent
		check := theme.onAccent
		if selected {
			fill, check = theme.onAccent, theme.accent
		}
		vector.FillCircle(dst, cx, cy, 8, fill, true)
		drawIcon(dst, IconCheck, image.Rect(x, y-6, x+16, y+6), IconOptions{Color: check})
		return
	}
	outline := theme.border
	if selected {
		outline = theme.onAccent
	}
	vector.StrokeCircle(dst, cx, cy, 7, 2, outline, true)
}

// Theme is one named Interface palette. Every element reads colors from the
// active theme, so switching is a single useTheme call.
type Theme struct {
	bg           color.RGBA // canvas behind everything
	surface      color.RGBA // cards, pills, dialogs
	surfaceMuted color.RGBA // secondary pills, tracks, keycaps
	border       color.RGBA
	text         color.RGBA
	textMuted    color.RGBA
	accent       color.RGBA // DMG pink
	onAccent     color.RGBA
	scrim        color.RGBA // backdrop dim behind modals
	shadow       color.RGBA // drop-shadow tint under floating surfaces

	// The full-screen menu replaces the card with text over a dimmed frame,
	// these are its backdrop and foreground colors.
	// They follow the palette: off-white with dark text in Light, near-black
	// with light text in Dark.
	menuScrim     color.RGBA
	menuText      color.RGBA
	menuTextMuted color.RGBA
}

// Palette from the design doc: DMG-inspired warm neutrals with magenta-pink.
// Light keeps the warm off-white canvas but uses true-black text — the warm
// charcoal read as light bleed on real screens.
var (
	lightTheme = Theme{
		bg:           color.RGBA{0xED, 0xEB, 0xE4, 0xFF},
		surface:      color.RGBA{0xFA, 0xF9, 0xF5, 0xFF},
		surfaceMuted: color.RGBA{0xE8, 0xE5, 0xDB, 0xFF},
		border:       color.RGBA{0xD8, 0xD5, 0xC9, 0xFF},
		text:         color.RGBA{0x17, 0x18, 0x1C, 0xFF},
		textMuted:    color.RGBA{0x87, 0x8E, 0x98, 0xFF},
		accent:       color.RGBA{0xBA, 0x29, 0x6C, 0xFF},
		onAccent:     color.RGBA{0xFF, 0xFF, 0xFF, 0xFF},
		scrim:        color.RGBA{0x18, 0x16, 0x14, 0x7E},
		shadow:       color.RGBA{0x17, 0x18, 0x1C, 0x30},

		menuScrim:     color.RGBA{0xED, 0xEB, 0xE4, 0xEE},
		menuText:      color.RGBA{0x17, 0x18, 0x1C, 0xFF},
		menuTextMuted: color.RGBA{0x87, 0x8E, 0x98, 0xFF},
	}
	darkTheme = Theme{
		bg:           color.RGBA{0x14, 0x14, 0x12, 0xFF},
		surface:      color.RGBA{0x1F, 0x1E, 0x1B, 0xFF},
		surfaceMuted: color.RGBA{0x2C, 0x2B, 0x27, 0xFF},
		border:       color.RGBA{0x3B, 0x39, 0x33, 0xFF},
		text:         color.RGBA{0xF0, 0xEE, 0xE4, 0xFF},
		textMuted:    color.RGBA{0x9B, 0x98, 0x8C, 0xFF},
		accent:       color.RGBA{0xBA, 0x29, 0x6C, 0xFF},
		onAccent:     color.RGBA{0xFF, 0xFF, 0xFF, 0xFF},
		scrim:        color.RGBA{0x00, 0x00, 0x00, 0x8C},
		shadow:       color.RGBA{0x00, 0x00, 0x00, 0x3C},

		menuScrim:     color.RGBA{0x14, 0x14, 0x12, 0xEE},
		menuText:      color.RGBA{0xF0, 0xEE, 0xE4, 0xFF},
		menuTextMuted: color.RGBA{0x9B, 0x98, 0x8C, 0xFF},
	}
)

// Default window size used when the display cannot be probed and no game
// session overrides the layout.
const (
	defaultWidth  = 640
	defaultHeight = 480
	// hdmiWidth/hdmiHeight is the TV output mode. The launcher still draws
	// its logical UI at defaultWidth×defaultHeight and scales it to fill this
	// frame, while gameplay keeps the core's own resolution.
	hdmiWidth  = 1280
	hdmiHeight = 720
)

// theme is the single active palette; screens never hardcode colors.
var theme = lightTheme

// themeVersion increments on every palette switch so retained surfaces (the
// browser's cached frame) can detect the change and re-render.
var themeVersion atomic.Uint64

// useTheme switches the active Interface palette.
func useTheme(t Theme) {
	theme = t
	themeVersion.Add(1)
}

var interfaceThemes = []struct {
	name  string // settings + row value
	theme Theme
}{
	{"Light", lightTheme},
	{"Dark", darkTheme},
}

// themeIndexByName returns the interfaceThemes index for a persisted theme name, defaulting to the first palette for unknown or empty names.
func themeIndexByName(name string) int {
	for i, t := range interfaceThemes {
		if t.name == name {
			return i
		}
	}
	return 0
}

// --- Text ---

//go:embed fonts/Nunito.ttf
var fontTTF []byte

// fontSource lazily parses the embedded Nunito variable font.
var fontSource = sync.OnceValue(func() *textv2.GoTextFaceSource {
	src, err := textv2.NewGoTextFaceSource(bytes.NewReader(fontTTF))
	if err != nil {
		panic("ui: parsing embedded Nunito font: " + err.Error())
	}
	return src
})

// tagWght selects the weight axis of the variable font.
const tagWght = textv2.Tag(0x77676874) // 'wght'

// Font weights.
const (
	weightRegular  = 400
	weightSemiBold = 600
	weightBold     = 700
)

// Named text sizes, tuned for 640x480.
const (
	textTitle = 18.0
	textBody  = 14.0
	textSmall = 12.5
	textTiny  = 11.0
)

type textAlign uint8

const (
	alignLeft textAlign = iota
	alignCenter
	alignRight
)

// TextOptions styles one drawText call. Zero fields fall back to body-size,
// regular-weight theme text.
type TextOptions struct {
	Size   float64
	Weight float64
	Color  color.RGBA
	Align  textAlign
}

// faceCache holds one face per size+weight. Ebiten's shaper and glyph atlas
// key their caches on face identity, so a fresh face per call defeated both;
// a stable face per style makes glyph rasterization a one-time cost.
var faceCache = newCache[[2]float64, *textv2.GoTextFace](0)

func textFace(size, weight float64) *textv2.GoTextFace {
	key := [2]float64{size, weight}
	if face, ok := faceCache.get(key); ok {
		return face
	}
	face := &textv2.GoTextFace{Source: fontSource(), Size: size}
	face.SetVariation(tagWght, float32(weight))
	faceCache.put(key, face)
	return face
}

// textKey keys the measure and label caches on everything that changes the
// rendered glyphs; measure leaves color zero.
type textKey struct {
	s      string
	size   float64
	weight float64
	color  color.RGBA
}

// measureCache memoizes textv2.Measure results; measuring runs the shaper,
// which is too costly to repeat per frame for every visible string. The
// clear-at-cap bounds growth from dynamic values (clock, battery percent).
// textSprite is one shaped string: its measured size and, once drawn, the
// cached image. Measurement and raster share a cache because they share a key
// and die together.
type textSprite struct {
	w, h float64
	img  *ebiten.Image // nil until the string is first drawn
}

// Deallocate releases the sprite's image; the cache calls it on eviction.
func (s *textSprite) Deallocate() {
	if s.img != nil {
		s.img.Deallocate()
		s.img = nil
	}
}

var textCache = newCache[textKey, *textSprite](1024)

// textSize returns the rendered width and height of s.
func textSize(s string, size, weight float64) (float64, float64) {
	key := textKey{s, size, weight, color.RGBA{}}
	if sp, ok := textCache.get(key); ok {
		return sp.w, sp.h
	}
	w, h := textv2.Measure(s, textFace(size, weight), 0)
	textCache.put(key, &textSprite{w: w, h: h})
	return w, h
}

// textWidth returns the rendered width of s.
func textWidth(s string, size, weight float64) float64 {
	w, _ := textSize(s, size, weight)
	return w
}

// textHeight returns the rendered line height of s.
func textHeight(s string, size, weight float64) float64 {
	_, h := textSize(s, size, weight)
	return h
}

// labelCache caches whole rendered labels so a repeated string costs one
// DrawImage per frame instead of shaping and rasterizing text every frame.
// Dynamic values (clock, battery percent) mint a key per change, so the
// cache is cleared at a cap rather than evicting individually.
const (
	// labelPad keeps anti-aliased glyph edges inside the cached image;
	// drawText compensates when positioning it.
	labelPad = 4
)

func cachedLabel(s string, size, weight float64, clr color.RGBA) *ebiten.Image {
	key := textKey{s, size, weight, clr}
	sp, ok := textCache.get(key)
	if ok && sp.img != nil {
		return sp.img
	}
	w, h := textSize(s, size, weight)
	if !ok {
		sp = &textSprite{}
	}
	img := ebiten.NewImage(int(w)+2*labelPad, int(h)+2*labelPad)
	opts := &textv2.DrawOptions{}
	opts.GeoM.Translate(labelPad, labelPad)
	opts.ColorScale.ScaleWithColor(clr)
	opts.LineSpacing = size * 1.25
	textv2.Draw(img, s, textFace(size, weight), opts)
	// Store the sprite alongside its measurement; the uncoloured entry and the
	// coloured one are separate keys, so both keep their own image.
	sp.w, sp.h = w, h
	sp.img = img
	textCache.put(key, sp)
	return img
}

// drawText draws s anchored horizontally at x per the align option, with the line-box top at y. Single-line labels render from the label cache; multi-line strings keep the direct path because PrimaryAlign aligns each line independently, which a whole-block image cannot reproduce.
func drawText(dst *ebiten.Image, s string, x, y float64, o TextOptions) {
	if o.Size == 0 {
		o.Size = textBody
	}
	if o.Weight == 0 {
		o.Weight = weightRegular
	}
	clr := o.Color
	if clr == (color.RGBA{}) {
		clr = theme.text
	}
	if strings.Contains(s, "\n") {
		drawLabelDirect(dst, s, x, y, o, clr)
		return
	}
	img := cachedLabel(s, o.Size, o.Weight, clr)
	w, _ := textSize(s, o.Size, o.Weight)
	switch o.Align {
	case alignCenter:
		x -= w / 2
	case alignRight:
		x -= w
	}
	op := &ebiten.DrawImageOptions{}
	op.GeoM.Translate(x-labelPad, y-labelPad)
	dst.DrawImage(img, op)
}

func drawLabelDirect(dst *ebiten.Image, s string, x, y float64, o TextOptions, clr color.RGBA) {
	opts := &textv2.DrawOptions{}
	opts.GeoM.Translate(x, y)
	opts.ColorScale.ScaleWithColor(clr)
	opts.LineSpacing = o.Size * 1.25
	switch o.Align {
	case alignCenter:
		opts.PrimaryAlign = textv2.AlignCenter
	case alignRight:
		opts.PrimaryAlign = textv2.AlignEnd
	}
	textv2.Draw(dst, s, textFace(o.Size, o.Weight), opts)
}

// vcenterY returns the line-box top y that vertically centers size/weight text in a boxH tall band starting at y.
func vcenterY(y, boxH int, size, weight float64) int {
	return y + (boxH-int(textHeight("Ay", size, weight)))/2
}

// alignBaseline returns the line-box top y that puts size/weight text on the
// same baseline as reference text already centered in the same band. Box
// centering is size-relative, so a smaller run of text centered on its own
// sits a pixel or two above a larger one beside it; sharing a baseline keeps
// a row's label and its value on one line.
func alignBaseline(y, boxH int, size, weight float64, refSize, refWeight float64) int {
	delta := textFace(refSize, refWeight).Metrics().HAscent - textFace(size, weight).Metrics().HAscent
	return vcenterY(y, boxH, refSize, refWeight) + int(math.Round(delta))
}

// ellipsizeText shortens s to fit maxW on one line, ending with an ellipsis when text had to be dropped.
func ellipsizeText(s string, maxW, size, weight float64) string {
	if maxW <= 0 || textWidth(s, size, weight) <= maxW {
		return s
	}
	const ell = "…"
	ellW := textWidth(ell, size, weight)
	runes := []rune(s)
	for len(runes) > 0 {
		runes = runes[:len(runes)-1]
		cand := strings.TrimRight(string(runes), " ")
		if textWidth(cand, size, weight)+ellW <= maxW {
			return cand + ell
		}
	}
	return ell
}

// wrapText splits s into lines that each fit within maxW according to measure. When a line break is added, trailing short words (<= 3 runes) are carried to the next line, and trailing separator punctuation (:, -, –, —) is stripped.
func wrapText(s string, maxW float64, measure func(string) float64) []string {
	if s == "" || maxW <= 0 || measure(s) <= maxW {
		return []string{s}
	}
	words := strings.Fields(s)
	if len(words) == 0 {
		return []string{s}
	}

	var lines []string
	var cur []string

	for i := 0; i < len(words); i++ {
		w := words[i]
		candidate := w
		if len(cur) > 0 {
			candidate = strings.Join(cur, " ") + " " + w
		}
		if measure(candidate) <= maxW {
			cur = append(cur, w)
			continue
		}
		if len(cur) > 0 {
			// Carry trailing short words (<= 3 runes) to the next line and drop
			// trailing separator tokens so lines don't end on articles/prepositions.
			var carried []string
			for len(cur) > 1 {
				last := cur[len(cur)-1]
				stripped := strings.TrimRight(last, ":-–—")
				if stripped == "" {
					cur = cur[:len(cur)-1]
					continue
				}
				if len([]rune(stripped)) <= 3 {
					carried = append(carried, last)
					cur = cur[:len(cur)-1]
					continue
				}
				break
			}
			line := strings.TrimRight(strings.Join(cur, " "), " :-–—")
			if line == "" {
				line = strings.Join(cur, " ")
			}
			lines = append(lines, line)
			cur = nil

			if len(carried) > 0 {
				// Re-insert carried words (reversed back to original order) before w.
				for j, k := 0, len(carried)-1; j < k; j, k = j+1, k-1 {
					carried[j], carried[k] = carried[k], carried[j]
				}
				words = append(words[:i], append(carried, words[i:]...)...)
				i--
				continue
			}
		}
		// Single word wider than maxW: split by runes so it still fits.
		if measure(w) > maxW {
			part := ""
			for _, r := range w {
				next := part + string(r)
				if part != "" && measure(next) > maxW {
					if trimmed := strings.TrimRight(part, " :-–—"); trimmed != "" {
						lines = append(lines, trimmed)
					} else {
						lines = append(lines, part)
					}
					part = string(r)
				} else {
					part = next
				}
			}
			if part != "" {
				cur = []string{part}
			}
		} else {
			cur = []string{w}
		}
	}
	if len(cur) > 0 {
		lines = append(lines, strings.Join(cur, " "))
	}
	if len(lines) == 0 {
		return []string{s}
	}
	return lines
}

// Auto-scroll pacing for help text: hold the opening lines long enough to
// start reading, then advance one line per step. A step of 2.5s is a
// comfortable pace for the ~50-character lines core help strings produce.
const (
	autoScrollHold = 2 * time.Second
	autoScrollStep = 2500 * time.Millisecond
)

// AutoScrollOptions styles one auto-scrolling text block. Zero fields fall
// back to small muted text and the default pacing.
type AutoScrollOptions struct {
	Size   float64
	Weight float64
	Color  color.RGBA
	Hold   time.Duration // initial pause on the opening lines
	Step   time.Duration // how long each further line stays before scrolling on
}

// autoScrollLine returns the first line shown at elapsed for a wrapped block of lineCount lines with visible lines on screen. It holds at the start, then steps one line per step, rolling over to the beginning after the last line so the whole text can be read in a loop.
func autoScrollLine(lineCount, visible int, elapsed, hold, step time.Duration) int {
	if visible < 1 || lineCount <= visible {
		return 0
	}
	pages := lineCount - visible + 1
	if elapsed < hold || step <= 0 {
		return 0
	}
	return (int((elapsed-hold)/step) + 1) % pages
}

// drawAutoScrollText wraps text to r and draws the visible lines, starting at the top and scrolling up one line at a time so long help strings can be read without a separate screen. elapsed is measured from when the text appeared.
func drawAutoScrollText(dst *ebiten.Image, r image.Rectangle, text string, elapsed time.Duration, o AutoScrollOptions) {
	if r.Dx() <= 0 || r.Dy() <= 0 || text == "" {
		return
	}
	if o.Size == 0 {
		o.Size = textSmall
	}
	if o.Weight == 0 {
		o.Weight = weightRegular
	}
	if o.Color == (color.RGBA{}) {
		o.Color = theme.textMuted
	}
	if o.Hold == 0 {
		o.Hold = autoScrollHold
	}
	if o.Step == 0 {
		o.Step = autoScrollStep
	}
	lines := wrapText(text, float64(r.Dx()), func(s string) float64 {
		return textWidth(s, o.Size, o.Weight)
	})
	lineH := int(math.Round(o.Size * 1.25)) // matches drawText's LineSpacing
	visible := max(1, r.Dy()/lineH)
	start := autoScrollLine(len(lines), visible, elapsed, o.Hold, o.Step)
	y := r.Min.Y + max(0, (r.Dy()-visible*lineH)/2)
	for i := 0; i < visible && start+i < len(lines); i++ {
		drawText(dst, lines[start+i], float64(r.Min.X), float64(y+i*lineH),
			TextOptions{Size: o.Size, Weight: o.Weight, Color: o.Color})
	}
}

//go:embed icons
var iconFS embed.FS

// IconName names one vendored Lucide glyph (plus the hand-drawn cartridge
// emblem).
type IconName string

const (
	IconWifi               IconName = "wifi"
	IconWifiOff            IconName = "wifi-off"
	IconBluetooth          IconName = "bluetooth"
	IconBluetoothOff       IconName = "bluetooth-off"
	IconBluetoothConnected IconName = "bluetooth-connected"
	IconBattery            IconName = "battery"
	IconBatteryLow         IconName = "battery-low"
	IconBatteryMedium      IconName = "battery-medium"
	IconBatteryFull        IconName = "battery-full"
	IconBatteryCharging    IconName = "battery-charging"
	IconVolume             IconName = "volume-2"
	IconSun                IconName = "sun-medium"
	IconChevronLeft        IconName = "chevron-left"
	IconChevronRight       IconName = "chevron-right"
	IconChevronDown        IconName = "chevron-down"
	IconBookmark           IconName = "bookmark"
	IconTrophy             IconName = "trophy"
	IconCheck              IconName = "check"
	IconCartridge          IconName = "cartridge"
	IconBackspace          IconName = "delete"
	IconShift              IconName = "arrow-big-up"
	IconArrowDown          IconName = "arrow-big-down"
	IconArrowLeft          IconName = "arrow-big-left"
	IconArrowRight         IconName = "arrow-big-right"
	IconSymbols            IconName = "hash"
	IconLetters            IconName = "case-sensitive"
	IconKey                IconName = "key-round"
	IconSignalLow          IconName = "signal-low"
	IconSignalMedium       IconName = "signal-medium"
	IconSignalHigh         IconName = "signal-high"
)

// batteryIcon picks the status-bar battery glyph for a charge level.
func batteryIcon(percent int, charging bool) IconName {
	if charging {
		return IconBatteryCharging
	}
	switch {
	case percent < 15:
		return IconBattery
	case percent < 45:
		return IconBatteryLow
	case percent < 80:
		return IconBatteryMedium
	default:
		return IconBatteryFull
	}
}

// signalIcon picks the Wi-Fi strength glyph for a dBm*100 reading (iwd reports -6500 for -65 dBm), bucketed into weak/medium/strong.
func signalIcon(signal int16) IconName {
	switch {
	case signal >= -6000:
		return IconSignalHigh
	case signal >= -7000:
		return IconSignalMedium
	default:
		return IconSignalLow
	}
}

// IconOptions styles one drawIcon call; a zero Color falls back to theme.text.
type IconOptions struct {
	Color color.RGBA
}

type iconKey struct {
	name IconName
	size int
}

var iconSprites = newCache[iconKey, *ebiten.Image](0)

// iconSprite rasterizes one Lucide SVG at size×size as white-on-transparent glyphs, tinted at draw time so themes never re-rasterize.
func iconSprite(name IconName, size int) *ebiten.Image {
	if img, ok := iconSprites.get(iconKey{name, size}); ok {
		return img
	}
	data, err := iconFS.ReadFile("icons/" + string(name) + ".svg")
	if err != nil {
		return nil // unknown glyph: draw nothing
	}
	icon, err := oksvg.ReadReplacingCurrentColor(bytes.NewReader(data), "#FFFFFF")
	if err != nil {
		return nil
	}
	icon.SetTarget(0, 0, float64(size), float64(size))
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	sc := rasterx.NewScannerGV(size, size, img, img.Bounds())
	icon.Draw(rasterx.NewDasher(size, size, sc), 1)
	sprite := ebiten.NewImageFromImage(img)
	iconSprites.put(iconKey{name, size}, sprite)
	return sprite
}

// drawIcon draws a glyph centered in r.
func drawIcon(dst *ebiten.Image, name IconName, r image.Rectangle, o IconOptions) {
	size := min(r.Dx(), r.Dy())
	if size <= 0 {
		return
	}
	sprite := iconSprite(name, size)
	if sprite == nil {
		return
	}
	clr := o.Color
	if clr == (color.RGBA{}) {
		clr = theme.text
	}
	var opts ebiten.DrawImageOptions
	opts.Filter = ebiten.FilterLinear
	opts.ColorScale.ScaleWithColor(clr)
	opts.GeoM.Translate(float64(r.Min.X+(r.Dx()-size)/2), float64(r.Min.Y+(r.Dy()-size)/2))
	dst.DrawImage(sprite, &opts)
}

// --- Image utilities ---

// fitRect returns the uniform scale and centered top-left offset that place a srcW×srcH image in an availW×availH box: fitContain letterboxes, fitCover crops the overflow.
func fitRect(srcW, srcH, availW, availH int, fit imageFit) (scale float64, x, y int) {
	w, h := float64(availW)/float64(srcW), float64(availH)/float64(srcH)
	scale = min(w, h)
	if fit == fitCover {
		scale = max(w, h)
	}
	return scale, (availW - int(float64(srcW)*scale)) / 2, (availH - int(float64(srcH)*scale)) / 2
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

// decodeFirstImage returns the first candidate path that reads and decodes, nil when none does.
func decodeFirstImage(paths []string) image.Image {
	for _, p := range paths {
		if img, err := decodeImageFile(p); err == nil {
			return img
		}
	}
	return nil
}

// decodeImageBytes decodes an in-memory image.
func decodeImageBytes(data []byte) (image.Image, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}
	return img, nil
}

// ebitenImage uploads a decoded image as a texture, nil-safe.
func ebitenImage(img image.Image) *ebiten.Image {
	if img == nil {
		return nil
	}
	return ebiten.NewImageFromImage(img)
}

func isBlackImage(img image.Image) bool {
	for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
		for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			if r != 0 || g != 0 || b != 0 {
				return false
			}
		}
	}
	return true
}

// --- Input helpers ---

// moveCursor advances cursor by the pressed prev/next buttons, rolling over at either end of count entries. prev and next are DeviceIDJoypad* indices: lists pass Up/Down, the OSK's columns pass Left/Right.
func moveCursor(cursor int, pressed uint32, count int, prev, next uint32) int {
	if count <= 0 {
		return cursor
	}
	if pressed&(1<<prev) != 0 {
		cursor = (cursor - 1 + count) % count
	}
	if pressed&(1<<next) != 0 {
		cursor = (cursor + 1) % count
	}
	return cursor
}

// scrollWindow returns the row window [start, start+maxRows) of a list viewH tall with rowH rows, keeping cursor visible.
func scrollWindow(cursor, viewH, rowH int) (start, maxRows int) {
	maxRows = max(1, viewH/rowH)
	start = max(0, cursor-maxRows+1)
	return start, maxRows
}

// --- Dispatcher ---

// dispatcher marshals work posted by background workers onto the UI
// goroutine: post queues fn, drain applies everything queued since the last
// drain. The menu, the browser and the app each own one.
type dispatcher struct {
	ch chan func()
}

func newDispatcher() dispatcher {
	return dispatcher{ch: make(chan func(), 16)}
}

// post schedules fn to run on the next drain.
func (d *dispatcher) post(fn func()) {
	d.ch <- fn
}

// drain applies the functions posted since the last call.
func (d *dispatcher) drain() {
	for {
		select {
		case fn := <-d.ch:
			fn()
		default:
			return
		}
	}
}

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

// drawStatusLine paints a transient status message along the bottom edge in
// the slot the key hints would otherwise occupy.
func drawStatusLine(dst *ebiten.Image, h int, s string) {
	drawText(dst, s, 16, float64(h-26), TextOptions{Size: textSmall, Color: theme.textMuted})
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

// dialog is the shared blocking modal: a title, a body and stacked actions.
// It is a MenuList in ListDialog clothing, so it draws and navigates through
// the same path as every other list.
type dialog struct {
	MenuList
	onAnswer func(choice int) // runs with the focused action index when it closes
}

// newDialog builds a dialog from its title, body and action labels.
func newDialog(title, body string, actions ...string) dialog {
	ml := MenuList{title: title, body: body, kind: ListDialog}
	d := dialog{MenuList: ml}
	d.setActions(actions)
	return d
}

// setActions replaces the action rows.
func (d *dialog) setActions(actions []string) {
	items := make([]MenuItem, len(actions))
	for i, a := range actions {
		items[i] = MenuItem{name: a}
	}
	d.SetItems(items)
}

// Body replaces the dialog's message.
func (d *dialog) Body(body string) *dialog { d.body = body; return d }

// update classifies one input poll through the shared list path and reports it
// as a dialog event. A and Start confirm the focused action, arrows move
// between actions, and B cancels onto the last one.
func (d *dialog) update(pressed uint32) dialogEvent {
	ev, moved := d.Update(pressed)
	switch {
	case ev == listConfirm:
		return dialogConfirmed
	case moved:
		return dialogMoved
	case pressed&(1<<DeviceIDJoypadB) != 0:
		d.sel = max(0, len(d.items)-1)
		return dialogCancelled
	}
	return dialogNone
}

// draw renders the modal.
func (d *dialog) draw(dst *ebiten.Image) { drawDialog(dst, &d.MenuList) }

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

// HardwareNotice describes one physical setting change — volume, brightness —
// as the single progress pill both are drawn with, in the corner they share.
// Volume and brightness are the same affordance with a different icon and
// range, so one constructor keeps them from drifting into different corners.
func HardwareNotice(icon IconName, title string, value, max int) NoticeOptions {
	return NoticeOptions{
		Icon:      icon,
		Title:     title,
		Value:     value,
		Max:       max,
		Placement: noticeTopRight,
	}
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
	// The readout is sized for the widest it can get, not for the digits it
	// happens to show, so the pill does not jump while the user holds the key.
	pctW := int(textWidth("100%", textSmall, weightRegular))
	pillW := 14 + iconSize + 10 + barW + 12 + pctW + 16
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
