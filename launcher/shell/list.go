// list.go is the game list: the launcher's main screen. It owns the scanned
// library (game.GameLibrary), the cursor over it, the art it decodes and the
// one presentation it draws — a row of full-bleed cards, or a TV grid.
package shell

import (
	"context"
	"fmt"
	"image"
	"math"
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

// Shelf is the game list view: it owns the on-screen navigation state
// (cursor, overlays, slide animation) and renders the library that
// game.GameLibrary scans and watches. All ROM scanning, filewatching, scraping
// and artwork decoding live in library.go; this file is presentation and
// input only.
type Shelf struct {
	lib *game.GameLibrary // nil in tests; the view then uses games directly

	mu       sync.RWMutex
	roots    []string // mirrors lib roots; tests set it directly
	games    []game.Game
	gamesGen uint64 // bumped on every games assignment; itemsGen is the generation items was built from
	itemsGen uint64
	items    []row           // the library rows, rebuilt when the scan changes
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
	// browser does not navigate while it is up. pendingLaunch and promptSlot
	// are the game and slot the answer applies to.
	prompt        *Dialog
	pendingLaunch game.Game
	promptSlot    int
	sfx           *SoundEffects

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
	canvas    *ebiten.Image
	version   atomic.Uint64
	canvasVer uint64

	// sel is the cursor's card and glide is where the strip sits, in cards.
	sel     int
	glide   float64
	gliding bool
}

// ListConfig carries the launcher screen's dependencies. Root is the
// primary ROM root; Roots overrides it when the cards domain has more than
// one. Sounds, game.Scraper and platform.Settings are optional so tests can
// build a view with nothing around it.
type ListConfig struct {
	Root     string
	Roots    []string
	Sounds   *SoundEffects
	Scraper  *game.Scraper
	Settings *platform.SettingsStore
}

// NewList scans the configured roots and starts watching them for changes.
func NewShelf(cfg ListConfig) *Shelf {
	if len(cfg.Roots) > 0 {
		cfg.Root = cfg.Roots[0]
	}
	b := &Shelf{
		roots:    []string{cfg.Root},
		dispatch: NewDispatcher(),
		sfx:      cfg.Sounds,
		scraper:  cfg.Scraper,
		near:     make(map[string]bool, 16),
	}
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
func (b *Shelf) refreshGames() {
	if b.lib == nil {
		return
	}
	games := b.lib.Games()
	b.mu.Lock()
	b.games = games
	b.gamesGen++
	b.sel = min(b.sel, max(0, len(games)-1))
	b.focusPendingLocked()
	b.mu.Unlock()
}

// SetRoots replaces the scanned ROM roots, e.g. when a data card is inserted or
// removed, and rescans immediately so the list reflects the new cards.
func (b *Shelf) SetRoots(romsDirs []string) {
	b.mu.Lock()
	b.roots = slices.Clone(romsDirs)
	b.mu.Unlock()
	if b.lib != nil {
		b.lib.SetRoots(romsDirs)
	}
}

// SetSettings attaches the settings store: its persisted last game seeds the
// boot focus, and the library clears the pointer when that game is removed.
func (b *Shelf) SetSettings(s *platform.SettingsStore) {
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
func (b *Shelf) focusPending() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.focusPendingLocked()
}

func (b *Shelf) focusPendingLocked() {
	f := b.pendingFocus
	if f == nil {
		return
	}
	for i, g := range b.games {
		if g.Root == f.Root && g.System == f.System && strings.EqualFold(g.Title, f.Title) {
			b.sel = i
			b.pendingFocus = nil
			return
		}
	}
}

// Close stops the library's background goroutines and releases the canvas.
func (b *Shelf) Close() error {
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
func (b *Shelf) RepeatDirs() uint32 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.prompt != nil {
		return 0
	}
	return platform.UIRepeatDirs
}

// SetHDMIMode switches between the handheld carousel and the TV grid.
func (b *Shelf) SetHDMIMode(on bool) {
	b.mu.Lock()
	b.hdmi = on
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
func (b *Shelf) SetStatus(msg string) {
	b.mu.Lock()
	b.status = msg
	b.mu.Unlock()
	b.Invalidate()
}

// Update processes navigation input and returns the chosen game, annotated for
// launch, if one is chosen. pressed is this frame's edge-detected buttons from
// the app's input arbiter.
func (b *Shelf) Update(pressed uint32) *game.Game {
	b.dispatch.Drain()
	b.refreshGames()
	return b.update(pressed)
}

// update routes one input poll through the open overlays and the list itself.
func (b *Shelf) update(pressed uint32) *game.Game {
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
	prev := b.sel
	if b.move(pressed) {
		b.status = ""
		// The user took over steering; the boot focus no longer applies.
		b.pendingFocus = nil
		// Carousel only: the glide starts one card past the opposite end on a
		// wrap, so the strip still travels the short way round.
		if !b.hdmi && len(b.games) > 1 {
			b.glideTo(prev)
		}
		b.sfx.PlayCard()
	}
	g := b.games[b.sel]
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

// move applies the cursor's rollover: left/right step a carousel, and a grid
// also steps by row.
func (b *Shelf) move(pressed uint32) (moved bool) {
	prev := b.sel
	n := len(b.games)
	left := pressed&(1<<platform.DeviceIDJoypadLeft) != 0
	right := pressed&(1<<platform.DeviceIDJoypadRight) != 0
	up := pressed&(1<<platform.DeviceIDJoypadUp) != 0
	down := pressed&(1<<platform.DeviceIDJoypadDown) != 0
	if b.hdmi {
		switch {
		case left:
			b.sel = (b.sel - 1 + n) % n
		case right:
			b.sel = (b.sel + 1) % n
		case up:
			b.sel = (b.sel - gridColumns + n) % n
		case down:
			b.sel = (b.sel + gridColumns) % n
		}
	} else {
		switch {
		case left:
			b.sel = (b.sel - 1 + n) % n
		case right:
			b.sel = (b.sel + 1) % n
		}
	}
	return b.sel != prev
}

// beginLaunch resolves the game's version before handing it to withPrompt.
func (b *Shelf) beginLaunch(g game.Game) *game.Game {
	launch := b.launchOrPick(g)
	if launch == nil {
		return nil
	}
	return b.withPrompt(*launch)
}

// withPrompt shows the resume prompt when the game already has savestates, so
// progress is never resumed or restarted by accident. It returns the game only
// when launching can proceed directly.
func (b *Shelf) withPrompt(g game.Game) *game.Game {
	// Savestates stay keyed by the ROM-derived title; only the label the prompt
	// shows uses the clean game name.
	g.Saves = game.FindSavestates(g.SaveDir(), game.GameTitle(g.ROM))
	newest := g.NewestSave()
	if newest == nil {
		return &g
	}
	label := g.Title
	if label == "" {
		label = game.ParseBaseTitle(filepath.Base(g.ROM))
	}
	b.prompt = NewDialog(label,
		fmt.Sprintf("Saved %s ago · Slot %d", util.DescribeAge(time.Since(newest.ModTime)), newest.Slot+1),
		"Resume", "Start over")
	b.pendingLaunch = g
	b.promptSlot = newest.Slot
	return nil
}

// updatePrompt resolves the Resume / Start Over chooser and returns the game
// with its savestate slot set when the player chooses Resume.
func (b *Shelf) updatePrompt(pressed uint32) *game.Game {
	d := b.prompt
	var launch *game.Game
	switch d.Classify(pressed) {
	case DialogMoved:
		b.sfx.PlayNav()
		return nil
	case DialogCancelled:
		b.sfx.PlayBack()
	case DialogConfirmed:
		b.sfx.PlayEnter()
		launch = &b.pendingLaunch
		if d.Cursor() == 0 {
			launch.Slot = b.promptSlot
		}
	default:
		return nil
	}
	b.prompt = nil
	return launch
}

// launchOrPick resolves the version to launch: the one remembered in the game's library record, else the game's original (first detected) version.
func (b *Shelf) launchOrPick(g game.Game) *game.Game {
	rom := g.Versions[0].Path
	if len(g.Versions) > 1 {
		if saved := game.LibraryRecord(g.RomsDir(), g.System, g.Title).Version; saved != "" {
			for _, v := range g.Versions {
				if v.RelPath == saved {
					rom = v.Path
					break
				}
			}
		}
	}
	corePath, err := b.coreFor(g.RomsDir(), g.System, g.Title)
	if err != nil {
		b.status = err.Error()
		return nil
	}
	b.status = ""
	launch := g.Launch(corePath, rom, -1)
	return &launch
}

// openGameOptions opens the per-game library entry editor for g.
func (b *Shelf) openGameOptions(g game.Game) {
	b.sfx.PlayEnter()
	b.edit = newGameEdit(g, b.scraper)
}

// coreFor resolves a game's launch core: the one remembered in its library record when still installed, else the system default.
func (b *Shelf) coreFor(romsDir, system, title string) (string, error) {
	if core := game.LibraryRecord(romsDir, system, title).Core; core != "" && game.CorePath(core) != "" {
		return game.CorePath(core), nil
	}
	return game.ResolveCorePath(system)
}

// rescan refreshes the game list after on-card changes (the options flow's
// delete path). With a library attached the domain owns the scan; tests
// without one rescan straight into the view.
func (b *Shelf) rescan() {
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
		b.sel = min(b.sel, max(0, len(games)-1))
		b.focusPendingLocked()
	}
	b.mu.Unlock()
	b.Invalidate()
}

// artFor returns the artwork slot for the options flow's header thumbnail.
func (b *Shelf) artFor(g game.Game) *game.ArtSlot {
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
func (b *Shelf) Draw(dst *ebiten.Image, present bool) bool {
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
	if !transient && !b.hdmi {
		b.glideStep(b.frameDt())
		transient = b.gliding
	}
	if transient {
		// canvasVer is deliberately left stale: the canvas never saw this
		// frame, so the settled path below must rewrite it before blitting.
		b.Invalidate()
		b.render(dst, w, h)
		return true
	}
	if !b.gliding {
		b.glide = float64(b.sel)
	}

	resize := b.canvas == nil || b.canvas.Bounds().Dx() != w || b.canvas.Bounds().Dy() != h
	version := b.version.Load()
	rendered := resize || b.canvasVer != version
	if rendered {
		if resize {
			if b.canvas != nil {
				b.canvas.Deallocate()
			}
			b.canvas = ebiten.NewImage(w, h)
		}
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
func (b *Shelf) render(dst *ebiten.Image, w, h int) {
	dst.Fill(theme.bg)

	if b.edit != nil {
		b.edit.draw(dst, w, h, b.artFor(b.edit.game))
		return
	}

	b.drawGames(dst, w, h)

	// Bottom status line or key hints.
	status := b.status
	if tw := TextWidth(status, textSmall, weightRegular); status != "" && tw > float64(w-32) {
		r := []rune(status)
		status = string(r[:max(1, len(r)*int(w-32)/int(tw))])
	}
	drawBottomBar(dst, 16, h-32, status, b.keyHints())

	if b.prompt != nil {
		b.prompt.Draw(dst)
	}
}

// keyHints is the launcher's footer: every card advertises the same keys.
func (b *Shelf) keyHints() []barItem {
	return []barItem{
		{Badge: "A", Text: "Play"},
		{Badge: "SELECT", Text: "Edit"},
		{Badge: "MENU", Text: "Settings"},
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
func artMedia(g game.Game, slot *game.ArtSlot) Media {
	if slot != nil && slot.Ready() {
		return Media{Image: slot.Image(), Logo: slot.Logo()}
	}
	return Media{}
}

// syncItems keeps the rows in step with the game list, rebuilding the names
// only when the scan changes — a rename keeps the count but not the titles, so
// the generation, not the length, is the invalidation signal.
func (b *Shelf) syncItems() {
	if len(b.items) == len(b.games) && b.itemsGen == b.gamesGen {
		return
	}
	b.items = make([]row, len(b.games))
	for i, g := range b.games {
		b.items[i] = row{name: g.Title}
	}
	b.itemsGen = b.gamesGen
	b.sel = min(b.sel, max(0, len(b.games)-1))
}

// glideTau is how quickly the carousel strip catches up to the cursor. A
// fixed time constant keeps the motion frame-rate independent and lets a held
// arrow retarget the strip mid-flight instead of restarting it.
const glideTau = 55 * time.Millisecond

// glideStep advances the carousel strip toward the cursor by one frame. It
// reports whether the strip is still moving, so the view keeps redrawing.
func (b *Shelf) glideStep(dt time.Duration) bool {
	target := float64(b.sel)
	if !b.gliding {
		b.glide = target
		return false
	}
	k := 1 - math.Exp(-dt.Seconds()/glideTau.Seconds())
	b.glide += (target - b.glide) * k
	if math.Abs(target-b.glide) < 0.002 {
		b.glide, b.gliding = target, false
		return false
	}
	return true
}

// glideTo moves the strip to the cursor, taking the short way round when the
// cursor wraps past either end of the list.
func (b *Shelf) glideTo(prev int) {
	n := len(b.games)
	target := float64(b.sel)
	if !b.gliding {
		b.glide = float64(prev)
	}
	switch {
	case b.sel == n-1 && prev == 0:
		b.glide = target + 1 // arrive from the right
	case b.sel == 0 && prev == n-1:
		b.glide = target - 1 // arrive from the left
	}
	b.gliding = true
}

// frameDt is the time since the last Draw, clamped so a long stall does not
// fling the carousel strip across the screen.
func (b *Shelf) frameDt() time.Duration {
	now := time.Now()
	dt := now.Sub(b.lastDraw)
	b.lastDraw = now
	return min(max(dt, 0), 50*time.Millisecond)
}

// visible is the item range the view currently draws: three cards around the
// cursor on a carousel, one grid page on the TV.
func (b *Shelf) visible(n int) (from, to int) {
	if b.hdmi {
		per := gridColumns * gridRows
		start := (b.sel / per) * per
		return start, min(n, start+per)
	}
	// The carousel draws around the strip's animated position, which trails the
	// cursor mid-glide; request art for what is actually on screen.
	base := int(math.Round(b.glide))
	return max(0, base-1), min(n, base+2)
}

// drawGames paints the library through the shared art-list renderer. It also
// owns the art window: the cards the cursor can reach stay decoded, the rest
// are free to evict.
func (b *Shelf) drawGames(dst *ebiten.Image, w, h int) {
	cardW, cardH := cardSize(b.hdmi, w, h)
	b.syncItems()
	if len(b.games) == 0 {
		drawEmptyState(dst, image.Rect(0, 0, w, h), "No games found\nAdd games to roms/<system> to get started")
		return
	}

	// The window the renderer draws, plus one card either side so a step has
	// its neighbour decoded before it slides in.
	from, to := b.visible(len(b.games))
	from, to = max(0, from-1), min(len(b.games), to+1)

	clear(b.near)
	for i := from; i < to; i++ {
		b.near[game.ArtKey(b.games[i])] = true
	}
	for i := from; i < to; i++ {
		b.items[i].media = artMedia(b.games[i], b.ensureArt(b.games[i], b.near, cardW, cardH))
	}

	if b.hdmi {
		drawGrid(dst, image.Rect(0, 0, w, h), b.items, b.sel)
		return
	}
	drawCarousel(dst, image.Rect(0, 0, w, h), b.items, b.glide, b.sel)
}

// cardSize is the card box an art list lays out at this view size.
func cardSize(hdmi bool, w, h int) (int, int) {
	if hdmi {
		r := gridBounds(w, h)
		return r.Dx() / gridColumns, r.Dy() / gridRows
	}
	return w * 68 / 100, h * 70 / 100
}

// ensureArt returns the artwork slot for a game through the library's decode
// cache; nil when no library is attached (tests).
func (b *Shelf) ensureArt(g game.Game, near map[string]bool, thumbW, thumbH int) *game.ArtSlot {
	if b.lib == nil {
		return nil
	}
	return b.lib.ArtFor(g, near, thumbW, thumbH)
}

// Invalidate marks the retained canvas stale so the next Draw re-renders it.
func (b *Shelf) Invalidate() { b.version.Add(1) }

// InvalidateArt drops the cached artwork for a game so the next Draw reloads it from disk. Called by the scraper when new art has landed.
func (b *Shelf) InvalidateArt(system, title string) {
	if b.lib != nil {
		b.lib.InvalidateArt(system, title)
	}
}

// --- Navigation ---

// --- Game editor ---
//
// gameEdit is the per-game library editor opened by Select in the browser:
// version and core pickers, a ScreenScraper rescrape flow and game deletion.
// It is a small page stack over the shared widgets — a List of rows, the
// shared Dialog for the delete confirm, and the shared keyboard for the
// rescrape name entry — so the flow carries no machinery of its own beyond
// navigation and domain calls.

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
// through List.dispatch.
type gameEdit struct {
	game    game.Game // the scanned game this flow edits
	rec     game.Game // its library record
	cores   []string  // cores installed for the game's system
	romsDir string
	scraper *game.Scraper

	stack

	status string // transient message shown in place of the key hints

	kb *Dialog // the rescrape keyboard covers the screen while open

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
func newGameEdit(g game.Game, scraper *game.Scraper) *gameEdit {
	return &gameEdit{
		game:    g,
		rec:     game.LibraryRecord(g.RomsDir(), g.System, g.Title),
		cores:   game.AvailableCores(g.System),
		romsDir: g.RomsDir(),
		scraper: scraper,
		stack:   newStack(g.Title, "Version", "Core", "Search results", "Match", "Delete game"),
	}
}

// enterPage pushes the current screen for B to unwind to.
func (ge *gameEdit) enterPage(p int) {
	ge.Enter(p)
	ge.status = ""
}

// backToParent pops to the screen that opened the current one.
func (ge *gameEdit) backToParent() {
	ge.Back(geScreenEdit)
	ge.status = ""
}

// editItems builds the editor's main rows: Version only for multi-version
// games, game.Core only when several cores are installed for the system. Each row
// carries the behaviour A runs, so the screen needs no tag to switch on.
func (ge *gameEdit) editItems() []row {
	var items []row
	if len(ge.game.Versions) > 1 {
		items = append(items, row{
			name:    "Version",
			value:   ge.game.Versions[ge.currentVersionIndex()].Label,
			chevron: true,
			open: func() Signal {
				ge.enterPage(geScreenVersion)
				ge.pages[geScreenVersion].sel = ge.currentVersionIndex()
				return signalNone
			},
		})
	}
	if len(ge.cores) > 1 {
		items = append(items, row{
			name:    "Core",
			value:   game.CoreDisplayName(ge.chosenCore()),
			chevron: true,
			open: func() Signal {
				ge.enterPage(geScreenCore)
				ge.pages[geScreenCore].sel = ge.currentCoreIndex()
				return signalNone
			},
		})
	}
	return append(items,
		row{name: "Rescrape", open: func() Signal {
			ge.kb = NewDialog("Rescrape", "").WithField(&oskInput{
				heading: "Rescrape",
				hint:    ge.game.Title + " · " + ge.game.System,
				initial: ge.game.Title,
			})
			return signalNone
		}},
		row{name: "Delete", destructive: true, open: func() Signal {
			ge.confirm = NewDialog("Delete game", "Removes the ROM and its artwork. Savestates are kept.", "Cancel", "Delete")
			ge.enterPage(geScreenDelete)
			return signalNone
		}},
	)
}

func (ge *gameEdit) versionItems() []row {
	items := make([]row, len(ge.game.Versions))
	for i, v := range ge.game.Versions {
		items[i] = row{name: v.Label}
	}
	return items
}

func (ge *gameEdit) coreItems() []row {
	items := make([]row, len(ge.cores))
	chosen := ge.chosenCore()
	for i, c := range ge.cores {
		items[i] = row{name: game.CoreDisplayName(c), checked: c == chosen}
	}
	return items
}

func (ge *gameEdit) matchItems() []row {
	items := make([]row, len(ge.matches))
	for i, mt := range ge.matches {
		items[i] = row{name: mt.Name, value: mt.Value()}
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
func (ge *gameEdit) poll(pressed uint32, items []row) listEventKind {
	l := ge.Cur()
	l.SetItems(items)
	ev, _ := l.Update(pressed)
	return ev
}

// pickRow runs a picker screen: B backs out, A hands the focused index to
// apply and returns to the editor on success.
func (ge *gameEdit) pickRow(b *Shelf, pressed uint32, items []row, apply func(int) error) {
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		b.sfx.PlayBack()
		ge.backToParent()
		return
	}
	if ge.poll(pressed, items) != listConfirm {
		return
	}
	if err := apply(ge.Cur().Cursor()); err != nil {
		ge.status = err.Error()
		return
	}
	ge.rec = game.LibraryRecord(ge.romsDir, ge.game.System, ge.game.Title)
	b.sfx.PlayEnter()
	ge.backToParent()
}

// update routes one input poll through the open screen; the keyboard overlay
// owns input while it is up.
func (ge *gameEdit) update(b *Shelf, pressed uint32) {
	if ge.kb != nil {
		switch ge.kb.Classify(pressed) {
		case DialogCancelled:
			ge.kb = nil
			b.sfx.PlayBack()
		case DialogConfirmed:
			if text, ok := ge.kb.Typed(); ok {
				ge.kb = nil
				ge.startSearch(b, text)
			}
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
func (ge *gameEdit) updateEdit(b *Shelf, pressed uint32) {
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
	if it := ge.Cur().Selected(); it.open != nil {
		it.open()
	}
}

// updateVersion picks the version to remember and returns to the editor.
func (ge *gameEdit) updateVersion(b *Shelf, pressed uint32) {
	ge.pickRow(b, pressed, ge.versionItems(), func(i int) error {
		return game.LibrarySetVersion(ge.romsDir, ge.game.System, ge.game.Title, ge.game.Versions[i].RelPath)
	})
}

// updateCore picks the launch core and returns to the editor.
func (ge *gameEdit) updateCore(b *Shelf, pressed uint32) {
	ge.pickRow(b, pressed, ge.coreItems(), func(i int) error {
		return game.LibrarySetCore(ge.romsDir, ge.game.System, ge.game.Title, ge.cores[i])
	})
}

// updateMatches routes the search-results screen: A previews a match; input is
// inert while a search or preview is in flight, B backs out otherwise.
func (ge *gameEdit) updateMatches(b *Shelf, pressed uint32) {
	if ge.searching || ge.previewLoading {
		return
	}
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		b.sfx.PlayBack()
		ge.backToParent()
		return
	}
	if ge.poll(pressed, ge.matchItems()) != listConfirm {
		return
	}
	ge.startPreview(b, ge.matches[ge.Cur().Cursor()])
}

// updatePreview applies the previewed match on X and backs out on B.
func (ge *gameEdit) updatePreview(b *Shelf, pressed uint32) {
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
				ge.ResetAll(geScreenEdit)
				ge.status = ""
			})
		}()
	}
}

// updateDelete routes the delete confirmation Dialog.
func (ge *gameEdit) updateDelete(b *Shelf, pressed uint32) {
	if ge.confirm == nil {
		return
	}
	switch ge.confirm.Classify(pressed) {
	case DialogCancelled:
		b.sfx.PlayBack()
		ge.confirm = nil
		ge.backToParent()
	case DialogConfirmed:
		if ge.confirm.Cursor() != 1 {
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
func (ge *gameEdit) startSearch(b *Shelf, value string) {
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
func (ge *gameEdit) startPreview(b *Shelf, match game.SSMatch) {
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
func (ge *gameEdit) draw(dst *ebiten.Image, w, h int, thumb *game.ArtSlot) {
	if ge.kb != nil {
		ge.kb.Draw(dst)
		return
	}

	switch ge.page {
	case geScreenPreview:
		drawPanel(dst, image.Rect(0, 0, w, h))
		drawMedia(dst, image.Rect((w-360)/2, (h-h*55/100)/2-10, (w-360)/2+360, (h-h*55/100)/2-10+h*55/100),
			Media{Image: ge.previewBG, Logo: ge.previewLogo}, ge.chosen.Name, "", true, logoTopCarousel)
		drawRow(dst, image.Rect(24, h-96, w-24, h-56),
			row{name: ge.chosen.Name, value: ge.chosen.Value()}, false, rowStyle{centered: true})
	case geScreenDelete:
		if ge.confirm != nil {
			ge.confirm.Draw(dst)
		}
	default:
		// The editor is a dialog, not a page: it floats a card over the game
		// list it was opened from.
		l := ge.Cur()
		l.media = artMedia(ge.game, thumb)
		l.subtitle = ge.subtitle()
		l.empty = ""
		l.footer = TextBlock{}
		if ge.status != "" {
			l.footer = TextBlock{Text: ge.status}
		}
		l.SetItems(ge.pageItems())
		l.drawCard(dst)
	}
	drawBottomBar(dst, 16, h-32, "", ge.hints())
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
func (ge *gameEdit) pageItems() []row {
	switch ge.page {
	case geScreenVersion:
		return ge.versionItems()
	case geScreenCore:
		return ge.coreItems()
	case geScreenMatches:
		if ge.searching {
			return []row{{name: "Searching ScreenScraper…"}}
		}
		return ge.matchItems()
	}
	return ge.editItems()
}

// hints is the footer: the focused row's hints, else the screen's own keys.
func (ge *gameEdit) hints() []barItem {
	if ge.kb != nil {
		return []barItem{{Badge: "A", Text: "Type"}, {Badge: "B", Text: "Cancel"}}
	}
	switch ge.page {
	case geScreenPreview:
		// The preview has no list of its own: X sets the art, B backs out.
		return []barItem{{Badge: "X", Text: "Set"}, {Badge: "B", Text: "Back"}}
	case geScreenDelete:
		return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Cancel"}}
	}
	if h := ge.Cur().FocusedHints(); h != nil {
		return h
	}
	return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Back"}}
}

// SetScraper attaches the scraper after construction: the scraper itself needs
// the browser's art-invalidation and status callbacks, so it cannot be a
// ListConfig field.
func (b *Shelf) SetScraper(s *game.Scraper) {
	b.scraper = s
	if b.lib != nil {
		b.lib.SetScraper(s)
	}
}
