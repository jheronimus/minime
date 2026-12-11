package main

import (
	"fmt"
	"image"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
)

// Browser is the game list view: it owns the on-screen navigation state
// (cursor, overlays, slide animation) and renders the library that
// GameLibrary scans and watches. All ROM scanning, filewatching, scraping
// and artwork decoding live in library.go; this file is presentation and
// input only.
type Browser struct {
	lib   *GameLibrary // nil in tests; the view then uses games directly
	input *InputService

	mu     sync.RWMutex
	roots  []string // mirrors lib roots; tests set it directly
	games  []GameEntry
	grid   uiGrid
	status string

	// opts owns the game options flow while it is open; the browser does not
	// navigate while it is up.
	opts *gameOptions

	// Carousel slide animation: cursor position the strip is gliding from.
	slideFrom  int
	slideStart time.Time

	// hdmi switches the launcher to the TV grid layout: a 3×3 page of cards
	// with row/column rollover instead of the horizontal carousel.
	hdmi bool

	repeater buttonRepeater

	// prompt holds the resume / start-over chooser while it is open; the
	// browser does not navigate while it is up.
	prompt         *launchPrompt
	promptRepeater buttonRepeater
	sfx            *SoundEffects

	// scraper is kept for the game options flow's interactive search.
	scraper *Scraper

	// dispatch hands results from background workers (rescrape search,
	// preview, apply) to the Update goroutine, the only writer of UI state.
	dispatch chan func()

	// canvas caches the settled launcher frame so an idle Draw costs one
	// blit instead of re-issuing every primitive's draw calls. dirty latches
	// a re-render; it is atomic because watchers and the scraper mutate art
	// state off the app goroutine.
	canvas   *ebiten.Image
	dirty    atomic.Bool
	themeVer uint64
}

// NewBrowser scans romsDir and starts watching for filesystem changes.
func NewBrowser(romsDir string, input *InputService) *Browser {
	b := &Browser{
		input:    input,
		roots:    []string{romsDir},
		dispatch: make(chan func(), 16),
	}
	b.lib = NewGameLibrary(romsDir)
	b.lib.SetNotify(func() {
		b.refreshGames()
		b.dirty.Store(true)
	})
	b.games = b.lib.Games()
	b.dirty.Store(true)
	return b
}

// refreshGames mirrors the library's scan into the view and keeps the cursor in range.
func (b *Browser) refreshGames() {
	if b.lib == nil {
		return
	}
	games := b.lib.Games()
	b.mu.Lock()
	b.games = games
	b.grid.Clamp(len(games))
	b.mu.Unlock()
}

// SetRoots replaces the scanned ROM roots, e.g. when a data card is inserted or removed, and rescans immediately so the list reflects the new cards.
func (b *Browser) SetRoots(romsDirs []string) {
	b.mu.Lock()
	b.roots = slices.Clone(romsDirs)
	b.mu.Unlock()
	if b.lib != nil {
		b.lib.SetRoots(romsDirs)
	}
}

// SetSounds attaches the interface sounds played while resolving the launch prompt.
func (b *Browser) SetSounds(sfx *SoundEffects) {
	b.sfx = sfx
}

// SetScraper attaches the background art scraper and enqueues the current library. Rescans made before this call skip scraping.
func (b *Browser) SetScraper(s *Scraper) {
	b.scraper = s
	if b.lib != nil {
		b.lib.SetScraper(s)
	}
}

// Close stops the library's background goroutines and releases the canvas.
func (b *Browser) Close() error {
	if b.lib != nil {
		_ = b.lib.Close()
	}
	if b.canvas != nil {
		b.canvas.Deallocate()
	}
	return nil
}

// SeedInput re-arms the button state after another screen (the in-game menu, a game session) hands control back, so buttons held through the handoff do not register as presses in the browser.
func (b *Browser) SeedInput() {
	var mask uint32
	if b.input != nil {
		mask = b.input.RawState()
	}
	b.mu.Lock()
	b.repeater.reset(mask)
	b.mu.Unlock()
}

// SetHDMIMode switches between the handheld carousel and the TV grid.
func (b *Browser) SetHDMIMode(on bool) {
	b.mu.Lock()
	b.hdmi = on
	b.grid.cols = 0
	if on {
		b.grid.cols = gridColumns
	}
	b.mu.Unlock()
	if b.lib != nil {
		if on {
			b.lib.SetArtLimit(3 * gridColumns * gridRows)
		} else {
			b.lib.SetArtLimit(8)
		}
	}
	b.dirty.Store(true)
}

// SetStatus sets a brief status/error message shown at the bottom of the browser.
func (b *Browser) SetStatus(msg string) {
	b.mu.Lock()
	b.status = msg
	b.mu.Unlock()
	b.dirty.Store(true)
}

// Update processes navigation input and returns a LaunchRequest if a game is chosen.
func (b *Browser) Update() *LaunchRequest {
	b.runDispatched()
	b.refreshGames()

	var mask uint32
	if b.input != nil {
		mask = b.input.RawState()
	}
	return b.update(mask)
}

// update routes one input poll through the open overlays and the list itself.
func (b *Browser) update(mask uint32) *LaunchRequest {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.opts != nil {
		b.opts.update(b, mask)
		if b.opts == nil {
			// The flow closed: seed the repeater so buttons held through its
			// screens do not register as new presses here.
			b.repeater.reset(mask)
		}
		return nil
	}
	if b.prompt != nil {
		return b.updatePrompt(mask)
	}

	// A finished slide renders its resting frame once, then the cache takes over.
	if !b.slideStart.IsZero() && time.Since(b.slideStart) >= slideDuration {
		b.slideStart = time.Time{}
		b.dirty.Store(true)
	}

	pressed := b.pollButtons(mask)
	if pressed != 0 {
		b.dirty.Store(true)
	}

	if len(b.games) == 0 {
		return nil
	}
	prev, nav := b.grid.Update(pressed, len(b.games))
	if nav {
		b.status = ""
		// Carousel only: slideFrom is nudged one card past the opposite end
		// on a wrap so the strip still glides the right way.
		if !b.hdmi && len(b.games) > 1 && prev != b.grid.cursor {
			n := len(b.games)
			b.slideFrom = prev
			b.slideStart = time.Now()
			if b.grid.cursor == n-1 && prev == 0 {
				b.slideFrom = n
			} else if b.grid.cursor == 0 && prev == n-1 {
				b.slideFrom = -1
			}
		}
	}

	if b.grid.cursor != prev {
		b.sfx.PlayCard()
	}
	g := b.games[b.grid.cursor]
	// Start launches immediately, A launches, and Select opens the game
	// options menu.
	if pressed&(1<<DeviceIDJoypadStart) != 0 {
		return b.beginLaunch(g)
	}
	if pressed&(1<<DeviceIDJoypadA) != 0 {
		return b.beginLaunch(g)
	}
	if pressed&(1<<DeviceIDJoypadSelect) != 0 {
		b.openGameOptions(g, mask)
	}
	return nil
}

// beginLaunch resolves the game's version before handing it to withPrompt.
func (b *Browser) beginLaunch(g GameEntry) *LaunchRequest {
	return b.withPrompt(b.launchOrPick(g))
}

// withPrompt shows the resume prompt when the game already has savestates, so progress is never resumed or restarted by accident. It returns the request only when launching can proceed directly.
func (b *Browser) withPrompt(req *LaunchRequest) *LaunchRequest {
	if req == nil {
		return nil
	}
	if p := newLaunchPrompt(req, saveDirFor(req)); p != nil {
		b.prompt = p
		return nil
	}
	return req
}

// updatePrompt resolves the Resume / Start Over chooser and returns the request with its savestate slot set when the player confirms.
func (b *Browser) updatePrompt(mask uint32) *LaunchRequest {
	pressed := b.promptRepeater.poll(mask) // edge-only: no auto-repeat
	p := b.prompt
	switch {
	case pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0:
		p.cursor = 1 - p.cursor
		b.sfx.PlayNav()
	case pressed&(1<<DeviceIDJoypadB) != 0:
		b.sfx.PlayBack()
		b.prompt = nil // back to the browser without launching
	case pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0:
		b.sfx.PlayEnter()
		b.prompt = nil
		if p.cursor == 0 {
			p.req.Slot = p.slot
		}
		return p.req
	}
	return nil
}

// drawPrompt renders the resume prompt (mockup 06): the saved frame with its badge above the Resume / Start Over actions.
func (b *Browser) drawPrompt(screen *ebiten.Image) {
	p := b.prompt
	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()

	const (
		cardW  = 360
		thumbH = 190
		pitch  = 44
	)
	cardH := 20 + thumbH + 16 + 2*pitch + 20
	x := (w - cardW) / 2
	y := (h - cardH) / 2
	drawModal(screen, image.Rect(x, y, x+cardW, y+cardH))

	drawThumbnail(screen, image.Rect(x+20, y+20, x+cardW-20, y+20+thumbH), ThumbnailOptions{
		Image:   p.thumb,
		Emblem:  p.thumb == nil,
		Title:   p.title,
		Badge:   fmt.Sprintf("Saved %s ago · Slot %d", describeAge(time.Since(p.saved)), p.slot+1),
		Scrim:   true,
		Focused: true,
		Filter:  ebiten.FilterNearest,
	})

	ay := y + 20 + thumbH + 16
	for i, label := range []string{"Resume", "Start Over"} {
		drawRow(screen, image.Rect(x+20, ay, x+cardW-20, ay+40), RowOptions{
			Label:    label,
			Centered: true,
			Large:    true,
			Filled:   true,
			Selected: p.cursor == i,
		})
		ay += pitch
	}

	drawKeyHints(screen, 24, h-52, []barItem{{Badge: "A", Text: "Confirm"}, {Badge: "B", Text: "Cancel"}}, false)
}

// launchOrPick resolves the version to launch: the one remembered in the game's library record, else the game's original (first detected) version.
func (b *Browser) launchOrPick(g GameEntry) *LaunchRequest {
	if len(g.Versions) > 1 {
		if saved := libraryRecord(g.RomsDir(), g.System, g.Title).Version; saved != "" {
			for _, v := range g.Versions {
				if v.RelPath == saved {
					return b.buildLaunch(g.System, v.Path, g.Root, g.Title)
				}
			}
		}
	}
	return b.buildLaunch(g.System, g.Versions[0].Path, g.Root, g.Title)
}

// pollButtons edge-detects button presses and auto-repeats held horizontal directions (250ms delay, 60ms rate) for fast scrolling through the grid.
func (b *Browser) pollButtons(mask uint32) (pressed uint32) {
	return b.repeater.poll(mask, DeviceIDJoypadLeft, DeviceIDJoypadRight)
}

// onMain schedules fn on the Update goroutine, the only writer of browser UI state. Background workers post their results this way.
func (b *Browser) onMain(fn func()) {
	b.dispatch <- fn
}

// runDispatched applies the functions posted by background workers.
func (b *Browser) runDispatched() {
	for {
		select {
		case fn := <-b.dispatch:
			fn()
		default:
			return
		}
	}
}

// openGameOptions opens the per-game library entry editor for g.
func (b *Browser) openGameOptions(g GameEntry, mask uint32) {
	b.sfx.PlayEnter()
	b.opts = newGameOptions(g, b.scraper, mask)
}

// closeGameOptions ends the game options flow.
func (b *Browser) closeGameOptions() {
	b.opts = nil
}

// buildLaunch resolves the launch core before handing the request out.
func (b *Browser) buildLaunch(system, romPath, root, title string) *LaunchRequest {
	corePath, err := b.coreFor(filepath.Join(root, "roms"), system, title)
	if err != nil {
		b.status = err.Error()
		return nil
	}
	b.status = ""
	return &LaunchRequest{
		CorePath: corePath,
		ROMPath:  romPath,
		System:   system,
		Root:     root,
		Title:    title,
		Slot:     -1,
	}
}

// coreFor resolves a game's launch core: the one remembered in its library record when still installed, else the system default.
func (b *Browser) coreFor(romsDir, system, title string) (string, error) {
	if core := libraryRecord(romsDir, system, title).Core; core != "" && corePath(core) != "" {
		return corePath(core), nil
	}
	return ResolveCorePath(system)
}

// rescan refreshes the game list after on-card changes (the options flow's
// delete path). With a library attached the domain owns the scan; tests
// without one rescan straight into the view.
func (b *Browser) rescan() {
	if b.lib != nil {
		b.lib.rescan()
		b.refreshGames()
		return
	}
	b.mu.RLock()
	roots := slices.Clone(b.roots)
	b.mu.RUnlock()
	games, err := ScanROMs(roots...)
	b.mu.Lock()
	if err == nil {
		b.games = games
		b.grid.Clamp(len(games))
	}
	b.mu.Unlock()
	b.dirty.Store(true)
}

// artFor returns the artwork slot for the options flow's header thumbnail.
func (b *Browser) artFor(g GameEntry) *artSlot {
	if b.lib == nil {
		return nil
	}
	return b.lib.ArtFor(g, nil, 0, 0)
}

// Draw presents the launcher. The settled grid or carousel is cached in
// canvas and blitted as a single image; the options flow, launch prompt and
// slide animation redraw every frame, and any state change latches dirty for
// one re-render.
// Draw renders the browser into dst and reports whether dst was modified.
// The retained canvas is only re-rendered when dirty, but it is blitted to dst
// on every call that asks for it: force requests a blit even when nothing was
// re-rendered, which callers need when an overlay makes the frame worth
// presenting. Returning false lets Ebiten skip buffer swaps while the launcher
// is idle.
func (b *Browser) Draw(dst *ebiten.Image, force bool) bool {
	if b.lib != nil {
		b.lib.DrainArt()
	}

	b.mu.RLock()
	defer b.mu.RUnlock()

	w := dst.Bounds().Dx()
	h := dst.Bounds().Dy()

	// Transient screens (options, prompt, slide) draw every frame straight to
	// the screen and keep dirty latched, so the first settled frame re-renders
	// instead of blitting a canvas that never saw them.
	if b.opts != nil || b.prompt != nil || !b.slideStart.IsZero() {
		b.dirty.Store(true)
		b.themeVer = themeVersion.Load()
		b.render(dst, w, h)
		return true
	}

	resize := b.canvas == nil || b.canvas.Bounds().Dx() != w || b.canvas.Bounds().Dy() != h
	themeChanged := b.themeVer != themeVersion.Load()
	dirty := b.dirty.Swap(false)
	rendered := resize || themeChanged || dirty
	if rendered {
		if resize {
			if b.canvas != nil {
				b.canvas.Deallocate()
			}
			b.canvas = ebiten.NewImage(w, h)
		}
		b.themeVer = themeVersion.Load()
		b.render(b.canvas, w, h)
	}
	if !rendered && !force {
		return false
	}
	dst.DrawImage(b.canvas, nil)
	return true
}

// render draws the whole launcher frame into dst: options flow, status line,
// empty state, grid or carousel, and the launch prompt.
func (b *Browser) render(dst *ebiten.Image, w, h int) {
	dst.Fill(theme.bg)

	if b.opts != nil {
		b.opts.draw(dst, w, h, b.artFor(b.opts.game))
		return
	}

	// Bottom status line or key hints.
	if b.status != "" {
		s := b.status
		if tw := textWidth(s, textSmall, weightRegular); tw > float64(w-32) {
			r := []rune(s)
			s = string(r[:max(1, len(r)*int(w-32)/int(tw))])
		}
		drawText(dst, s, 16, float64(h-26), TextOptions{Size: textSmall, Color: theme.textMuted})
	} else {
		drawKeyHints(dst, 16, h-32, []barItem{
			{Badge: "A", Text: "Play"},
			{Badge: "SELECT", Text: "Edit"},
			{Badge: "MENU", Text: "Settings"},
		}, false)
	}

	if len(b.games) == 0 {
		titleSize := textTitle + 6
		subtitleSize := textBody
		messageHeight := textHeight("No games found", titleSize, weightSemiBold) +
			8 + textHeight("Add games to roms/<system> to get started", subtitleSize, weightRegular)
		y := float64((h - int(messageHeight)) / 2)
		drawText(dst, "No games found", float64(w/2), y,
			TextOptions{Size: titleSize, Weight: weightSemiBold, Color: theme.text, Align: alignCenter})
		drawText(dst, "Add games to roms/<system> to get started", float64(w/2),
			y+textHeight("No games found", titleSize, weightSemiBold)+8,
			TextOptions{Size: subtitleSize, Color: theme.textMuted, Align: alignCenter})
		return
	}

	if b.hdmi {
		b.drawGrid(dst, w, h)
	} else {
		b.drawCarousel(dst, w, h)
	}
	if b.prompt != nil {
		b.drawPrompt(dst)
	}
}

// TV grid geometry: larger cards make better use of the screen than the
// previous four-by-four layout.
const (
	gridColumns = 3
	gridRows    = 3
)

// drawGrid renders the HDMI launcher page: a 3×3 card grid with the focused card ringed in the accent color. The cursor selects the page implicitly.
func (b *Browser) drawGrid(screen *ebiten.Image, w, h int) {
	const (
		margin = 22
		gap    = 14
		bottom = 54 // key hint band
	)
	availW := w - 2*margin - (gridColumns-1)*gap
	availH := h - margin - bottom - (gridRows-1)*gap
	cardW := availW / gridColumns
	cardH := availH / gridRows
	if cardW <= 0 || cardH <= 0 {
		return
	}

	perPage := gridColumns * gridRows
	start := (b.grid.cursor / perPage) * perPage
	end := min(len(b.games), start+perPage)

	near := make(map[string]bool, 3*perPage)
	for i := start; i < end; i++ {
		near[artKey(b.games[i])] = true
	}
	// Prefetch the adjacent pages while this one is on screen, so pressing
	// next shows completed cards instead of decoding nine images live.
	for _, pageStart := range []int{start - perPage, start + perPage} {
		if pageStart < 0 || pageStart >= len(b.games) {
			continue
		}
		for i := pageStart; i < min(len(b.games), pageStart+perPage); i++ {
			near[artKey(b.games[i])] = true
		}
	}

	for i := start; i < end; i++ {
		idx := i - start
		row, col := idx/gridColumns, idx%gridColumns
		x := margin + col*(cardW+gap)
		y := margin + row*(cardH+gap)
		g := b.games[i]
		slot := b.ensureArt(g, near, cardW, cardH)
		opts := ThumbnailOptions{
			Scrim:     true,
			Title:     g.Title,
			Focused:   i == b.grid.cursor,
			StyleSeed: g.System + "\x00" + g.Title,
		}
		if slot != nil && slot.state == artReady {
			if slot.img != nil {
				opts.Image = slot.img
			}
			opts.Logo = slot.logo
			opts.WheelTitle = slot.logo == nil
		} else {
			opts.WheelTitle = true
		}
		drawThumbnail(screen, image.Rect(x, y, x+cardW, y+cardH), opts)
	}

	for _, pageStart := range []int{start - perPage, start + perPage} {
		if pageStart < 0 || pageStart >= len(b.games) {
			continue
		}
		for i := pageStart; i < min(len(b.games), pageStart+perPage); i++ {
			b.ensureArt(b.games[i], near, cardW, cardH)
		}
	}
}

// slideDuration is the carousel glide time between cursor positions.
const slideDuration = 150 * time.Millisecond

// drawCarousel renders the flat horizontal carousel (mockup 01): a full-bleed center card with the adjacent library peeking from the screen edges, each card showing its scraped art under a scrim and title.
func (b *Browser) drawCarousel(screen *ebiten.Image, w, h int) {
	const gap = 48
	cardW := w * 68 / 100
	cardH := h * 70 / 100
	cardY := h * 15 / 100
	unit := cardW + gap
	cx := (w - cardW) / 2

	// Slide animation: the strip glides from the previous cursor position,
	// easing out over 150ms. The remaining offset decays from the full
	// old-position shift to zero, so the strip settles exactly on the cursor.
	slideUnits := 0.0
	if !b.slideStart.IsZero() {
		p := min(1.0, float64(time.Since(b.slideStart))/float64(slideDuration))
		slideUnits = float64(b.slideFrom-b.grid.cursor) * (1 - p) * (1 - p)
	}

	near := make(map[string]bool, 8)
	for i := b.grid.cursor - 2; i <= b.grid.cursor+2; i++ {
		if i >= 0 && i < len(b.games) {
			near[artKey(b.games[i])] = true
		}
	}

	for off := -1; off <= 1; off++ {
		i := b.grid.cursor + off
		if i < 0 || i >= len(b.games) {
			continue
		}
		g := b.games[i]
		slot := b.ensureArt(g, near, cardW, cardH)
		x := cx + off*unit - int(slideUnits*float64(unit))
		r := image.Rect(x, cardY, x+cardW, cardY+cardH)
		opts := ThumbnailOptions{
			Scrim:     true,
			Title:     g.Title,
			Focused:   off == 0,
			StyleSeed: g.System + "\x00" + g.Title,
		}
		if slot != nil && slot.state == artReady {
			if slot.img != nil {
				opts.Image = slot.img
			}
			opts.Logo = slot.logo
			opts.WheelTitle = slot.logo == nil
		} else {
			opts.WheelTitle = true
		}
		drawThumbnail(screen, r, opts)
	}

	// Preload the next art in the scroll direction.
	if i := b.grid.cursor + 2; i < len(b.games) {
		b.ensureArt(b.games[i], near, cardW, cardH)
	}
	if i := b.grid.cursor - 2; i >= 0 {
		b.ensureArt(b.games[i], near, cardW, cardH)
	}
}

// ensureArt returns the artwork slot for a game through the library's decode
// cache; nil when no library is attached (tests).
func (b *Browser) ensureArt(g GameEntry, near map[string]bool, thumbW, thumbH int) *artSlot {
	if b.lib == nil {
		return nil
	}
	return b.lib.ArtFor(g, near, thumbW, thumbH)
}

// Invalidate requests a full canvas re-render on the next Draw.
func (b *Browser) Invalidate() {
	b.dirty.Store(true)
}

// InvalidateArt drops the cached artwork for a game so the next Draw reloads it from disk. Called by the scraper when new art has landed.
func (b *Browser) InvalidateArt(system, title string) {
	if b.lib != nil {
		b.lib.InvalidateArt(system, title)
	}
}

// artKey identifies a game in the artwork cache, per card.
func artKey(g GameEntry) string {
	return g.Root + "\x00" + g.System + "\x00" + g.Title
}
