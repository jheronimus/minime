package main

import (
	"context"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	lib *GameLibrary // nil in tests; the view then uses games directly

	mu     sync.RWMutex
	roots  []string // mirrors lib roots; tests set it directly
	games  []GameEntry
	grid   uiGrid
	status string

	// edit owns the per-game editor while it is open; the browser does not
	// navigate while it is up.
	edit *gameEdit

	// Carousel slide animation: cursor position the strip is gliding from.
	slideFrom  int
	slideStart time.Time

	// hdmi switches the launcher to the TV grid layout: a 3×3 page of cards
	// with row/column rollover instead of the horizontal carousel.
	hdmi bool

	// prompt holds the resume / start-over chooser while it is open; the
	// browser does not navigate while it is up.
	prompt *launchPrompt
	sfx    *SoundEffects

	// scraper is kept for the game options flow's interactive search.
	scraper *Scraper

	// settings backs the persisted last-game focus and is forwarded to the
	// library so reconcile can clear it when the game is removed.
	settings *SettingsStore
	// pendingFocus is the persisted last-played game the cursor moves to
	// once it appears in the scan; the data card may mount after boot.
	pendingFocus *LastGame

	// dispatch hands results from background workers (rescrape search,
	// preview, apply) to the Update goroutine, the only writer of UI state.
	dispatch dispatcher

	// canvas caches the settled launcher frame so an idle Draw costs one
	// blit instead of re-issuing every primitive's draw calls. version latches
	// a re-render of that canvas; it is atomic because watchers and the
	// scraper mutate art state off the app goroutine.
	canvas  *ebiten.Image
	version atomic.Uint64
	// canvasVer is the version the canvas was last rendered at; app-goroutine
	// only, like the canvas itself.
	canvasVer uint64
	themeVer  uint64
}

// BrowserConfig carries the launcher screen's dependencies. Root is the
// primary ROM root; Roots overrides it when the cards domain has more than
// one. Sounds, Scraper and Settings are optional so tests can build a view
// with nothing around it.
type BrowserConfig struct {
	Root     string
	Roots    []string
	Sounds   *SoundEffects
	Scraper  *Scraper
	Settings *SettingsStore
}

// NewBrowser scans the configured roots and starts watching them for changes.
func NewBrowser(cfg BrowserConfig) *Browser {
	if len(cfg.Roots) > 0 {
		cfg.Root = cfg.Roots[0]
	}
	b := &Browser{
		roots:    []string{cfg.Root},
		dispatch: newDispatcher(),
		sfx:      cfg.Sounds,
		scraper:  cfg.Scraper,
	}
	b.lib = NewGameLibrary(cfg.Root)
	b.lib.SetNotify(func() {
		b.refreshGames()
		b.invalidate()
	})
	if len(cfg.Roots) > 1 {
		b.roots = slices.Clone(cfg.Roots)
		b.lib.SetRoots(cfg.Roots)
	}
	if cfg.Scraper != nil {
		b.lib.SetScraper(cfg.Scraper)
	}
	b.games = b.lib.Games()
	if cfg.Settings != nil {
		b.SetSettings(cfg.Settings)
	}
	b.invalidate()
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
	b.focusPendingLocked()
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

// SetSettings attaches the settings store: its persisted last game seeds the
// boot focus, and the library clears the pointer when that game is removed.
func (b *Browser) SetSettings(s *SettingsStore) {
	b.mu.Lock()
	b.settings = s
	b.pendingFocus = nil
	if s != nil {
		if g := s.Snapshot().LastGame; g != nil {
			focus := *g
			b.pendingFocus = &focus
		}
	}
	b.mu.Unlock()
	if b.lib != nil {
		b.lib.SetSettings(s)
	}
	b.focusPending()
	b.invalidate()
}

// focusPending moves the cursor onto the persisted last-played game once the
// scan contains it; until then the first game keeps focus.
func (b *Browser) focusPending() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.focusPendingLocked()
}

func (b *Browser) focusPendingLocked() {
	f := b.pendingFocus
	if f == nil {
		return
	}
	for i, g := range b.games {
		if g.Root == f.Root && g.System == f.System && strings.EqualFold(g.Title, f.Title) {
			b.grid.cursor = i
			b.pendingFocus = nil
			return
		}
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

// inputOwner reports the repeat profile the app's button arbiter should use
// while the browser owns input: the resume prompt is modal (edge-only) while
// the grid and game editor scroll with auto-repeat.
func (b *Browser) inputOwner() uiOwner {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.prompt != nil {
		return uiOwnerDialog
	}
	return uiOwnerList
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
	b.invalidate()
}

// SetStatus sets a brief status/error message shown at the bottom of the browser.
func (b *Browser) SetStatus(msg string) {
	b.mu.Lock()
	b.status = msg
	b.mu.Unlock()
	b.invalidate()
}

// Update processes navigation input and returns a LaunchRequest if a game is chosen. pressed is this frame's edge-detected buttons from the app's input arbiter.
func (b *Browser) Update(pressed uint32) *LaunchRequest {
	b.dispatch.drain()
	b.refreshGames()
	return b.update(pressed)
}

// update routes one input poll through the open overlays and the list itself.
func (b *Browser) update(pressed uint32) *LaunchRequest {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.edit != nil {
		b.edit.update(b, pressed)
		return nil
	}
	if b.prompt != nil {
		return b.updatePrompt(pressed)
	}

	// A finished slide renders its resting frame once, then the cache takes over.
	if !b.slideStart.IsZero() && time.Since(b.slideStart) >= slideDuration {
		b.slideStart = time.Time{}
		b.invalidate()
	}

	if pressed != 0 {
		b.invalidate()
	}

	if len(b.games) == 0 {
		return nil
	}
	prev, nav := b.grid.Update(pressed, len(b.games))
	if nav {
		b.status = ""
		// The user took over steering; the boot focus no longer applies.
		b.pendingFocus = nil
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
		b.openGameOptions(g)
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

// updatePrompt resolves the Resume / Start Over chooser and returns the request with its savestate slot set when the player confirms. pressed is edge-only: the arbiter gives dialog owners no auto-repeat.
func (b *Browser) updatePrompt(pressed uint32) *LaunchRequest {
	p := b.prompt
	switch p.dlg.update(pressed) {
	case dialogMoved:
		b.sfx.PlayNav()
	case dialogCancelled:
		b.sfx.PlayBack()
		b.prompt = nil // back to the browser without launching
	case dialogConfirmed:
		b.sfx.PlayEnter()
		b.prompt = nil
		if p.dlg.Selected == 0 {
			p.req.Slot = p.slot
		}
		return p.req
	}
	return nil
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

// openGameOptions opens the per-game library entry editor for g.
func (b *Browser) openGameOptions(g GameEntry) {
	b.sfx.PlayEnter()
	b.edit = newGameEdit(g, b.scraper)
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
		b.focusPendingLocked()
	}
	b.mu.Unlock()
	b.invalidate()
}

// artFor returns the artwork slot for the options flow's header thumbnail.
func (b *Browser) artFor(g GameEntry) *artSlot {
	if b.lib == nil {
		return nil
	}
	return b.lib.ArtFor(g, nil, 0, 0)
}

// Draw renders the browser into dst and reports whether dst was modified.
// The retained canvas is re-rendered only when the view changed; the settled
// canvas is blitted whenever dst needs the frame written. Returning false
// lets the app leave the frame unpresented while the launcher is idle.
func (b *Browser) Draw(dst *ebiten.Image) bool {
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
	if b.edit != nil || b.prompt != nil || !b.slideStart.IsZero() {
		b.invalidate()
		b.themeVer = themeVersion.Load()
		b.render(dst, w, h)
		return true
	}

	// transient screens (options, prompt, slide) draw every frame straight to
	// the screen and keep the version moving, so the first settled frame
	// re-renders the canvas instead of blitting one that never saw them.
	if b.edit != nil || b.prompt != nil || !b.slideStart.IsZero() {
		b.invalidate()
		b.themeVer = themeVersion.Load()
		b.render(dst, w, h)
		b.canvasVer = b.version.Load()
		return true
	}

	resize := b.canvas == nil || b.canvas.Bounds().Dx() != w || b.canvas.Bounds().Dy() != h
	themeChanged := b.themeVer != themeVersion.Load()
	version := b.version.Load()
	rendered := resize || themeChanged || b.canvasVer != version
	if rendered {
		if resize {
			if b.canvas != nil {
				b.canvas.Deallocate()
			}
			b.canvas = ebiten.NewImage(w, h)
		}
		b.themeVer = themeVersion.Load()
		b.render(b.canvas, w, h)
		b.canvasVer = version
	}
	dst.DrawImage(b.canvas, nil)
	return true
}

// render draws the whole launcher frame into dst: options flow, status line,
// empty state, grid or carousel, and the launch prompt.
func (b *Browser) render(dst *ebiten.Image, w, h int) {
	dst.Fill(theme.bg)

	if b.edit != nil {
		b.edit.draw(dst, w, h, b.artFor(b.edit.game))
		return
	}

	// Bottom status line or key hints.
	if b.status != "" {
		s := b.status
		if tw := textWidth(s, textSmall, weightRegular); tw > float64(w-32) {
			r := []rune(s)
			s = string(r[:max(1, len(r)*int(w-32)/int(tw))])
		}
		drawStatusLine(dst, h, s)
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
		b.prompt.dlg.draw(dst)
	}
}

// TV grid geometry: larger cards make better use of the screen than the
// previous four-by-four layout.
const (
	gridColumns = 3
	gridRows    = 3
)

// cardOptions builds the ThumbnailOptions every library card shares: the
// scraped art with its wheel logo once decoded, the wheel-titled placeholder
// until then.
func cardOptions(g GameEntry, slot *artSlot, focused bool) ThumbnailOptions {
	opts := ThumbnailOptions{
		Scrim:     true,
		Title:     g.Title,
		Focused:   focused,
		StyleSeed: g.System + "\x00" + g.Title,
	}
	if slot != nil && slot.state == artReady {
		opts.Image = slot.img
		opts.Logo = slot.logo
	}
	opts.WheelTitle = opts.Logo == nil
	return opts
}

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
	var adjacent []int
	for _, pageStart := range []int{start - perPage, start, start + perPage} {
		if pageStart < 0 || pageStart >= len(b.games) {
			continue
		}
		for i := pageStart; i < min(len(b.games), pageStart+perPage); i++ {
			near[artKey(b.games[i])] = true
			if pageStart != start {
				adjacent = append(adjacent, i)
			}
		}
	}

	for i := start; i < end; i++ {
		idx := i - start
		row, col := idx/gridColumns, idx%gridColumns
		x := margin + col*(cardW+gap)
		y := margin + row*(cardH+gap)
		g := b.games[i]
		slot := b.ensureArt(g, near, cardW, cardH)
		drawThumbnail(screen, image.Rect(x, y, x+cardW, y+cardH), cardOptions(g, slot, i == b.grid.cursor))
	}

	// Prefetch the adjacent pages while this one is on screen, so pressing
	// next shows completed cards instead of decoding nine images live.
	for _, i := range adjacent {
		b.ensureArt(b.games[i], near, cardW, cardH)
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
		drawThumbnail(screen, image.Rect(x, cardY, x+cardW, cardY+cardH), cardOptions(g, slot, off == 0))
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

// Version counts published launcher states. The app compares it across
// frames to decide whether the frame is worth presenting.
func (b *Browser) Version() uint64 { return b.version.Load() }

// invalidate marks the retained canvas stale so the next Draw re-renders it.
func (b *Browser) invalidate() { b.version.Add(1) }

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

// --- Game editor ---
//
// gameEdit is the per-game library editor opened by Select in the browser:
// version and core pickers, a ScreenScraper rescrape flow and game deletion.
// It is a small page stack over the shared widgets — uiPage wraps the same
// uiList the menu pages use, the delete confirm is the shared dialog, and the
// rescrape name entry is the shared osk — so the flow carries no machinery
// of its own beyond navigation and domain calls.

// geScreen identifies one screen of the game editor flow.
type geScreen int

const (
	geScreenEdit geScreen = iota
	geScreenVersion
	geScreenCore
	geScreenMatches
	geScreenPreview
	geScreenDelete
	geScreenCount
)

// gameEdit owns the editor's state for one game. All of it lives on the
// Ebiten loop goroutine; scraper calls run on goroutines that post results
// through Browser.dispatch.post.
type gameEdit struct {
	game    GameEntry
	rec     LibraryGame // the library entry this flow edits
	cores   []string    // cores installed for the game's system
	romsDir string
	scraper *Scraper

	pageNav[geScreen]
	pages []uiPage // one per geScreen: heading, rows, cursor, layout, scroll

	status string // transient message shown in place of the key hints

	kb       *oskPrompt  // the rescrape keyboard covers the screen while open
	kbReopen *oskRequest // B on the results reopens the keyboard with this request

	searching      bool
	matches        []ssMatch
	previewLoading bool
	previewArt     ssMatchArt // bytes applied by X
	previewBG      *ebiten.Image
	previewLogo    *ebiten.Image
	chosen         ssMatch

	confirm *dialog // delete confirmation on geScreenDelete
	deleted bool    // set once deleteGame succeeds
}

// newGameEdit opens the editor for g.
func newGameEdit(g GameEntry, scraper *Scraper) *gameEdit {
	ge := &gameEdit{
		game:    g,
		rec:     libraryRecord(g.RomsDir(), g.System, g.Title),
		cores:   AvailableCores(g.System),
		romsDir: g.RomsDir(),
		scraper: scraper,
		pages:   make([]uiPage, geScreenCount),
	}
	ge.pages[geScreenEdit].title = g.Title
	ge.pages[geScreenVersion].title = "Version"
	ge.pages[geScreenCore].title = "Core"
	ge.pages[geScreenMatches].title = "Search Results"
	ge.pages[geScreenPreview].title = "Match"
	ge.pages[geScreenDelete].title = "Delete Game"
	for i := range ge.pages {
		ge.pages[i].layout = listCard
	}
	ge.page = geScreenEdit
	return ge
}

// cur returns the screen on screen; its embedded list owns that screen's rows.
func (ge *gameEdit) cur() *uiPage { return &ge.pages[ge.page] }

// enterPage pushes the current screen for B to unwind to.
func (ge *gameEdit) enterPage(p geScreen) {
	ge.enter(p)
	ge.status = ""
}

// backToParent pops to the screen that opened the current one (the editor at the top level).
func (ge *gameEdit) backToParent() {
	ge.back(geScreenEdit)
	ge.status = ""
}

// geRowKind identifies one row of the editor's main screen.
type geRowKind uint8

const (
	geRowVersion geRowKind = iota
	geRowCore
	geRowRescrape
	geRowDelete
)

// rows builds the editor rows: Version only for multi-version games, Core
// only when several cores are installed for the system.
func (ge *gameEdit) rows() []geRowKind {
	var rows []geRowKind
	if len(ge.game.Versions) > 1 {
		rows = append(rows, geRowVersion)
	}
	if len(ge.cores) > 1 {
		rows = append(rows, geRowCore)
	}
	return append(rows, geRowRescrape, geRowDelete)
}

// items converts the row kinds into list items for drawing.
func (ge *gameEdit) items() []MenuItem {
	rows := ge.rows()
	items := make([]MenuItem, len(rows))
	for i, kind := range rows {
		switch kind {
		case geRowVersion:
			items[i] = MenuItem{label: "Version", value: ge.game.Versions[ge.currentVersionIndex()].Label, chevron: true}
		case geRowCore:
			items[i] = MenuItem{label: "Core", value: coreDisplayName(ge.chosenCore()), chevron: true}
		case geRowRescrape:
			items[i] = MenuItem{label: "Rescrape"}
		case geRowDelete:
			items[i] = MenuItem{label: "Delete", destructive: true}
		}
	}
	return items
}

func (ge *gameEdit) versionItems() []MenuItem {
	items := make([]MenuItem, len(ge.game.Versions))
	for i, v := range ge.game.Versions {
		items[i] = MenuItem{label: v.Label}
	}
	return items
}

func (ge *gameEdit) coreItems() []MenuItem {
	items := make([]MenuItem, len(ge.cores))
	chosen := ge.chosenCore()
	for i, c := range ge.cores {
		on := c == chosen
		items[i] = MenuItem{label: coreDisplayName(c), checked: &on}
	}
	return items
}

func (ge *gameEdit) matchItems() []MenuItem {
	items := make([]MenuItem, len(ge.matches))
	for i, mt := range ge.matches {
		items[i] = MenuItem{label: mt.Name, value: mt.Value()}
	}
	return items
}

// currentVersionIndex returns the remembered version's position, 0 for the original version when nothing is remembered.
func (ge *gameEdit) currentVersionIndex() int {
	for i, v := range ge.game.Versions {
		if v.RelPath == ge.rec.Version {
			return i
		}
	}
	return 0
}

// chosenCore returns the effective core: the one remembered in the library record when still installed, else the system's preferred one.
func (ge *gameEdit) chosenCore() string {
	if slices.Contains(ge.cores, ge.rec.Core) {
		return ge.rec.Core
	}
	if len(ge.cores) > 0 {
		return ge.cores[0]
	}
	return ""
}

func (ge *gameEdit) currentCoreIndex() int {
	for i, core := range ge.cores {
		if core == ge.chosenCore() {
			return i
		}
	}
	return 0
}

// poll rebuilds the screen's rows and polls its list. Screens check B
// themselves because back means different things per screen.
func (ge *gameEdit) poll(pressed uint32, items []MenuItem) listEventKind {
	page := ge.cur()
	page.SetItems(items)
	ev, _ := page.Update(pressed)
	return ev
}

// pickRow runs a picker screen: B backs out, A hands the focused index to
// apply and returns to the editor on success.
func (ge *gameEdit) pickRow(b *Browser, pressed uint32, items []MenuItem, apply func(int) error) {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		b.sfx.PlayBack()
		ge.backToParent()
		return
	}
	if ge.poll(pressed, items) != listConfirm {
		return
	}
	if err := apply(ge.cur().Cursor()); err != nil {
		ge.status = err.Error()
		return
	}
	ge.rec = libraryRecord(ge.romsDir, ge.game.System, ge.game.Title)
	b.sfx.PlayEnter()
	ge.backToParent()
}

// --- Update ---

// update routes one input poll through the open screen; the keyboard overlay
// owns input while it is up. pressed is this frame's edge-detected buttons
// from the app's input arbiter.
func (ge *gameEdit) update(b *Browser, pressed uint32) {
	if ge.kb != nil {
		switch ge.kb.update(pressed) {
		case oskCancel:
			ge.kb = nil
			b.sfx.PlayBack()
		case oskSubmit:
			text := ge.kb.text()
			ge.kb = nil
			req := ge.scrapeOSK(text)
			ge.kbReopen = &req
			ge.startSearch(b, text)
		}
		return
	}

	switch ge.page {
	case geScreenEdit:
		ge.updateEdit(b, pressed)
	case geScreenVersion:
		ge.updateVersion(b, pressed)
	case geScreenCore:
		ge.updateCore(b, pressed)
	case geScreenMatches:
		ge.updateMatches(b, pressed)
	case geScreenPreview:
		ge.updatePreview(b, pressed)
	case geScreenDelete:
		ge.updateDelete(b, pressed)
	}
}

// updateEdit routes the editor's main screen: Version/Core open their pickers,
// Rescrape opens the keyboard, Delete raises the confirmation screen.
func (ge *gameEdit) updateEdit(b *Browser, pressed uint32) {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		b.sfx.PlayBack()
		b.edit = nil
		return
	}
	if ge.poll(pressed, ge.items()) != listConfirm {
		return
	}
	b.sfx.PlayEnter()
	ge.status = ""
	switch ge.rows()[ge.cur().Cursor()] {
	case geRowVersion:
		ge.enterPage(geScreenVersion)
		ge.pages[geScreenVersion].cursor = ge.currentVersionIndex()
	case geRowCore:
		ge.enterPage(geScreenCore)
		ge.pages[geScreenCore].cursor = ge.currentCoreIndex()
	case geRowRescrape:
		ge.kb = &oskPrompt{}
		ge.kb.open(ge.scrapeOSK(ge.game.Title))
		ge.kbReopen = nil
	case geRowDelete:
		ge.confirm = &dialog{
			Title:    "Delete game",
			Body:     "Removes the ROM and its artwork. Savestates are kept.",
			Actions:  []string{"Cancel", "Delete"},
			Selected: 0,
		}
		ge.enterPage(geScreenDelete)
	}
}

// scrapeOSK builds the rescrape keyboard request; the B-reopen path reuses it
// so the heading and hint survive.
func (ge *gameEdit) scrapeOSK(initial string) oskRequest {
	return oskRequest{
		heading: "Rescrape",
		hint:    ge.game.Title + " · " + ge.game.System,
		initial: initial,
	}
}

// updateVersion picks the version to remember and returns to the editor.
func (ge *gameEdit) updateVersion(b *Browser, pressed uint32) {
	ge.pickRow(b, pressed, ge.versionItems(), func(i int) error {
		return librarySetVersion(ge.romsDir, ge.game.System, ge.game.Title, ge.game.Versions[i].RelPath)
	})
}

// updateCore picks the launch core and returns to the editor.
func (ge *gameEdit) updateCore(b *Browser, pressed uint32) {
	ge.pickRow(b, pressed, ge.coreItems(), func(i int) error {
		return librarySetCore(ge.romsDir, ge.game.System, ge.game.Title, ge.cores[i])
	})
}

// updateMatches routes the search-results screen: A previews a match; input is
// inert while a search or preview is in flight, B backs out otherwise.
func (ge *gameEdit) updateMatches(b *Browser, pressed uint32) {
	if ge.searching || ge.previewLoading {
		return
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		b.sfx.PlayBack()
		if ge.kbReopen != nil {
			ge.kb = &oskPrompt{}
			ge.kb.open(*ge.kbReopen)
			ge.kbReopen = nil
		}
		ge.backToParent()
		return
	}
	if ge.poll(pressed, ge.matchItems()) != listConfirm {
		return
	}
	ge.startPreview(b, ge.matches[ge.cur().Cursor()])
}

// updatePreview applies the previewed match on X and backs out on B.
func (ge *gameEdit) updatePreview(b *Browser, pressed uint32) {
	switch {
	case pressed&(1<<DeviceIDJoypadB) != 0:
		b.sfx.PlayBack()
		ge.backToParent()
	case pressed&(1<<DeviceIDJoypadX) != 0 && !ge.previewLoading:
		ge.previewLoading = true
		art := ge.previewArt
		go func() {
			err := ge.scraper.ApplyMatch(ge.game, art)
			b.dispatch.post(func() {
				if b.edit != ge {
					return
				}
				ge.previewLoading = false
				if err != nil {
					ge.status = err.Error()
					return
				}
				ge.rec = libraryRecord(ge.romsDir, ge.game.System, ge.game.Title)
				b.sfx.PlayEnter()
				ge.parents = ge.parents[:0]
				ge.page = geScreenEdit
				ge.status = ""
			})
		}()
	}
}

// updateDelete routes the delete confirmation dialog.
func (ge *gameEdit) updateDelete(b *Browser, pressed uint32) {
	if ge.confirm == nil {
		return
	}
	switch ge.confirm.update(pressed) {
	case dialogCancelled:
		b.sfx.PlayBack()
		ge.confirm = nil
		ge.backToParent()
	case dialogConfirmed:
		if ge.confirm.Selected != 1 {
			b.sfx.PlayBack()
			ge.backToParent()
			return
		}
		if err := ge.deleteGame(b.settings); err != nil {
			ge.status = err.Error()
			ge.backToParent()
			return
		}
		ge.deleted = true
		b.sfx.PlayEnter()
		b.edit = nil
		// The game list changed under the flow: rescan on the next Update.
		b.dispatch.post(b.rescan)
	}
}

// --- Scraper flow ---

// startSearch runs the ScreenScraper name search for the keyboard's text.
func (ge *gameEdit) startSearch(b *Browser, value string) {
	if value == "" {
		ge.status = "Enter a game name"
		return
	}
	if ge.scraper == nil || !ge.scraper.Available() {
		ge.status = "ScreenScraper is not configured"
		return
	}
	ge.status = ""
	ge.searching = true
	ge.enterPage(geScreenMatches)
	ge.pages[geScreenMatches].Reset()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	go func() {
		defer cancel()
		matches, err := ge.scraper.SearchGames(ctx, value)
		b.dispatch.post(func() {
			if b.edit != ge {
				return
			}
			ge.searching = false
			if err != nil {
				ge.status = err.Error()
				return
			}
			if len(matches) == 0 {
				ge.status = "No games found"
				return
			}
			ge.matches = matches
		})
	}()
}

// startPreview fetches a match's art for the preview screen.
func (ge *gameEdit) startPreview(b *Browser, match ssMatch) {
	if ge.scraper == nil {
		ge.status = "ScreenScraper is not configured"
		return
	}
	ge.status = ""
	ge.previewLoading = true
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	go func() {
		defer cancel()
		art, err := ge.scraper.MatchArt(ctx, match)
		var bg, wheel image.Image
		if err == nil {
			if len(art.BG) > 0 {
				bg, _ = decodeImageBytes(art.BG)
			}
			if len(art.Wheel) > 0 {
				wheel, _ = decodeImageBytes(art.Wheel)
			}
		}
		b.dispatch.post(func() {
			if b.edit != ge {
				return
			}
			ge.previewLoading = false
			if err != nil {
				ge.status = err.Error()
				return
			}
			ge.previewArt = art
			ge.chosen = match
			ge.previewBG = ebitenImage(bg)
			ge.previewLogo = ebitenImage(wheel)
			ge.enterPage(geScreenPreview)
		})
	}()
}

// deleteGame removes every ROM file of the game (the scan's grouping key is the base title, so disc sets and hidden playlist tracks go with it), its scraped art and its library entry. Savestates are kept.
func (ge *gameEdit) deleteGame(settings *SettingsStore) error {
	sysDir := filepath.Join(ge.romsDir, ge.game.System)
	err := filepath.WalkDir(sysDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		if !validROMExts[ext] || !strings.EqualFold(parseBaseTitle(name), ge.game.Title) {
			return nil
		}
		if ext == ".cue" || ext == ".m3u" {
			for _, ref := range parsePlaylistRefs(path, ext) {
				_ = os.Remove(filepath.Join(filepath.Dir(path), ref))
			}
		}
		if rmErr := os.Remove(path); rmErr != nil && !os.IsNotExist(rmErr) {
			return rmErr
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("delete %s: %w", ge.game.Title, err)
	}
	removeGameMedia(settings, ge.romsDir, ge.game.System, ge.game.Title)
	return libraryRemove(ge.romsDir, ge.game.System, ge.game.Title)
}

// --- Draw ---

// draw renders the open screen over the browser.
func (ge *gameEdit) draw(screen *ebiten.Image, w, h int, thumb *artSlot) {
	if ge.kb != nil {
		ge.kb.drawPage(screen, theme.bg)
	} else {
		switch ge.page {
		case geScreenEdit:
			ge.drawOptionPage(screen, w, h, len(ge.rows()), ge.game.System, thumb, ge.items())
		case geScreenVersion:
			ge.drawVersion(screen, w, h, thumb)
		case geScreenCore:
			ge.drawOptionPage(screen, w, h, len(ge.cores), ge.game.System+" · Core", thumb, ge.coreItems())
		case geScreenMatches:
			ge.drawMatches(screen, w, h, thumb)
		case geScreenPreview:
			ge.drawPreview(screen, w, h)
		case geScreenDelete:
			ge.drawDelete(screen)
		}
	}
	ge.drawFooter(screen, w, h)
}

// drawCard paints the modal with the game header and returns the rect its rows are drawn in.
func (ge *gameEdit) drawCard(screen *ebiten.Image, w, h, rowH, rowCount int, subtitle string, thumb *artSlot) image.Rectangle {
	const panelW = 420
	headerH := 84
	panelH := headerH + rowCount*rowH + 12
	x := (w - panelW) / 2
	y := (h - panelH) / 2
	drawModal(screen, image.Rect(x, y, x+panelW, y+panelH))

	opts := ThumbnailOptions{Filter: ebiten.FilterLinear}
	if thumb != nil && thumb.state == artReady && thumb.img != nil {
		opts.Image = thumb.img
	} else {
		opts.Emblem = true
	}
	drawThumbnail(screen, image.Rect(x+20, y+16, x+72, y+68), opts)
	drawText(screen, ge.game.Title, float64(x+88), float64(y+18),
		TextOptions{Size: textTitle, Weight: weightSemiBold})
	drawText(screen, subtitle, float64(x+88), float64(y+22+int(textHeight("Ay", textTitle, weightSemiBold))),
		TextOptions{Size: textSmall, Color: theme.textMuted})
	drawSurface(screen, image.Rect(x+20, y+76, x+panelW-20, y+77), SurfaceOptions{Radius: 0, Fill: theme.border})
	return image.Rect(x, y+headerH, x+panelW, y+headerH+rowCount*rowH)
}

// drawRows renders the card header plus the screen's row list.
func (ge *gameEdit) drawRows(screen *ebiten.Image, w, h int, rowH, rowCount int, subtitle string, thumb *artSlot, items []MenuItem) {
	r := ge.drawCard(screen, w, h, rowH, rowCount, subtitle, thumb)
	page := ge.cur()
	page.SetItems(items)
	page.Draw(screen, r)
}

// drawOptionPage renders a picker screen: the card header plus up to
// Capacity visible rows of items.
func (ge *gameEdit) drawOptionPage(screen *ebiten.Image, w, h int, count int, subtitle string, thumb *artSlot, items []MenuItem) {
	const rowH = 44
	visible := min(count, ge.cur().Capacity(h-200))
	ge.drawRows(screen, w, h, rowH, visible, subtitle, thumb, items)
}

func (ge *gameEdit) drawVersion(screen *ebiten.Image, w, h int, thumb *artSlot) {
	subtitle := fmt.Sprintf("%s · %d versions", ge.game.System, len(ge.game.Versions))
	ge.drawOptionPage(screen, w, h, len(ge.game.Versions), subtitle, thumb, ge.versionItems())
}

func (ge *gameEdit) drawMatches(screen *ebiten.Image, w, h int, thumb *artSlot) {
	const rowH = 44
	if ge.searching {
		r := ge.drawCard(screen, w, h, rowH, 1, "Searching…", thumb)
		drawRow(screen, image.Rect(r.Min.X+16, r.Min.Y, r.Max.X-16, r.Min.Y+rowH-8),
			RowOptions{Label: "Searching ScreenScraper…", Filled: true})
		return
	}
	subtitle := fmt.Sprintf("%s · %d results", ge.game.System, len(ge.matches))
	ge.drawOptionPage(screen, w, h, len(ge.matches), subtitle, thumb, ge.matchItems())
}

func (ge *gameEdit) drawPreview(screen *ebiten.Image, w, h int) {
	drawModal(screen, image.Rect(0, 0, w, h))

	const cardW = 360
	cardH := h * 55 / 100
	x := (w - cardW) / 2
	y := (h-cardH)/2 - 10
	opts := ThumbnailOptions{
		Image:      ge.previewBG,
		Logo:       ge.previewLogo,
		WheelTitle: ge.previewLogo == nil,
		Emblem:     ge.previewBG == nil,
		Scrim:      true,
		Focused:    true,
		Filter:     ebiten.FilterLinear,
	}
	drawThumbnail(screen, image.Rect(x, y, x+cardW, y+cardH), opts)

	titleY := y + cardH + 14
	drawText(screen, ge.chosen.Name, float64(w/2), float64(titleY),
		TextOptions{Size: textTitle, Weight: weightSemiBold, Align: alignCenter})
	drawText(screen, ge.chosen.Value(), float64(w/2), float64(titleY+6+int(textHeight("Ay", textTitle, weightSemiBold))),
		TextOptions{Size: textSmall, Color: theme.textMuted, Align: alignCenter})

	if ge.previewLoading {
		drawText(screen, "Saving…", float64(w/2), float64(h-70), TextOptions{Size: textSmall, Color: theme.textMuted, Align: alignCenter})
	}
}

func (ge *gameEdit) drawDelete(screen *ebiten.Image) {
	if ge.confirm != nil {
		ge.confirm.draw(screen)
	}
}

// drawFooter paints the screen's key hints, or the pending status message.
func (ge *gameEdit) drawFooter(screen *ebiten.Image, w, h int) {
	if ge.status != "" {
		drawStatusLine(screen, h, ge.status)
		return
	}
	var hints []barItem
	switch ge.page {
	case geScreenEdit, geScreenVersion, geScreenCore, geScreenMatches:
		hints = []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Back"}}
	case geScreenPreview:
		hints = []barItem{{Badge: "X", Text: "Set"}, {Badge: "B", Text: "Back"}}
	case geScreenDelete:
		hints = []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Cancel"}}
	}
	if ge.kb != nil {
		hints = []barItem{{Badge: "A", Text: "Type"}, {Badge: "B", Text: "Cancel"}}
	}
	drawKeyHints(screen, 16, h-32, hints, false)
}
