// ui.go draws everything the shell shows, and nothing else: text, surfaces,
// icons, rows, bars, the list and grid renderers, the OSD and the status bar.
// Screens describe rows and pages (list.go, menus.go, dialogs.go); this file
// decides how a row, a page and a notice look.
package shell

import (
	"bytes"
	"embed"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jheronimus/minime/launcher/platform"

	"github.com/hajimehoshi/ebiten/v2"
	textv2 "github.com/hajimehoshi/ebiten/v2/text/v2"
	"github.com/hajimehoshi/ebiten/v2/vector"
	"github.com/srwiley/oksvg"
	"github.com/srwiley/rasterx"
)

// --- Palette ---

// The palette is fixed: the DMG-inspired warm neutrals from the design doc,
// one accent, one muted text tone. Every element reads these, so there is no
// second way to colour anything.
var (
	theme = struct {
		bg           color.RGBA // canvas behind everything
		surface      color.RGBA // cards, pills, dialogs
		surfaceMuted color.RGBA // secondary pills, tracks, keycaps
		border       color.RGBA
		text         color.RGBA
		textMuted    color.RGBA
		accent       color.RGBA
		onAccent     color.RGBA
		shadow       color.RGBA // drop-shadow tint under floating surfaces
	}{
		bg:           color.RGBA{0xED, 0xEB, 0xE4, 0xFF},
		surface:      color.RGBA{0xFA, 0xF9, 0xF5, 0xFF},
		surfaceMuted: color.RGBA{0xE8, 0xE5, 0xDB, 0xFF},
		border:       color.RGBA{0xD8, 0xD5, 0xC9, 0xFF},
		text:         color.RGBA{0x17, 0x18, 0x1C, 0xFF},
		textMuted:    color.RGBA{0x87, 0x8E, 0x98, 0xFF},
		accent:       color.RGBA{0xBA, 0x29, 0x6C, 0xFF},
		onAccent:     color.RGBA{0xFF, 0xFF, 0xFF, 0xFF},
		shadow:       color.RGBA{0x17, 0x18, 0x1C, 0x30},
	}
)

// overlay is the canvas tone the full-screen menu dims the frame behind with.
func overlay() color.RGBA {
	c := theme.bg
	c.A = 0xEE
	return c
}

// Palette is the fixed palette the shell draws with; the pre-Ebiten splash
// reads it so the boot screen and the launcher agree.
var Palette = struct {
	BG, Surface, SurfaceMuted, Border, Text, TextMuted, Accent color.RGBA
}{
	BG:           theme.bg,
	Surface:      theme.surface,
	SurfaceMuted: theme.surfaceMuted,
	Border:       theme.border,
	Text:         theme.text,
	TextMuted:    theme.textMuted,
	Accent:       theme.accent,
}

// Type scale and weights the splash shares with the launcher.
const (
	TextTitle      = textTitle
	TextBody       = textBody
	TextSmall      = textSmall
	TextTiny       = textTiny
	WeightRegular  = weightRegular
	WeightSemiBold = weightSemiBold
	WeightBold     = weightBold
)

// --- Design units ---

// designHeight is the screen height, in design units, the interface is laid
// out on. Screens work in these units; the primitives below map them to the
// output's pixel grid, so a 720p TV gets the same composition rasterized at
// 1.5× instead of a 480p bitmap enlarged, and any panel resolution works.
const designHeight = 480

// DesignScale returns the factor that maps design units to pixels on an output
// h pixels tall.
func DesignScale(h int) float64 {
	if h <= 0 {
		return 1
	}
	return float64(h) / designHeight
}

// DesignSize returns the design-unit canvas of an output w×h pixels: as tall as
// the design and as wide as the output's aspect makes it.
func DesignSize(w, h int) (int, int) {
	if h <= 0 {
		return w, h
	}
	return int(math.Round(float64(w) / DesignScale(h))), designHeight
}

// scaleOf returns dst's design-unit scale.
func scaleOf(dst *ebiten.Image) float32 {
	return float32(DesignScale(dst.Bounds().Dy()))
}

// pixelRect maps a design-unit rectangle to dst's pixels.
func pixelRect(dst *ebiten.Image, r image.Rectangle) image.Rectangle {
	s := DesignScale(dst.Bounds().Dy())
	return image.Rect(
		int(math.Round(float64(r.Min.X)*s)), int(math.Round(float64(r.Min.Y)*s)),
		int(math.Round(float64(r.Max.X)*s)), int(math.Round(float64(r.Max.Y)*s)),
	)
}

// --- Media ---

// Media is the artwork a row or a screen carries. Both are optional.
type Media struct {
	Image *ebiten.Image // screenshot, box art or savestate thumbnail
	Logo  *ebiten.Image // scraped title logo drawn over Image
}

// imageFit selects how an image fills its box.
type imageFit uint8

const (
	fitCover imageFit = iota
	fitContain
	fitStretch
)

// fitRect returns the uniform scale and centered top-left offset that place a
// srcW×srcH image in an availW×availH box.
func fitRect(srcW, srcH, availW, availH int, fit imageFit) (scale float64, x, y int) {
	w, h := float64(availW)/float64(srcW), float64(availH)/float64(srcH)
	scale = min(w, h)
	if fit == fitCover {
		scale = max(w, h)
	}
	return scale, (availW - int(float64(srcW)*scale)) / 2, (availH - int(float64(srcH)*scale)) / 2
}

// --- Rows ---

// row is one line of a list: the label, an optional right-aligned value and
// the closures that give it behaviour. A row carries its own behaviour, so no
// caller switches on what a row means.
type row struct {
	name        string
	value       string     // right-aligned secondary text
	valueIcons  []IconName // glyphs before the value, keyed first
	media       Media      // artwork for the game list
	checked     bool       // radio state drawn before the name
	chevron     bool       // value › — the row leads somewhere
	destructive bool       // accent label (Quit, Power off)
	fixed       bool       // pinned above the scroll window

	open    func() Signal
	cycle   func(dir int)
	aux     func()
	focus   func()
	preview func(dst *ebiten.Image, r image.Rectangle)

	hints []barItem // footer hints while this row is focused
}

// --- List ---

// List is one screen: a heading, the rows it shows and the cursor over them.
// It is the model for every text list; the game list has its own renderer.
type Page struct {
	title    string
	subtitle string
	media    Media // the screen's own header art (game editor)
	empty    string
	footer   TextBlock // help text painted in a reserved band

	items []row
	sel   int // selected row
	start int // first row of the scroll window
}

// SetItems swaps the rows and keeps the cursor and window in range.
func (l *Page) SetItems(items []row) {
	l.items = items
	l.sel = min(l.sel, max(0, len(items)-1))
	l.start = 0
}

// Selected returns the focused row, or the zero row for an empty list.
func (l *Page) Selected() row {
	if len(l.items) == 0 {
		return row{}
	}
	return l.items[l.sel]
}

// Cursor returns the focused row index.
func (l *Page) Cursor() int { return l.sel }

// FocusedHints returns the footer hints the focused row advertises.
func (l *Page) FocusedHints() []barItem {
	if len(l.items) == 0 {
		return nil
	}
	return l.items[l.sel].hints
}

// Reset returns the cursor to the top — page entry does this.
func (l *Page) Reset() { l.sel, l.start = 0, 0 }

// Update consumes an edge+repeat button mask and classifies what happened.
func (l *Page) Update(pressed uint32) (ev listEventKind, moved bool) {
	if len(l.items) == 0 {
		return listNone, false
	}
	prev := l.sel
	l.sel = moveCursor(l.sel, pressed, len(l.items), platform.DeviceIDJoypadUp, platform.DeviceIDJoypadDown)
	moved = l.sel != prev
	switch {
	case pressed&(1<<platform.DeviceIDJoypadLeft) != 0:
		return listLeft, moved
	case pressed&(1<<platform.DeviceIDJoypadRight) != 0:
		return listRight, moved
	case pressed&(1<<platform.DeviceIDJoypadA|1<<platform.DeviceIDJoypadStart) != 0:
		return listConfirm, moved
	case pressed&(1<<platform.DeviceIDJoypadX|1<<platform.DeviceIDJoypadY|
		1<<platform.DeviceIDJoypadL|1<<platform.DeviceIDJoypadR|
		1<<platform.DeviceIDJoypadL2|1<<platform.DeviceIDJoypadR2|
		1<<platform.DeviceIDJoypadL3|1<<platform.DeviceIDJoypadR3|
		1<<platform.DeviceIDJoypadSelect) != 0:
		return listAux, moved
	}
	return listNone, moved
}

// Draw renders the visible rows of l into r.
func (l *Page) Draw(dst *ebiten.Image, r image.Rectangle) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	if len(l.items) == 0 {
		drawEmptyState(dst, r, l.empty)
		return
	}
	if l.footer.Text != "" {
		band := r
		band.Min.Y = band.Max.Y - 40
		t := l.footer
		if t.AutoScroll {
			drawAutoScrollText(dst, band, t.Text, time.Since(t.Since))
		} else {
			drawWrappedText(dst, image.Rect(band.Min.X, band.Min.Y+2, band.Max.X, band.Max.Y), t.Text,
				TextOptions{Size: textSmall, Color: theme.textMuted})
		}
		r.Max.Y -= 40
	}

	pitch := 46
	fixed := 0
	for fixed < len(l.items) && l.items[fixed].fixed {
		fixed++
	}
	paint := func(i, y int) {
		drawRow(dst, image.Rect(r.Min.X, y, r.Max.X, y+40), l.items[i], i == l.sel, rowStyle{})
	}

	for i := range fixed {
		paint(i, r.Min.Y+i*pitch)
	}
	rest := image.Rect(r.Min.X, r.Min.Y+fixed*pitch, r.Max.X, r.Max.Y)
	rel := max(0, l.sel-fixed)
	start, maxRows := scrollWindow(rel, rest.Dy(), pitch)
	l.start = start
	for j := start; j < len(l.items)-fixed && j-start < maxRows; j++ {
		paint(fixed+j, rest.Min.Y+(j-start)*pitch)
	}
}

// listEventKind reports what one input poll did to a list.
type listEventKind uint8

const (
	listNone    listEventKind = iota
	listConfirm               // A or Start on the focused row
	listLeft                  // ◀ on the focused row
	listRight                 // ▶ on the focused row
	listAux                   // X/Y/L/R/Select — the host inspects pressed
)

// rowStyle is how one row is painted. A filled row sits inside a card; an
// unfilled one is a full-screen menu row.
type rowStyle struct {
	filled bool
}

// drawRow paints one row into r. The same routine renders list rows, card
// rows and dialog action buttons.
func drawRow(dst *ebiten.Image, r image.Rectangle, it row, sel bool, st rowStyle) {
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
	DrawSurface(dst, r, SurfaceOptions{Radius: RadiusPill, Fill: fill})

	nameColor, valueColor := theme.text, theme.textMuted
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

	// The label breaks inside the column the value leaves it, so a long name
	// never runs under the value or past the row's edge.
	vx := r.Max.X - padX
	valueW := 0
	if it.value != "" {
		valueW = int(TextWidth(it.value, textSmall, weightRegular)) + 4
	}
	vx -= valueW + len(it.valueIcons)*22
	nameR := image.Rect(x, r.Min.Y, max(x, vx-8), r.Max.Y)
	drawWrappedText(dst, nameR, it.name, TextOptions{Size: size, Weight: weight, Color: nameColor})

	if it.value != "" {
		if it.chevron {
			drawIcon(dst, IconChevronRight, image.Rect(vx-12, rc-6, vx, rc+6), valueColor)
			vx -= 16
		}
		// The value sits on the label's baseline, not on its own box center.
		DrawText(dst, it.value, float64(r.Max.X-padX),
			float64(alignBaseline(r.Min.Y, h, textSmall, weightRegular, size, weight)),
			TextOptions{Size: textSmall, Color: valueColor, Align: AlignRight})
	}
	ix := r.Max.X - padX - valueW
	for _, icon := range slices.Backward(it.valueIcons) {
		drawIcon(dst, icon, image.Rect(ix-18, rc-9, ix, rc+9), valueColor)
		ix -= 22
	}
}

// drawEmptyState paints the centered empty-state message: a title line and an
// optional muted detail line.
func drawEmptyState(dst *ebiten.Image, r image.Rectangle, msg string) {
	if msg == "" {
		return
	}
	title, detail, _ := strings.Cut(msg, "\n")
	if detail == "" {
		DrawText(dst, title, float64(r.Min.X), float64(vcenterY(r.Min.Y, r.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.textMuted})
		return
	}
	// Title over detail, the block centered as a whole.
	const titleSize, detailSize, gap = textTitle + 6, textBody, 8
	titleH := int(TextHeight(title, titleSize, weightSemiBold))
	detailH := int(TextHeight(detail, detailSize, weightRegular))
	cx := float64(r.Min.X + r.Dx()/2)
	y := float64(r.Min.Y + (r.Dy()-titleH-gap-detailH)/2)
	DrawText(dst, title, cx, y, TextOptions{Size: titleSize, Weight: weightSemiBold, Color: theme.text, Align: AlignCenter})
	DrawText(dst, detail, cx, y+float64(titleH+gap),
		TextOptions{Size: detailSize, Color: theme.textMuted, Align: AlignCenter})
}

// TextBlock is a block of text a list reserves a band for and paints under its
// rows: plain static text, or text scrolling a line at a time.
type TextBlock struct {
	Text       string
	AutoScroll bool      // scroll long text a line at a time
	Since      time.Time // when the text appeared, for the scroll clock
}

// Card rows and the progress bar share one height and pitch across every
// modal surface, so the game editor and the dialogs look and scroll alike.
const (
	cardRowH     = 36
	cardPitch    = 44
	progressBarH = 16
)

// modalCard is the shared floating-card chrome every modal and editor uses:
// optional header art, wrapped title and subtitle, a rule, a caller-drawn
// body and an optional footer note. It is the one modal surface in the shell,
// so a confirmation, the OTA flow and the game editor look alike.
type modalCard struct {
	title    string
	subtitle string
	media    Media
	note     string
	panelW   int
	bodyH    int
	showArt  bool // reserve the art column even when media is empty (editor placeholder)
	drawBody func(dst *ebiten.Image, r image.Rectangle)
}

// drawModalCard measures the header and note, centers the panel and paints the
// shared chrome around c.drawBody. It returns the panel and body rectangles.
func drawModalCard(dst *ebiten.Image, c modalCard) (panel, body image.Rectangle) {
	const (
		inset      = 16
		artSize    = 52
		titleLineH = 24
		subLineH   = 20
		noteH      = 26
	)
	w, h := DesignSize(dst.Bounds().Dx(), dst.Bounds().Dy())

	titleX, titleW := 20, c.panelW-40
	if c.showArt {
		titleX, titleW = 88, c.panelW-20-88
	}
	var titleLines []string
	if c.title != "" {
		titleLines = TextLines(c.title, float64(titleW), textTitle, weightSemiBold)
		if len(titleLines) > 2 {
			titleLines = titleLines[:2]
		}
	}
	var subLines []string
	if c.subtitle != "" {
		subLines = TextLines(c.subtitle, float64(titleW), textSmall, weightRegular)
	}
	titleH := len(titleLines) * titleLineH
	subH := len(subLines) * subLineH
	artH := 0
	if c.showArt {
		artH = artSize
	}
	headerH := 16 + max(artH, titleH) + subH + 12
	panelH := headerH + c.bodyH + 12
	if c.note != "" {
		panelH += noteH
	}
	x, y := (w-c.panelW)/2, (h-panelH)/2
	panel = image.Rect(x, y, x+c.panelW, y+panelH)
	drawPanel(dst, panel)

	if c.showArt {
		drawMedia(dst, image.Rect(x+20, y+16, x+20+artSize, y+16+artSize), c.media, c.title, "", false, logoTopCarousel)
	}
	tx := x + titleX
	ty := y + 16
	for _, line := range titleLines {
		DrawText(dst, line, float64(tx), float64(ty), TextOptions{Size: textTitle, Weight: weightSemiBold})
		ty += titleLineH
	}
	if len(subLines) > 0 {
		ty = y + 16 + titleH
		for _, line := range subLines {
			DrawText(dst, line, float64(tx), float64(ty), TextOptions{Size: textSmall, Color: theme.textMuted})
			ty += subLineH
		}
	}
	DrawSurface(dst, image.Rect(x+20, y+headerH-9, x+c.panelW-20, y+headerH-8), SurfaceOptions{Fill: theme.border})

	body = image.Rect(x+inset, y+headerH, x+c.panelW-inset, y+panelH-12)
	if c.note != "" {
		body.Max.Y -= noteH
	}
	if c.drawBody != nil {
		c.drawBody(dst, body)
	}
	if c.note != "" {
		drawWrappedText(dst, image.Rect(body.Min.X+4, y+panelH-12-24, body.Max.X, y+panelH-12), c.note,
			TextOptions{Size: textSmall, Color: theme.textMuted})
	}
	return panel, body
}

// drawCard floats the page as a focused card over the frame behind it: header
// art with the title and subtitle, then the rows.
func (l *Page) drawCard(dst *ebiten.Image) {
	rows := max(1, len(l.items))
	drawModalCard(dst, modalCard{
		title:    l.title,
		subtitle: l.subtitle,
		media:    l.media,
		note:     l.footer.Text,
		panelW:   420,
		bodyH:    rows * cardPitch,
		showArt:  true,
		drawBody: func(dst *ebiten.Image, body image.Rectangle) {
			// Rows scroll inside the card when there are more than fit.
			start, maxRows := scrollWindow(l.sel, body.Dy(), cardPitch)
			l.start = start
			for i := start; i < len(l.items) && i-start < maxRows; i++ {
				ty := body.Min.Y + (i-start)*cardPitch
				drawRow(dst, image.Rect(body.Min.X, ty, body.Max.X, ty+cardRowH), l.items[i], i == l.sel, rowStyle{filled: true})
			}
		},
	})
}

// --- The game list ---

// drawCarousel paints the centre card and its two neighbours, gliding from
// the cursor it last sat on.
func drawCarousel(dst *ebiten.Image, r image.Rectangle, items []row, glide float64, sel int) {
	const gap = 48
	cardW, cardH := r.Dx()*68/100, r.Dy()*70/100
	unit := cardW + gap
	cx := r.Min.X + (r.Dx()-cardW)/2
	cardY := r.Min.Y + r.Dy()*15/100

	base := int(math.Round(glide))
	for off := -1; off <= 1; off++ {
		i := base + off
		if i < 0 || i >= len(items) {
			continue
		}
		x := cx + int((float64(i)-glide)*float64(unit))
		drawMedia(dst, image.Rect(x, cardY, x+cardW, cardY+cardH), items[i].media, items[i].name, "", i == sel, logoTopCarousel)
	}
}

// drawGrid paints one page of the TV grid, three cards per row.
func drawGrid(dst *ebiten.Image, r image.Rectangle, items []row, sel int) {
	r = gridBounds(r.Dx(), r.Dy())
	cellW, cellH := r.Dx()/gridColumns, r.Dy()/gridRows
	per := gridColumns * gridRows
	start := (sel / per) * per
	for i := start; i < min(len(items), start+per); i++ {
		j := i - start
		x := r.Min.X + (j%gridColumns)*cellW
		y := r.Min.Y + (j/gridColumns)*cellH
		cell := image.Rect(x+7, y+7, x+cellW-7, y+cellH-7)
		drawMedia(dst, cell, items[i].media, items[i].name, "", i == sel, logoTopGrid)
	}
}

// gridTrayBand is the strip along the top edge the status tray occupies. The
// tray is drawn in the same logical canvas as the cards, so a grid that starts
// at the top edge runs underneath it.
const gridTrayBand = 50

// gridBounds insets a view for the TV card grid: the status tray along the top,
// the key-hint band along the bottom and an even margin around the cards.
func gridBounds(w, h int) image.Rectangle {
	return image.Rect(0, gridTrayBand, w, h-54).Inset(22)
}

// logoTop is where a card's wheel logo starts, as a percentage of card height.
// The handheld carousel shows a tall card where the art matters most, so the
// wheel takes the lower part; the TV grid sizes its cells by columns and rows,
// so the default leaves the wheel too small to read across a room.
const (
	logoTopCarousel = 55
	logoTopGrid     = 22
)

// drawMedia paints artwork into r: the image cropped to fill, the logo
// centered over it, and the caption pill along the bottom. With no art it
// paints a titled card, so an unscraped library still reads as a library.
func drawMedia(dst *ebiten.Image, r image.Rectangle, m Media, title, caption string, focused bool, logoTop int) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	radius := radiusThumb
	if r.Dy() >= 160 {
		radius = radiusCard
	}

	if m.Image == nil && m.Logo == nil {
		DrawSurface(dst, r, SurfaceOptions{Radius: radius, Fill: theme.surface, Border: theme.border, BorderW: 1})
		if title != "" {
			DrawText(dst, title, float64(r.Min.X+r.Dx()/2), float64(vcenterY(r.Min.Y, r.Dy(), textBody, weightRegular)),
				TextOptions{Size: textBody, Color: theme.textMuted, Align: AlignCenter})
		}
		drawFocusRing(dst, r, radius, focused)
		return
	}
	if m.Image != nil {
		drawArtwork(dst, m.Image, r, fitCover, ebiten.FilterLinear, radius, m.Logo == nil)
	}
	if m.Logo != nil {
		box := pixelRect(dst, image.Rect(r.Min.X+16, r.Min.Y+r.Dy()*logoTop/100, r.Max.X-16, r.Max.Y-16))
		b := m.Logo.Bounds()
		scale, ox, oy := fitRect(b.Dx(), b.Dy(), box.Dx(), box.Dy(), fitContain)
		op := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
		op.GeoM.Scale(scale, scale)
		op.GeoM.Translate(float64(box.Min.X+ox), float64(box.Min.Y+oy))
		dst.DrawImage(m.Logo, op)
	}
	// A wheel logo already names the game; a card without one keeps the title
	// over the scrim so art-only cards still read.
	if caption == "" && m.Logo == nil {
		caption = title
	}
	if caption != "" {
		const badgeH = 24
		w := int(TextWidth(caption, textSmall, weightRegular)) + 20
		x := r.Min.X + 12
		y := r.Max.Y - badgeH - 12
		DrawSurface(dst, image.Rect(x, y, x+w, y+badgeH), SurfaceOptions{Radius: RadiusPill, Fill: color.RGBA{20, 18, 16, 0xAA}})
		DrawText(dst, caption, float64(x+10), float64(vcenterY(y, badgeH, textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: theme.onAccent})
	}
	drawFocusRing(dst, r, radius, focused)
}

// drawFocusRing strokes the accent outline around the focused card.
func drawFocusRing(dst *ebiten.Image, r image.Rectangle, radius float32, focused bool) {
	if !focused {
		return
	}
	s := scaleOf(dst)
	var cs ebiten.ColorScale
	cs.ScaleWithColor(theme.accent)
	path := roundedPath((float32(r.Min.X)+1.5)*s, (float32(r.Min.Y)+1.5)*s, (float32(r.Dx())-3)*s, (float32(r.Dy())-3)*s, (radius-1.5)*s)
	vector.StrokePath(dst, path, &vector.StrokeOptions{Width: 3 * s, LineJoin: vector.LineJoinRound},
		&vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
}

// drawRadio paints a small radio indicator centered at (x, y).
func drawRadio(dst *ebiten.Image, x, y int, on, selected bool) {
	if on {
		fill := theme.accent
		check := theme.onAccent
		if selected {
			fill, check = theme.onAccent, theme.accent
		}
		DrawCircle(dst, float64(x+8), float64(y), 8, fill)
		drawIcon(dst, IconCheck, image.Rect(x, y-6, x+16, y+6), check)
		return
	}
	outline := theme.border
	if selected {
		outline = theme.onAccent
	}
	s := scaleOf(dst)
	vector.StrokeCircle(dst, float32(x+8)*s, float32(y)*s, 7*s, 2*s, outline, true)
}

// DrawCircle paints a filled circle centered at (x, y) with radius r; all
// three are design units.
func DrawCircle(dst *ebiten.Image, x, y, r float64, c color.RGBA) {
	s := scaleOf(dst)
	vector.FillCircle(dst, float32(x)*s, float32(y)*s, float32(r)*s, c, true)
}

// drawPageDots draws count round dots centered on centerX with the active one in accent.
func drawPageDots(dst *ebiten.Image, centerX, y, count, active int) {
	const dot = 5
	gap := 15
	if count > 16 {
		gap = 11
	}
	startX := centerX - count*gap/2 + dot/2
	cy := float64(y + dot/2)
	for i := range count {
		c := theme.border
		if i == active {
			c = theme.accent
		}
		DrawCircle(dst, float64(startX+i*gap), cy, float64(dot)/2, c)
	}
}

// --- Page chrome ---

// pageMarginX is the left inset of the full-screen heading and rows.
const pageMarginX = 28

// pageTrayReserve is the right-edge room kept clear of the heading for the
// status tray, so long titles ellipsize instead of running underneath it.
const pageTrayReserve = 190

// drawPageHeader paints the full-screen heading over the dimmed backdrop and
// returns the content column the page lays its rows into.
func drawPageHeader(dst *ebiten.Image, title string, bg color.RGBA) image.Rectangle {
	w, h := DesignSize(dst.Bounds().Dx(), dst.Bounds().Dy())
	dst.Fill(bg)
	const size, weight = textTitle + 6, weightBold
	DrawText(dst, ellipsizeText(title, float64(w-pageMarginX-pageTrayReserve), size, weight),
		float64(pageMarginX), 20, TextOptions{Size: size, Weight: weight, Color: theme.text})
	return image.Rect(pageMarginX, 64, w-pageMarginX, h-64)
}

// drawPanel paints the shared modal surface.
func drawPanel(dst *ebiten.Image, r image.Rectangle) {
	DrawSurface(dst, r, SurfaceOptions{Radius: radiusPanel, Fill: theme.surface, Shadow: true})
}

// --- Surfaces ---

// Corner radii shared across the design. RadiusPill selects the stadium
// (fully-rounded) shape used by rows, pills and toasts.
const (
	RadiusPill   float32 = -1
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

// DrawSurface fills and/or outlines a rounded rectangle.
func DrawSurface(dst *ebiten.Image, r image.Rectangle, o SurfaceOptions) {
	if o.Shadow {
		drawShadow(dst, r, o.Radius)
	}
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	radius := o.Radius
	if radius == RadiusPill {
		radius = float32(r.Dy()) / 2
	}
	s := scaleOf(dst)
	path := roundedPath(float32(r.Min.X)*s, float32(r.Min.Y)*s, float32(r.Dx())*s, float32(r.Dy())*s, radius*s)
	if o.Fill.A > 0 {
		var cs ebiten.ColorScale
		cs.ScaleWithColor(o.Fill)
		vector.FillPath(dst, path, &vector.FillOptions{}, &vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
	}
	if o.BorderW > 0 && o.Border.A > 0 {
		var cs ebiten.ColorScale
		cs.ScaleWithColor(o.Border)
		vector.StrokePath(dst, path, &vector.StrokeOptions{Width: o.BorderW * s, LineJoin: vector.LineJoinRound}, &vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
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

// drawShadow paints a soft drop shadow under r as three inset fills with
// decreasing reach and increasing opacity.
func drawShadow(dst *ebiten.Image, r image.Rectangle, radius float32) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	s := scaleOf(dst)
	layer := func(grow, dy, alpha float32) {
		clr := color.RGBA{theme.shadow.R, theme.shadow.G, theme.shadow.B,
			uint8(float32(theme.shadow.A) * alpha)}
		p := roundedPath((float32(r.Min.X)-grow)*s, (float32(r.Min.Y)-grow+dy)*s,
			(float32(r.Dx())+grow*2)*s, (float32(r.Dy())+grow*2)*s, (radius+grow)*s)
		var cs ebiten.ColorScale
		cs.ScaleWithColor(clr)
		vector.FillPath(dst, p, &vector.FillOptions{}, &vector.DrawPathOptions{AntiAlias: true, ColorScale: cs})
	}
	layer(10, 5, 0.30)
	layer(6, 3, 0.45)
	layer(3, 1, 0.65)
}

// drawProgressBar paints a progress track with an accent fill fraction.
func drawProgressBar(dst *ebiten.Image, r image.Rectangle, frac float64) {
	frac = max(0, min(1, frac))
	DrawSurface(dst, r, SurfaceOptions{Radius: RadiusPill, Fill: theme.surfaceMuted})
	if frac <= 0 {
		return
	}
	fw := max(r.Dy(), int(float64(r.Dx())*frac))
	DrawSurface(dst, image.Rect(r.Min.X, r.Min.Y, r.Min.X+fw, r.Max.Y), SurfaceOptions{Radius: RadiusPill, Fill: theme.accent})
}

// --- Render caches ---

// cache is a memo table for render assets. A max of 0 leaves the table
// unbounded — fine for keys drawn from a fixed set (fonts, masks, icons). A
// positive max bounds growth from dynamic keys: at the cap one entry goes.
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
// the next frame re-rasterize all of them.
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
// their card corners.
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
		lerp := func(a, b uint8) uint8 { return uint8(int(a) + (int(b)-int(a))*y/255) }
		img.SetNRGBA(0, y, color.NRGBA{lerp(top.R, bottom.R), lerp(top.G, bottom.G), lerp(top.B, bottom.B), lerp(top.A, bottom.A)})
	}
	sprite := ebiten.NewImageFromImage(img)
	gradientSprites.put(key, sprite)
	return sprite
}

// mediaKey identifies one composited card: the source artwork and the box it
// is drawn into. The source pointer is compared by identity, so forgetArt must
// be called the moment a slot's image is released.
type mediaKey struct {
	src    *ebiten.Image
	w, h   int
	radius float32
	fit    imageFit
	filter ebiten.Filter
	scrim  bool
}

var artCache = newCache[mediaKey, *ebiten.Image](16)

// forgetArt drops every composite built from src.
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
	// Composite on the output's pixel grid, not the design box: the card is
	// then a 1:1 blit of a physical-resolution mask and scrim.
	pr := pixelRect(dst, r)
	if pr.Dx() <= 0 || pr.Dy() <= 0 {
		return
	}
	rad := radius * scaleOf(dst)
	key := mediaKey{src, pr.Dx(), pr.Dy(), rad, fit, filter, scrim}
	content, ok := artCache.get(key)
	if !ok {
		content = ebiten.NewImage(pr.Dx(), pr.Dy())
		b := src.Bounds()
		opts := &ebiten.DrawImageOptions{Filter: filter}
		if fit == fitStretch {
			opts.GeoM.Scale(float64(pr.Dx())/float64(b.Dx()), float64(pr.Dy())/float64(b.Dy()))
		} else {
			scale, dx, dy := fitRect(b.Dx(), b.Dy(), pr.Dx(), pr.Dy(), fit)
			opts.GeoM.Scale(scale, scale)
			opts.GeoM.Translate(float64(dx), float64(dy))
		}
		content.DrawImage(src, opts)
		if scrim {
			// Fade the lower part of the artwork so the title stays legible.
			sprite := gradientSprite(color.RGBA{0, 0, 0, 0}, color.RGBA{0, 0, 0, 232})
			sb := sprite.Bounds()
			opts = &ebiten.DrawImageOptions{}
			opts.GeoM.Scale(float64(pr.Dx())/float64(sb.Dx()), float64(pr.Dy())/float64(sb.Dy()))
			content.DrawImage(sprite, opts)
		}
		content.DrawImage(roundedMask(pr.Dx(), pr.Dy(), rad), &ebiten.DrawImageOptions{Blend: ebiten.BlendDestinationIn})
		artCache.put(key, content)
	}
	opts := &ebiten.DrawImageOptions{}
	opts.GeoM.Translate(float64(pr.Min.X), float64(pr.Min.Y))
	dst.DrawImage(content, opts)
}

// --- Text ---

//go:embed fonts/Nunito.ttf
var fontTTF []byte

// UIFontData returns the embedded interface font; the boot package's CPU
// rasterizer parses it so splash text matches Ebiten's metrics.
func UIFontData() []byte { return fontTTF }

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

// TextAlign anchors a drawn string horizontally.
type TextAlign uint8

const (
	AlignLeft TextAlign = iota
	AlignCenter
	AlignRight
)

// TextOptions styles one DrawText call. Zero fields fall back to body-size,
// regular-weight theme text.
type TextOptions struct {
	Size   float64
	Weight float64
	Color  color.RGBA
	Align  TextAlign
}

// faceCache holds one face per size+weight. Ebiten's shaper and glyph atlas
// key their caches on face identity, so a stable face per style makes glyph
// rasterization a one-time cost.
var faceCache = newCache[[2]float64, *textv2.GoTextFace](0)

func TextFace(size, weight float64) *textv2.GoTextFace {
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
// rendered glyphs; a measurement leaves color and scale zero.
type textKey struct {
	s      string
	size   float64
	weight float64
	color  color.RGBA
	scale  float32
}

// textSprite is one shaped string: its measured size and, once drawn, the
// cached image. Measurement and raster share a cache because they share a key.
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
	key := textKey{s: s, size: size, weight: weight}
	if sp, ok := textCache.get(key); ok {
		return sp.w, sp.h
	}
	w, h := textv2.Measure(s, TextFace(size, weight), 0)
	textCache.put(key, &textSprite{w: w, h: h})
	return w, h
}

// TextWidth returns the rendered width of s.
func TextWidth(s string, size, weight float64) float64 {
	w, _ := textSize(s, size, weight)
	return w
}

// TextHeight returns the rendered line height of s.
func TextHeight(s string, size, weight float64) float64 {
	_, h := textSize(s, size, weight)
	return h
}

// labelPad keeps anti-aliased glyph edges inside the cached image; DrawText
// compensates when positioning it.
const labelPad = 4

// labelPadFor converts labelPad to dst pixels, rounding up so the pad never
// clips the anti-aliased edge.
func labelPadFor(scale float32) int {
	return int(math.Ceil(labelPad * float64(scale)))
}

func cachedLabel(s string, size, weight float64, clr color.RGBA, scale float32) *ebiten.Image {
	key := textKey{s: s, size: size, weight: weight, color: clr, scale: scale}
	sp, ok := textCache.get(key)
	if ok && sp.img != nil {
		return sp.img
	}
	w, h := textSize(s, size, weight)
	if !ok {
		sp = &textSprite{}
	}
	// Rasterize at the output's pixel size so the glyph outlines are drawn at
	// their final resolution, not enlarged from the design size.
	px := size * float64(scale)
	face := TextFace(px, weight)
	pw, ph := textv2.Measure(s, face, 0)
	pad := labelPadFor(scale)
	img := ebiten.NewImage(int(math.Ceil(pw))+2*pad, int(math.Ceil(ph))+2*pad)
	opts := &textv2.DrawOptions{}
	opts.GeoM.Translate(float64(pad), float64(pad))
	opts.ColorScale.ScaleWithColor(clr)
	opts.LineSpacing = px * 1.25
	textv2.Draw(img, s, face, opts)
	sp.w, sp.h = w, h
	sp.img = img
	textCache.put(key, sp)
	return img
}

// DrawText draws s anchored horizontally at x per the align option, with the
// line-box top at y. Single-line labels render from the label cache; multi-line
// strings keep the direct path because each line aligns independently.
func DrawText(dst *ebiten.Image, s string, x, y float64, o TextOptions) {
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
	scale := scaleOf(dst)
	if strings.Contains(s, "\n") {
		drawLabelDirect(dst, s, x, y, o, clr, scale)
		return
	}
	img := cachedLabel(s, o.Size, o.Weight, clr, scale)
	w, _ := textSize(s, o.Size, o.Weight)
	switch o.Align {
	case AlignCenter:
		x -= w / 2
	case AlignRight:
		x -= w
	}
	// Round the blit to the output's pixel grid so the glyphs stay crisp on
	// fractional scales (720p is 1.5×).
	pad := labelPadFor(scale)
	op := &ebiten.DrawImageOptions{}
	op.GeoM.Translate(math.Round(x*float64(scale))-float64(pad), math.Round(y*float64(scale))-float64(pad))
	dst.DrawImage(img, op)
}

func drawLabelDirect(dst *ebiten.Image, s string, x, y float64, o TextOptions, clr color.RGBA, scale float32) {
	s64 := float64(scale)
	opts := &textv2.DrawOptions{}
	opts.GeoM.Translate(x*s64, y*s64)
	opts.ColorScale.ScaleWithColor(clr)
	opts.LineSpacing = o.Size * 1.25 * s64
	switch o.Align {
	case AlignCenter:
		opts.PrimaryAlign = textv2.AlignCenter
	case AlignRight:
		opts.PrimaryAlign = textv2.AlignEnd
	}
	textv2.Draw(dst, s, TextFace(o.Size*s64, o.Weight), opts)
}

// vcenterY returns the line-box top y that vertically centers size/weight text
// in a boxH tall band starting at y.
func vcenterY(y, boxH int, size, weight float64) int {
	return y + int(math.Round((float64(boxH)-TextHeight("Ay", size, weight))/2))
}

// alignBaseline returns the line-box top y that puts size/weight text on the
// same baseline as reference text already centered in the same band.
func alignBaseline(y, boxH int, size, weight float64, refSize, refWeight float64) int {
	delta := TextFace(refSize, refWeight).Metrics().HAscent - TextFace(size, weight).Metrics().HAscent
	return vcenterY(y, boxH, refSize, refWeight) + int(math.Round(delta))
}

// ellipsizeText shortens s to fit maxW on one line, ending with an ellipsis.
func ellipsizeText(s string, maxW, size, weight float64) string {
	if maxW <= 0 || TextWidth(s, size, weight) <= maxW {
		return s
	}
	const ell = "…"
	ellW := TextWidth(ell, size, weight)
	runes := []rune(s)
	for len(runes) > 0 {
		runes = runes[:len(runes)-1]
		cand := strings.TrimRight(string(runes), " ")
		if TextWidth(cand, size, weight)+ellW <= maxW {
			return cand + ell
		}
	}
	return ell
}

// wrapText splits s into lines that each fit within maxW according to measure.
// When a line break is added, trailing short words are carried to the next
// line and trailing separator punctuation is stripped.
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
			// Carry trailing short words to the next line and drop trailing
			// separator tokens so lines don't end on articles/prepositions.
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

// TextLines wraps s to a width, breaking on words and, for a word wider than
// the box, on runes. Empty paragraphs keep their blank line. Every wrapped text
// path uses it, so a caption, a dialog body and a footer all break alike.
func TextLines(s string, width, size, weight float64) []string {
	var out []string
	for para := range strings.SplitSeq(strings.TrimRight(s, "\n"), "\n") {
		if strings.TrimSpace(para) == "" {
			out = append(out, "")
			continue
		}
		out = append(out, wrapText(para, width, func(t string) float64 {
			return TextWidth(t, size, weight)
		})...)
	}
	return out
}

// drawWrappedText draws s wrapped to r's width and returns how many lines it
// used. The caller has already sized r; text never escapes it horizontally.
func drawWrappedText(dst *ebiten.Image, r image.Rectangle, s string, o TextOptions) int {
	if r.Dx() <= 0 || s == "" {
		return 0
	}
	if o.Size == 0 {
		o.Size = textBody
	}
	if o.Weight == 0 {
		o.Weight = weightRegular
	}
	lines := TextLines(s, float64(r.Dx()), o.Size, o.Weight)
	lineH := int(math.Round(o.Size * 1.25)) // DrawText's LineSpacing
	x := float64(r.Min.X)
	switch o.Align {
	case AlignCenter:
		x = float64(r.Min.X + r.Dx()/2)
	case AlignRight:
		x = float64(r.Max.X)
	}
	// The block is centered in the band it was given, using the same line box
	// DrawText and vcenterY measure with, so a one-line label lands exactly
	// where a single DrawText would put it. Text taller than the band falls back
	// to top alignment rather than escaping it.
	lineBox := int(math.Round(TextHeight("Ay", o.Size, o.Weight)))
	total := len(lines)*lineH - lineH + lineBox
	y := r.Min.Y
	if total < r.Dy() {
		y += (r.Dy() - total) / 2
	}
	for i, line := range lines {
		DrawText(dst, line, x, float64(y+i*lineH), o)
	}
	return len(lines) * lineH
}

// Auto-scroll pacing for help text: hold the opening lines long enough to
// start reading, then advance one line per step.
const (
	autoScrollHold = 2 * time.Second
	autoScrollStep = 2500 * time.Millisecond
)

// autoScrollLine returns the first line shown at elapsed for a wrapped block.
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

// drawAutoScrollText wraps text to r and draws the visible lines, scrolling up
// one line at a time.
func drawAutoScrollText(dst *ebiten.Image, r image.Rectangle, text string, elapsed time.Duration) {
	if r.Dx() <= 0 || r.Dy() <= 0 || text == "" {
		return
	}
	size, weight := textSmall, float64(weightRegular)
	lines := TextLines(text, float64(r.Dx()), size, weight)
	lineH := int(math.Round(size * 1.25)) // matches DrawText's LineSpacing
	visible := max(1, r.Dy()/lineH)
	start := autoScrollLine(len(lines), visible, elapsed, autoScrollHold, autoScrollStep)
	y := r.Min.Y + max(0, (r.Dy()-visible*lineH)/2)
	for i := 0; i < visible && start+i < len(lines); i++ {
		DrawText(dst, lines[start+i], float64(r.Min.X), float64(y+i*lineH),
			TextOptions{Size: size, Weight: weight, Color: theme.textMuted})
	}
}

// --- Icons ---

//go:embed icons
var iconFS embed.FS

// The notice vocabulary lives in the platform package so every domain can emit
// without importing the renderer; this alias keeps the shell's names short.
type IconName = platform.IconName

const (
	IconWifi               = platform.IconWifi
	IconWifiOff            = platform.IconWifiOff
	IconBluetooth          = platform.IconBluetooth
	IconBluetoothOff       = platform.IconBluetoothOff
	IconBluetoothConnected = platform.IconBluetoothConnected
	IconBattery            = platform.IconBattery
	IconBatteryLow         = platform.IconBatteryLow
	IconBatteryMedium      = platform.IconBatteryMedium
	IconBatteryFull        = platform.IconBatteryFull
	IconBatteryCharging    = platform.IconBatteryCharging
	IconVolume             = platform.IconVolume
	IconSun                = platform.IconSun
	IconChevronLeft        = platform.IconChevronLeft
	IconChevronRight       = platform.IconChevronRight
	IconChevronDown        = platform.IconChevronDown
	IconBookmark           = platform.IconBookmark
	IconTrophy             = platform.IconTrophy
	IconCheck              = platform.IconCheck
	IconCartridge          = platform.IconCartridge
	IconBackspace          = platform.IconBackspace
	IconShift              = platform.IconShift
	IconArrowDown          = platform.IconArrowDown
	IconArrowLeft          = platform.IconArrowLeft
	IconArrowRight         = platform.IconArrowRight
	IconSymbols            = platform.IconSymbols
	IconLetters            = platform.IconLetters
	IconKey                = platform.IconKey
	IconSignalLow          = platform.IconSignalLow
	IconSignalMedium       = platform.IconSignalMedium
	IconSignalHigh         = platform.IconSignalHigh
)

type iconKey struct {
	name IconName
	size int
}

var iconSprites = newCache[iconKey, *ebiten.Image](0)

// iconSprite rasterizes one SVG at size×size as white-on-transparent glyphs,
// tinted at draw time.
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

// drawIcon draws a glyph centered in r; a zero clr falls back to theme.text.
func drawIcon(dst *ebiten.Image, name IconName, r image.Rectangle, clr color.RGBA) {
	s := float64(scaleOf(dst))
	size := int(math.Round(float64(min(r.Dx(), r.Dy())) * s))
	if size <= 0 {
		return
	}
	sprite := iconSprite(name, size)
	if sprite == nil {
		return
	}
	if clr == (color.RGBA{}) {
		clr = theme.text
	}
	var opts ebiten.DrawImageOptions
	opts.ColorScale.ScaleWithColor(clr)
	opts.GeoM.Translate(
		math.Round((float64(r.Min.X)+float64(r.Dx())/2)*s-float64(size)/2),
		math.Round((float64(r.Min.Y)+float64(r.Dy())/2)*s-float64(size)/2))
	dst.DrawImage(sprite, &opts)
}

// ebitenImage uploads a decoded image as a texture, nil-safe.
func ebitenImage(img image.Image) *ebiten.Image {
	if img == nil {
		return nil
	}
	return ebiten.NewImageFromImage(img)
}

// --- Input helpers ---

// moveCursor advances cursor by the pressed prev/next buttons, rolling over at
// either end of count entries.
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

// scrollWindow returns the row window [start, start+maxRows) of a list viewH
// tall with rowH rows, keeping cursor visible.
func scrollWindow(cursor, viewH, rowH int) (start, maxRows int) {
	maxRows = max(1, viewH/rowH)
	start = max(0, cursor-maxRows+1)
	return start, maxRows
}

// Dispatcher marshals work posted by background workers onto the UI
// goroutine: Post queues fn, Drain applies everything queued since the last
// Drain. The shell, the menu and the game list each own one.
type Dispatcher struct {
	ch chan func()
}

func NewDispatcher() Dispatcher {
	return Dispatcher{ch: make(chan func(), 16)}
}

// Post schedules fn to run on the next Drain.
func (d *Dispatcher) Post(fn func()) { d.ch <- fn }

// Drain applies the functions posted since the last call.
func (d *Dispatcher) Drain() {
	for {
		select {
		case fn := <-d.ch:
			fn()
		default:
			return
		}
	}
}

// --- Pills and bars ---

// PillOptions styles one chip: a key-hint badge, an on-art tag or a keycap.
type PillOptions struct {
	Label    string   // centered text
	Icon     IconName // centered glyph (takes precedence over Label)
	Bar      bool     // centered bar glyph instead of Label (the space bar)
	Corner   string   // tiny top-right key hint
	Compact  bool     // small metrics: tiny semibold label, 16px glyph
	Muted    bool     // surfaceMuted fill (modifier/action keys)
	Selected bool     // accent fill with onAccent content
	Badge    bool     // 24px hint-badge chip
	Radius   float32  // 0 → kind default
}

// drawPill renders one chip into r.
func drawPill(dst *ebiten.Image, r image.Rectangle, o PillOptions) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}

	fill, glyph := theme.surface, theme.text
	switch {
	case o.Badge:
		// A badge inverts the canvas: the foreground fills it and the canvas
		// tone letters it, so it reads on any backdrop.
		fill, glyph = theme.text, theme.bg
	case o.Selected:
		fill, glyph = theme.accent, theme.onAccent
	case o.Muted:
		fill = theme.surfaceMuted
	}
	radius := o.Radius
	if radius == 0 {
		radius = radiusKeycap
		if o.Badge {
			radius = RadiusPill
		}
	}
	DrawSurface(dst, r, SurfaceOptions{Radius: radius, Fill: fill})

	cx := (r.Min.X + r.Max.X) / 2
	cy := (r.Min.Y + r.Max.Y) / 2

	switch {
	case o.Bar:
		bw := min(32, r.Dx()-12)
		DrawSurface(dst, image.Rect(cx-bw/2, cy-3, cx+bw/2, cy+3), SurfaceOptions{Radius: 3, Fill: glyph})
	case o.Icon != "":
		size := 24
		if o.Badge {
			size = 10
		} else if o.Compact {
			size = 16
		}
		drawIcon(dst, o.Icon, image.Rect(cx-size/2, cy-size/2, cx+size/2, cy+size/2), glyph)
	case o.Label == "◀▶" && o.Badge:
		drawIcon(dst, IconChevronLeft, image.Rect(r.Min.X+6, r.Min.Y+7, r.Min.X+16, r.Min.Y+17), glyph)
		drawIcon(dst, IconChevronRight, image.Rect(r.Min.X+20, r.Min.Y+7, r.Min.X+30, r.Min.Y+17), glyph)
	case o.Label != "":
		size, weight := textBody, float64(weightRegular)
		if o.Badge || o.Compact {
			size, weight = textTiny, weightSemiBold
		}
		DrawText(dst, o.Label, float64(cx), float64(vcenterY(r.Min.Y, r.Dy(), size, weight)),
			TextOptions{Size: size, Weight: weight, Color: glyph, Align: AlignCenter})
	}

	if o.Corner != "" {
		cornerColor := theme.textMuted
		if o.Selected {
			cornerColor = theme.onAccent
		}
		DrawText(dst, o.Corner, float64(r.Max.X-7), float64(r.Min.Y+5),
			TextOptions{Size: 9, Weight: weightSemiBold, Color: cornerColor, Align: AlignRight})
	}
}

// keyBadgeWidth returns the width a hint badge needs for its text.
func keyBadgeWidth(badge string) int {
	const badgeH = 24
	if badge == "◀▶" {
		return 36
	}
	if len(badge) > 1 {
		return int(TextWidth(badge, textTiny, weightSemiBold)) + 16
	}
	return badgeH
}

// drawKeyBadge draws one button badge and returns its width.
func drawKeyBadge(dst *ebiten.Image, x, y int, badge string) int {
	const badgeH = 24
	w := keyBadgeWidth(badge)
	drawPill(dst, image.Rect(x, y, x+w, y+badgeH), PillOptions{Label: badge, Badge: true})
	return w
}

// barItem is one cell of a bar: a key-hint badge with optional label, a bare
// icon, or plain text. Primary lifts text to the foreground color.
type barItem struct {
	Badge   string   // key-hint chip ("A", "◀▶", "MENU")
	Text    string   // label beside the badge, or standalone text
	Icon    IconName // bare glyph (status tray)
	Primary bool     // text in theme.text instead of the muted tone
}

// uiBar is a horizontal strip of barItems; the key-hint row and the status
// tray share the shape. It is stateless: the host rebuilds items each frame.
type uiBar struct {
	items    []barItem
	band     int // row height items center in
	iconSize int // icon edge
	gap      int // gap between items
}

// contentWidth is the item's own width, excluding the inter-item gap.
func (b uiBar) contentWidth(it barItem) int {
	switch {
	case it.Badge != "":
		w := keyBadgeWidth(it.Badge) + 8
		if it.Text != "" {
			w += int(TextWidth(it.Text, textSmall, weightRegular))
		}
		return w
	case it.Icon != "":
		return b.iconSize
	default:
		return int(TextWidth(it.Text, textSmall, weightRegular))
	}
}

// width measures the strip including gaps between items.
func (b uiBar) width() int {
	w := 0
	for i, it := range b.items {
		w += b.contentWidth(it)
		if i > 0 {
			w += b.gap
		}
	}
	return w
}

// draw renders the strip left-to-right starting at x.
func (b uiBar) draw(dst *ebiten.Image, x, y int) {
	for i, it := range b.items {
		if i > 0 {
			x += b.gap
		}
		x += b.drawItem(dst, x, y, it)
	}
}

// drawItem renders one cell at x and returns its content width.
func (b uiBar) drawItem(dst *ebiten.Image, x, y int, it barItem) int {
	textColor := theme.textMuted
	if it.Primary {
		textColor = theme.text
	}

	switch {
	case it.Badge != "":
		bw := drawKeyBadge(dst, x, y+(b.band-24)/2, it.Badge)
		x += bw + 8
		w := bw + 8
		if it.Text != "" {
			DrawText(dst, it.Text, float64(x), float64(vcenterY(y, b.band, textSmall, weightRegular)),
				TextOptions{Size: textSmall, Color: textColor})
			w += int(TextWidth(it.Text, textSmall, weightRegular))
		}
		return w
	case it.Icon != "":
		drawIcon(dst, it.Icon, image.Rect(x, y, x+b.iconSize, y+b.band), theme.text)
		return b.iconSize
	default:
		DrawText(dst, it.Text, float64(x), float64(vcenterY(y, b.band, textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: textColor})
		return int(TextWidth(it.Text, textSmall, weightRegular))
	}
}
