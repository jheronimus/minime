package shell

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

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/util"

	"github.com/hajimehoshi/ebiten/v2"
)

// Browser is the game list view: it owns the on-screen navigation state
// (cursor, overlays, slide animation) and renders the library that
// game.GameLibrary scans and watches. All ROM scanning, filewatching, scraping
// and artwork decoding live in library.go; this file is presentation and
// input only.
type Browser struct {
	lib *game.GameLibrary // nil in tests; the view then uses games directly

	mu       sync.RWMutex
	roots    []string // mirrors lib roots; tests set it directly
	games    []game.GameEntry
	gamesGen uint64 // bumped on every games assignment; itemsGen is the generation shelf.items was built from
	itemsGen uint64
	shelf    MenuList        // the library: ListGrid on TV, ListCarousel handheld
	near     map[string]bool // reused art window; rebuilt per frame, never reallocated
	lastDraw time.Time
	status   string

	// edit owns the per-game editor while it is open; the browser does not
	// navigate while it is up.
	edit *gameEdit

	// hdmi switches the launcher to the TV grid layout: a 3×3 page of cards
	// with row/column rollover instead of the horizontal carousel.
	hdmi bool

	// prompt holds the resume / start-over chooser while it is open; the
	// browser does not navigate while it is up.
	prompt *launchPrompt
	sfx    *SoundEffects

	// scraper is kept for the game options flow's interactive search.
	scraper *game.Scraper

	// settings backs the persisted last-game focus and is forwarded to the
	// library so reconcile can clear it when the game is removed.
	settings *platform.SettingsStore
	// pendingFocus is the persisted last-played game the cursor moves to
	// once it appears in the scan; the data card may mount after boot.
	pendingFocus *platform.LastGame

	// dispatch hands results from background workers (rescrape search,
	// preview, apply) to the Update goroutine, the only writer of UI state.
	dispatch Dispatcher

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
// one. Sounds, game.Scraper and platform.Settings are optional so tests can build a view
// with nothing around it.
type BrowserConfig struct {
	Root     string
	Roots    []string
	Sounds   *SoundEffects
	Scraper  *game.Scraper
	Settings *platform.SettingsStore
}

// NewBrowser scans the configured roots and starts watching them for changes.
func NewBrowser(cfg BrowserConfig) *Browser {
	if len(cfg.Roots) > 0 {
		cfg.Root = cfg.Roots[0]
	}
	b := &Browser{
		roots:    []string{cfg.Root},
		dispatch: NewDispatcher(),
		sfx:      cfg.Sounds,
		scraper:  cfg.Scraper,
		near:     make(map[string]bool, 16),
	}
	b.shelf.kind = ListCarousel
	b.shelf.cols = gridColumns
	b.lib = game.NewGameLibrary(cfg.Root)
	b.lib.SetArtRelease(forgetArt)
	b.lib.SetNotify(func() {
		b.refreshGames()
		b.Invalidate()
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
	b.Invalidate()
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
	b.gamesGen++
	b.shelf.Clamp(len(games))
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
func (b *Browser) SetSettings(s *platform.SettingsStore) {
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
	b.Invalidate()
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
			b.shelf.sel = i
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

// RepeatDirs reports the auto-repeat the app's button arbiter should apply while
// the browser owns input: the resume prompt is modal (no repeat) while the grid
// and game editor scroll.
func (b *Browser) RepeatDirs() uint32 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.prompt != nil {
		return 0
	}
	return platform.UIRepeatDirs
}

// SetHDMIMode switches between the handheld carousel and the TV grid.
func (b *Browser) SetHDMIMode(on bool) {
	b.mu.Lock()
	b.hdmi = on
	b.shelf.kind = ListCarousel
	if on {
		b.shelf.kind = ListGrid
	}
	b.mu.Unlock()
	if b.lib != nil {
		if on {
			b.lib.SetArtLimit(3 * gridColumns * gridRows)
		} else {
			b.lib.SetArtLimit(8)
		}
	}
	b.Invalidate()
}

// SetStatus sets a brief status/error message shown at the bottom of the browser.
func (b *Browser) SetStatus(msg string) {
	b.mu.Lock()
	b.status = msg
	b.mu.Unlock()
	b.Invalidate()
}

// Update processes navigation input and returns a game.LaunchRequest if a game is chosen. pressed is this frame's edge-detected buttons from the app's input arbiter.
func (b *Browser) Update(pressed uint32) *game.LaunchRequest {
	b.dispatch.Drain()
	b.refreshGames()
	return b.update(pressed)
}

// update routes one input poll through the open overlays and the list itself.
func (b *Browser) update(pressed uint32) *game.LaunchRequest {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.edit != nil {
		b.edit.update(b, pressed)
		return nil
	}
	if b.prompt != nil {
		return b.updatePrompt(pressed)
	}

	if pressed != 0 {
		b.Invalidate()
	}

	if len(b.games) == 0 {
		return nil
	}
	prev := b.shelf.sel
	if b.shelf.Move(pressed) {
		b.status = ""
		// The user took over steering; the boot focus no longer applies.
		b.pendingFocus = nil
		// Carousel only: the glide starts one card past the opposite end on a
		// wrap, so the strip still travels the short way round.
		if !b.hdmi && len(b.games) > 1 {
			b.shelf.GlideTo(prev, len(b.games))
		}
		b.sfx.PlayCard()
	}
	g := b.games[b.shelf.sel]
	// Start launches immediately, A launches, and Select opens the game
	// options menu.
	if pressed&(1<<platform.DeviceIDJoypadStart) != 0 {
		return b.beginLaunch(g)
	}
	if pressed&(1<<platform.DeviceIDJoypadA) != 0 {
		return b.beginLaunch(g)
	}
	if pressed&(1<<platform.DeviceIDJoypadSelect) != 0 {
		b.openGameOptions(g)
	}
	return nil
}

// beginLaunch resolves the game's version before handing it to withPrompt.
func (b *Browser) beginLaunch(g game.GameEntry) *game.LaunchRequest {
	return b.withPrompt(b.launchOrPick(g))
}

// withPrompt shows the resume prompt when the game already has savestates, so progress is never resumed or restarted by accident. It returns the request only when launching can proceed directly.
func (b *Browser) withPrompt(req *game.LaunchRequest) *game.LaunchRequest {
	if req == nil {
		return nil
	}
	if p := newLaunchPrompt(req, game.SaveDirFor(req)); p != nil {
		b.prompt = p
		return nil
	}
	return req
}

// updatePrompt resolves the Resume / Start Over chooser and returns the request with its savestate slot set when the player confirms. pressed is edge-only: the arbiter gives Dialog owners no auto-repeat.
func (b *Browser) updatePrompt(pressed uint32) *game.LaunchRequest {
	p := b.prompt
	switch p.dlg.Update(pressed) {
	case DialogMoved:
		b.sfx.PlayNav()
	case DialogCancelled:
		b.sfx.PlayBack()
		b.prompt = nil // back to the browser without launching
	case DialogConfirmed:
		b.sfx.PlayEnter()
		b.prompt = nil
		if p.dlg.sel == 0 {
			p.req.Slot = p.slot
		}
		return p.req
	}
	return nil
}

// launchOrPick resolves the version to launch: the one remembered in the game's library record, else the game's original (first detected) version.
func (b *Browser) launchOrPick(g game.GameEntry) *game.LaunchRequest {
	if len(g.Versions) > 1 {
		if saved := game.LibraryRecord(g.RomsDir(), g.System, g.Title).Version; saved != "" {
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
func (b *Browser) openGameOptions(g game.GameEntry) {
	b.sfx.PlayEnter()
	b.edit = newGameEdit(g, b.scraper)
}

// buildLaunch resolves the launch core before handing the request out.
func (b *Browser) buildLaunch(system, romPath, root, title string) *game.LaunchRequest {
	corePath, err := b.coreFor(filepath.Join(root, "roms"), system, title)
	if err != nil {
		b.status = err.Error()
		return nil
	}
	b.status = ""
	return &game.LaunchRequest{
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
	if core := game.LibraryRecord(romsDir, system, title).Core; core != "" && game.CorePath(core) != "" {
		return game.CorePath(core), nil
	}
	return game.ResolveCorePath(system)
}

// rescan refreshes the game list after on-card changes (the options flow's
// delete path). With a library attached the domain owns the scan; tests
// without one rescan straight into the view.
func (b *Browser) rescan() {
	if b.lib != nil {
		b.lib.Rescan()
		b.refreshGames()
		return
	}
	b.mu.RLock()
	roots := slices.Clone(b.roots)
	b.mu.RUnlock()
	games, err := game.ScanROMs(roots...)
	b.mu.Lock()
	if err == nil {
		b.games = games
		b.gamesGen++
		b.shelf.Clamp(len(games))
		b.focusPendingLocked()
	}
	b.mu.Unlock()
	b.Invalidate()
}

// artFor returns the artwork slot for the options flow's header thumbnail.
func (b *Browser) artFor(g game.GameEntry) *game.ArtSlot {
	if b.lib == nil {
		return nil
	}
	return b.lib.ArtFor(g, nil, 0, 0)
}

// Draw renders the browser into dst, which reports whether dst was written.
// The retained canvas is re-rendered only when the view changed. A stale
// canvas is always redrawn and blitted, because the screen may hold a frame
// from before the change (a game that has just exited); only a current canvas
// waits for present, so an idle launcher still writes nothing and Ebiten
// skips the buffer swap.
func (b *Browser) Draw(dst *ebiten.Image, present bool) bool {
	if b.lib != nil {
		b.lib.DrainArt()
	}

	b.mu.RLock()
	defer b.mu.RUnlock()

	w := dst.Bounds().Dx()
	h := dst.Bounds().Dy()

	// Transient screens and a moving carousel draw straight to the screen.
	// The retained canvas is only written by the settled path below, so the
	// frame the glide ends on has to re-render it or the next frame blits a
	// canvas from before the scroll.
	transient := b.edit != nil || b.prompt != nil
	if !transient && b.shelf.kind == ListCarousel {
		b.shelf.Glide(b.frameDt())
		transient = b.shelf.gliding
	}
	if transient {
		// canvasVer is deliberately left stale: the canvas never saw this
		// frame, so the settled path below must rewrite it before blitting.
		b.Invalidate()
		b.themeVer = themeVersion.Load()
		b.render(dst, w, h)
		return true
	}
	b.settleGlide()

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
	} else if !present {
		// The canvas is current and nothing asked to present it, so the screen
		// still holds the last presented frame. Declining here keeps an idle
		// launcher from paying for a buffer swap.
		return false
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

	b.drawGames(dst, w, h)

	// Bottom status line or key hints.
	if b.status != "" {
		s := b.status
		if tw := TextWidth(s, textSmall, weightRegular); tw > float64(w-32) {
			r := []rune(s)
			s = string(r[:max(1, len(r)*int(w-32)/int(tw))])
		}
		drawStatusLine(dst, h, s)
	} else {
		drawKeyHints(dst, 16, h-32, b.shelf.FocusedHints(), false)
	}

	if b.prompt != nil {
		b.prompt.dlg.Draw(dst)
	}
}

// TV grid geometry: larger cards make better use of the screen than the
// previous four-by-four layout.
const (
	gridColumns = 3
	gridRows    = 3
)

// artMedia builds the Media for one game card: the scraped art and logo once
// decoded, empty until then.
func artMedia(g game.GameEntry, slot *game.ArtSlot) Media {
	if slot != nil && slot.Ready() {
		return Media{Image: slot.Image(), Logo: slot.Logo()}
	}
	return Media{}
}

// syncItems keeps the shelf's rows in step with the game list, rebuilding the
// names only when the scan changes — a rename keeps the count but not the
// titles, so the generation, not the length, is the invalidation signal.
func (b *Browser) syncItems() {
	if len(b.shelf.items) == len(b.games) && b.itemsGen == b.gamesGen {
		return
	}
	// Every card advertises the same keys: A plays, Select edits the game's
	// options, and Menu opens the launcher's system menu.
	hints := []barItem{
		{Badge: "A", Text: "Play"},
		{Badge: "SELECT", Text: "Edit"},
		{Badge: "MENU", Text: "Settings"},
	}
	b.shelf.items = make([]MenuItem, len(b.games))
	for i, g := range b.games {
		b.shelf.items[i] = MenuItem{name: g.Title, hints: hints}
	}
	b.itemsGen = b.gamesGen
	b.shelf.Clamp(len(b.games))
}

// settleGlide snaps the strip to the cursor once it has stopped moving, so a
// canvas rendered after a scroll is drawn at the final position.
func (b *Browser) settleGlide() {
	if !b.shelf.gliding {
		b.shelf.glide = float64(b.shelf.sel)
	}
}

// frameDt is the time since the last Draw, clamped so a long stall does not
// fling the carousel strip across the screen.
func (b *Browser) frameDt() time.Duration {
	now := time.Now()
	dt := now.Sub(b.lastDraw)
	b.lastDraw = now
	return min(max(dt, 0), 50*time.Millisecond)
}

// drawGames paints the library through the shared art-list renderer. It also
// owns the art window: the cards the cursor can reach stay decoded, the rest
// are free to evict.
func (b *Browser) drawGames(dst *ebiten.Image, w, h int) {
	cardW, cardH := cardSize(b.shelf.kind, w, h)
	b.shelf.empty = "No games found\nAdd games to roms/<system> to get started"
	b.syncItems()

	// The window the renderer draws, plus one card either side so a step has
	// its neighbour decoded before it slides in. Only these cards are touched
	// per frame; the rest keep the art they already had.
	from, to := b.shelf.visible(len(b.games))
	from, to = max(0, from-1), min(len(b.games), to+1)

	clear(b.near)
	for i := from; i < to; i++ {
		b.near[game.ArtKey(b.games[i])] = true
	}
	for i := from; i < to; i++ {
		b.shelf.items[i].media = artMedia(b.games[i], b.ensureArt(b.games[i], b.near, cardW, cardH))
	}
	b.shelf.Draw(dst, image.Rect(0, 0, w, h))
}

// cardSize is the card box an art list lays out at this view size.
func cardSize(kind MenuKind, w, h int) (int, int) {
	if kind == ListGrid {
		r := gridBounds(w, h)
		return r.Dx() / max(1, gridColumns), r.Dy() / gridRows
	}
	return w * 68 / 100, h * 70 / 100
}

// ensureArt returns the artwork slot for a game through the library's decode
// cache; nil when no library is attached (tests).
func (b *Browser) ensureArt(g game.GameEntry, near map[string]bool, thumbW, thumbH int) *game.ArtSlot {
	if b.lib == nil {
		return nil
	}
	return b.lib.ArtFor(g, near, thumbW, thumbH)
}

// Invalidate marks the retained canvas stale so the next Draw re-renders it.
func (b *Browser) Invalidate() { b.version.Add(1) }

// InvalidateArt drops the cached artwork for a game so the next Draw reloads it from disk. Called by the scraper when new art has landed.
func (b *Browser) InvalidateArt(system, title string) {
	if b.lib != nil {
		b.lib.InvalidateArt(system, title)
	}
}

// --- Game editor ---
//
// gameEdit is the per-game library editor opened by Select in the browser:
// version and core pickers, a ScreenScraper rescrape flow and game deletion.
// It is a small page stack over the shared widgets — uiPage wraps the same
// uiList the menu pages use, the delete confirm is the shared Dialog, and the
// rescrape name entry is the shared osk — so the flow carries no machinery
// of its own beyond navigation and domain calls.

// geScreen identifies one screen of the game editor flow.
const (
	geScreenEdit = iota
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
	game    game.GameEntry
	rec     game.LibraryGame // the library entry this flow edits
	cores   []string         // cores installed for the game's system
	romsDir string
	scraper *game.Scraper

	ListStack

	status string // transient message shown in place of the key hints

	kb       *oskPrompt  // the rescrape keyboard covers the screen while open
	kbReopen *oskRequest // B on the results reopens the keyboard with this request

	searching      bool
	matches        []game.SSMatch
	previewLoading bool
	previewArt     game.SSMatchArt // bytes applied by X
	previewBG      *ebiten.Image
	previewLogo    *ebiten.Image
	chosen         game.SSMatch

	confirm *Dialog // delete confirmation on geScreenDelete
	deleted bool    // set once deleteGame succeeds
}

// newGameEdit opens the editor for g.
func newGameEdit(g game.GameEntry, scraper *game.Scraper) *gameEdit {
	ge := &gameEdit{
		game:      g,
		rec:       game.LibraryRecord(g.RomsDir(), g.System, g.Title),
		cores:     game.AvailableCores(g.System),
		romsDir:   g.RomsDir(),
		scraper:   scraper,
		ListStack: NewListStack(geScreenCount),
	}
	ge.lists[geScreenEdit].title = g.Title
	ge.lists[geScreenVersion].title = "Version"
	ge.lists[geScreenCore].title = "Core"
	ge.lists[geScreenMatches].title = "Search results"
	ge.lists[geScreenPreview].title = "Match"
	ge.lists[geScreenDelete].title = "Delete game"
	for i := range ge.lists {
		ge.lists[i].kind = ListCard
	}
	ge.page = geScreenEdit
	return ge
}

// cur returns the screen on screen; its embedded list owns that screen's rows.
func (ge *gameEdit) cur() *MenuList { return ge.Cur() }

// enterPage pushes the current screen for B to unwind to.
func (ge *gameEdit) enterPage(p int) {
	ge.Enter(int(p))
	ge.status = ""
}

// backToParent pops to the screen that opened the current one (the editor at the top level).
func (ge *gameEdit) backToParent() {
	ge.Back(geScreenEdit)
	ge.status = ""
}

// editItems builds the editor's main rows: Version only for multi-version
// games, game.Core only when several cores are installed for the system. Each row
// carries the behaviour A runs, so the screen needs no tag to switch on.
func (ge *gameEdit) editItems() []MenuItem {
	var items []MenuItem
	if len(ge.game.Versions) > 1 {
		items = append(items, MenuItem{
			name:    "Version",
			value:   ge.game.Versions[ge.currentVersionIndex()].Label,
			chevron: true,
			open: func() Signal {
				ge.enterPage(geScreenVersion)
				ge.lists[geScreenVersion].sel = ge.currentVersionIndex()
				return signalNone
			},
		})
	}
	if len(ge.cores) > 1 {
		items = append(items, MenuItem{
			name:    "Core",
			value:   game.CoreDisplayName(ge.chosenCore()),
			chevron: true,
			open: func() Signal {
				ge.enterPage(geScreenCore)
				ge.lists[geScreenCore].sel = ge.currentCoreIndex()
				return signalNone
			},
		})
	}
	return append(items,
		MenuItem{name: "Rescrape", open: func() Signal {
			ge.kb = &oskPrompt{}
			ge.kb.open(ge.scrapeOSK(ge.game.Title))
			ge.kbReopen = nil
			return signalNone
		}},
		MenuItem{name: "Delete", destructive: true, open: func() Signal {
			dlg := NewDialog("Delete game", "Removes the ROM and its artwork. Savestates are kept.", "Cancel", "Delete")
			ge.confirm = &dlg
			ge.enterPage(geScreenDelete)
			return signalNone
		}},
	)
}

func (ge *gameEdit) versionItems() []MenuItem {
	items := make([]MenuItem, len(ge.game.Versions))
	for i, v := range ge.game.Versions {
		items[i] = MenuItem{name: v.Label}
	}
	return items
}

func (ge *gameEdit) coreItems() []MenuItem {
	items := make([]MenuItem, len(ge.cores))
	chosen := ge.chosenCore()
	for i, c := range ge.cores {
		on := c == chosen
		items[i] = MenuItem{name: game.CoreDisplayName(c), checked: on}
	}
	return items
}

func (ge *gameEdit) matchItems() []MenuItem {
	items := make([]MenuItem, len(ge.matches))
	for i, mt := range ge.matches {
		items[i] = MenuItem{name: mt.Name, value: mt.Value()}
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
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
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
	ge.rec = game.LibraryRecord(ge.romsDir, ge.game.System, ge.game.Title)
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

// updateEdit routes the editor's main screen: each row's open runs its
// picker, keyboard or confirmation.
func (ge *gameEdit) updateEdit(b *Browser, pressed uint32) {
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		b.sfx.PlayBack()
		b.edit = nil
		return
	}
	if ge.poll(pressed, ge.editItems()) != listConfirm {
		return
	}
	b.sfx.PlayEnter()
	ge.status = ""
	if it := ge.cur().Selected(); it.open != nil {
		it.open()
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
		return game.LibrarySetVersion(ge.romsDir, ge.game.System, ge.game.Title, ge.game.Versions[i].RelPath)
	})
}

// updateCore picks the launch core and returns to the editor.
func (ge *gameEdit) updateCore(b *Browser, pressed uint32) {
	ge.pickRow(b, pressed, ge.coreItems(), func(i int) error {
		return game.LibrarySetCore(ge.romsDir, ge.game.System, ge.game.Title, ge.cores[i])
	})
}

// updateMatches routes the search-results screen: A previews a match; input is
// inert while a search or preview is in flight, B backs out otherwise.
func (ge *gameEdit) updateMatches(b *Browser, pressed uint32) {
	if ge.searching || ge.previewLoading {
		return
	}
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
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
	case pressed&(1<<platform.DeviceIDJoypadB) != 0:
		b.sfx.PlayBack()
		ge.backToParent()
	case pressed&(1<<platform.DeviceIDJoypadX) != 0 && !ge.previewLoading:
		ge.previewLoading = true
		art := ge.previewArt
		go func() {
			err := ge.scraper.ApplyMatch(ge.game, art)
			b.dispatch.Post(func() {
				if b.edit != ge {
					return
				}
				ge.previewLoading = false
				if err != nil {
					ge.status = err.Error()
					return
				}
				ge.rec = game.LibraryRecord(ge.romsDir, ge.game.System, ge.game.Title)
				b.sfx.PlayEnter()
				ge.Reset(geScreenEdit)
				ge.status = ""
			})
		}()
	}
}

// updateDelete routes the delete confirmation Dialog.
func (ge *gameEdit) updateDelete(b *Browser, pressed uint32) {
	if ge.confirm == nil {
		return
	}
	switch ge.confirm.Update(pressed) {
	case DialogCancelled:
		b.sfx.PlayBack()
		ge.confirm = nil
		ge.backToParent()
	case DialogConfirmed:
		if ge.confirm.sel != 1 {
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
		b.dispatch.Post(b.rescan)
	}
}

// --- game.Scraper flow ---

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
	ge.Cur().Reset()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	go func() {
		defer cancel()
		matches, err := ge.scraper.SearchGames(ctx, value)
		b.dispatch.Post(func() {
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
func (ge *gameEdit) startPreview(b *Browser, match game.SSMatch) {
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
				bg, _ = util.DecodeImageBytes(art.BG)
			}
			if len(art.Wheel) > 0 {
				wheel, _ = util.DecodeImageBytes(art.Wheel)
			}
		}
		b.dispatch.Post(func() {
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
func (ge *gameEdit) deleteGame(settings *platform.SettingsStore) error {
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
		if !game.ValidROMExts[ext] || !strings.EqualFold(game.ParseBaseTitle(name), ge.game.Title) {
			return nil
		}
		if ext == ".cue" || ext == ".m3u" {
			for _, ref := range game.ParsePlaylistRefs(path, ext) {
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
	game.RemoveGameMedia(settings, ge.romsDir, ge.game.System, ge.game.Title)
	return game.LibraryRemove(ge.romsDir, ge.game.System, ge.game.Title)
}

// --- Draw ---

// draw renders the open screen over the browser.
func (ge *gameEdit) draw(screen *ebiten.Image, w, h int, thumb *game.ArtSlot) {
	if ge.kb != nil {
		ge.kb.drawPage(screen, theme.bg)
		ge.drawHints(screen, h)
		return
	}

	page := ge.cur()
	page.media = artMedia(ge.game, thumb)
	page.subtitle = ge.subtitle()

	switch ge.page {
	case geScreenPreview:
		drawModal(screen, image.Rect(0, 0, w, h))
		drawMedia(screen, image.Rect((w-360)/2, (h-h*55/100)/2-10, (w-360)/2+360, (h-h*55/100)/2-10+h*55/100),
			Media{Image: ge.previewBG, Logo: ge.previewLogo}, ge.chosen.Name, "", true, false)
		drawRow(screen, image.Rect(24, h-96, w-24, h-56),
			MenuItem{name: ge.chosen.Name, value: ge.chosen.Value()}, false, rowStyle{centered: true})
	case geScreenDelete:
		if ge.confirm != nil {
			ge.confirm.Draw(screen)
		}
	default:
		page.SetItems(ge.pageItems())
		page.Draw(screen, screen.Bounds())
	}
	ge.drawHints(screen, h)
}

// subtitle is the card header's second line: what the screen is showing.
func (ge *gameEdit) subtitle() string {
	switch ge.page {
	case geScreenVersion:
		return fmt.Sprintf("%s · %d versions", ge.game.System, len(ge.game.Versions))
	case geScreenCore:
		return ge.game.System + " · Core"
	case geScreenMatches:
		if ge.searching {
			return ge.game.System + " · Searching…"
		}
		return fmt.Sprintf("%s · %d results", ge.game.System, len(ge.matches))
	}
	return ge.game.System
}

// pageItems is the row set the current screen shows.
func (ge *gameEdit) pageItems() []MenuItem {
	switch ge.page {
	case geScreenVersion:
		return ge.versionItems()
	case geScreenCore:
		return ge.coreItems()
	case geScreenMatches:
		if ge.searching {
			return []MenuItem{{name: "Searching ScreenScraper…"}}
		}
		return ge.matchItems()
	}
	return ge.editItems()
}

// drawHints paints the screen's key hints, or the pending status message. The
// hints come from the focused row when it advertises any; the match preview has
// no list of its own, so it names its own keys.
func (ge *gameEdit) drawHints(screen *ebiten.Image, h int) {
	if ge.status != "" {
		drawStatusLine(screen, h, ge.status)
		return
	}
	var hints []barItem
	switch {
	case ge.kb != nil:
		hints = []barItem{{Badge: "A", Text: "Type"}, {Badge: "B", Text: "Cancel"}}
	case ge.page == geScreenPreview:
		// The preview has no list of its own: X sets the art, B backs out.
		hints = []barItem{{Badge: "X", Text: "Set"}, {Badge: "B", Text: "Back"}}
	case ge.page == geScreenDelete:
		hints = []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Cancel"}}
	default:
		if hints = ge.cur().FocusedHints(); hints == nil {
			hints = []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Back"}}
		}
	}
	drawKeyHints(screen, 16, h-32, hints, false)
}

// SetScraper attaches the scraper after construction: the scraper itself needs
// the browser's art-invalidation and status callbacks, so it cannot be a
// BrowserConfig field.
func (b *Browser) SetScraper(s *game.Scraper) {
	b.scraper = s
	if b.lib != nil {
		b.lib.SetScraper(s)
	}
}
