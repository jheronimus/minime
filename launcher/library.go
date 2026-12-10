package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
)

type ScrapeStatus string

const (
	ScrapeStatusPending   ScrapeStatus = "pending"
	ScrapeStatusScraped   ScrapeStatus = "scraped"
	ScrapeStatusUnmatched ScrapeStatus = "unmatched"
)

// LibraryGame is the persistent state for one game on one card. The browser
// resolves its launch from it, the scraper tracks its art through it, and the
// game options menu is its editor.
type LibraryGame struct {
	System       string       `json:"system"`
	Title        string       `json:"title"`
	Version      string       `json:"version,omitempty"` // chosen ROM, relative to roms/<system>
	Core         string       `json:"core,omitempty"`    // chosen libretro core, overriding the system default
	ScrapeStatus ScrapeStatus `json:"scrape_status"`

	// CoreOptions holds this game's core option overrides, keyed by core name.
	// Core settings saved for every game live in settings.json instead.
	CoreOptions map[string]map[string]string `json:"core_options,omitempty"`
}

// clone returns a copy whose CoreOptions maps are independent of g's. The
// library compares records before and after an edit to skip no-op writes, and
// a shallow copy would share the nested maps being mutated.
func (g LibraryGame) clone() LibraryGame {
	c := g
	if g.CoreOptions != nil {
		c.CoreOptions = make(map[string]map[string]string, len(g.CoreOptions))
		for core, options := range g.CoreOptions {
			c.CoreOptions[core] = maps.Clone(options)
		}
	}
	return c
}

// libraryGameEqual reports whether two records carry the same data. LibraryGame
// is no longer comparable because CoreOptions holds maps.
func libraryGameEqual(a, b LibraryGame) bool {
	return a.System == b.System &&
		a.Title == b.Title &&
		a.Version == b.Version &&
		a.Core == b.Core &&
		a.ScrapeStatus == b.ScrapeStatus &&
		maps.EqualFunc(a.CoreOptions, b.CoreOptions, maps.Equal)
}

// Library is one card's game library, stored as library.json beside the ROM
// folders.
type Library struct {
	Games []LibraryGame `json:"games"`
}

// libraryMu serializes every load-modify-save cycle on any library file: the
// browser, the scraper worker and the options menu edit the same files from
// different goroutines. Operations are human-scale, so one lock for all
// cards costs nothing.
var libraryMu sync.Mutex

func libraryPath(romsDir string) string {
	return filepath.Join(romsDir, "library.json")
}

func libraryGameKey(system, title string) string {
	return system + "\x00" + strings.ToLower(title)
}

// game finds one record by system and case-insensitive title.
func (l Library) game(system, title string) (LibraryGame, bool) {
	key := libraryGameKey(system, title)
	for _, g := range l.Games {
		if libraryGameKey(g.System, g.Title) == key {
			return g, true
		}
	}
	return LibraryGame{}, false
}

// loadLibrary reads a card's library file fresh, so edits made while the card
// was away are never clobbered. A missing file is an empty library.
func loadLibrary(romsDir string) (Library, error) {
	libraryMu.Lock()
	defer libraryMu.Unlock()
	return loadLibraryLocked(romsDir)
}

func loadLibraryLocked(romsDir string) (Library, error) {
	raw, err := os.ReadFile(libraryPath(romsDir))
	if os.IsNotExist(err) {
		return Library{}, nil
	}
	if err != nil {
		return Library{}, fmt.Errorf("read game library %s: %w", libraryPath(romsDir), err)
	}
	var lib Library
	if err := json.Unmarshal(raw, &lib); err != nil {
		return Library{}, fmt.Errorf("decode game library %s: %w", libraryPath(romsDir), err)
	}
	return lib, nil
}

// saveLibraryLocked writes the library file atomically, creating the ROM
// directory when needed. Callers must hold libraryMu.
func saveLibraryLocked(romsDir string, lib Library) error {
	data, err := json.MarshalIndent(lib, "", "  ")
	if err != nil {
		return fmt.Errorf("encode game library: %w", err)
	}
	data = append(data, '\n')
	if err := os.MkdirAll(romsDir, 0755); err != nil {
		return fmt.Errorf("create ROM directory %s: %w", romsDir, err)
	}
	path := libraryPath(romsDir)
	if err := writeFileAtomic(path, data, 0644); err != nil {
		return fmt.Errorf("write game library %s: %w", path, err)
	}
	return nil
}

// libraryRecord returns a game's persisted state. Missing records are pending.
func libraryRecord(romsDir, system, title string) LibraryGame {
	lib, err := loadLibrary(romsDir)
	if err != nil {
		return LibraryGame{System: system, Title: title, ScrapeStatus: ScrapeStatusPending}
	}
	if record, ok := lib.game(system, title); ok {
		return record
	}
	return LibraryGame{System: system, Title: title, ScrapeStatus: ScrapeStatusPending}
}

// libraryUpdate loads the file, applies fn to the game's record and saves it
// back. A no-op edit skips the write.
func libraryUpdate(romsDir, system, title string, fn func(*LibraryGame)) error {
	libraryMu.Lock()
	defer libraryMu.Unlock()

	lib, err := loadLibraryLocked(romsDir)
	if err != nil {
		return err
	}
	key := libraryGameKey(system, title)
	idx := slices.IndexFunc(lib.Games, func(g LibraryGame) bool {
		return libraryGameKey(g.System, g.Title) == key
	})
	var record LibraryGame
	if idx >= 0 {
		record = lib.Games[idx]
	} else {
		record = LibraryGame{System: system, Title: title, ScrapeStatus: ScrapeStatusPending}
	}
	before := record.clone()
	fn(&record)
	if libraryGameEqual(record, before) {
		return nil
	}
	if idx >= 0 {
		lib.Games[idx] = record
	} else {
		lib.Games = append(lib.Games, record)
	}
	return saveLibraryLocked(romsDir, lib)
}

// librarySetVersion remembers the ROM selected for a game, relative to its
// system directory.
func librarySetVersion(romsDir, system, title, version string) error {
	return libraryUpdate(romsDir, system, title, func(record *LibraryGame) {
		record.Version = version
	})
}

// librarySetCore remembers the libretro core a game launches with.
func librarySetCore(romsDir, system, title, core string) error {
	return libraryUpdate(romsDir, system, title, func(record *LibraryGame) {
		record.Core = core
	})
}

// librarySetScrapeStatus persists the latest scraper result for a game.
func librarySetScrapeStatus(romsDir, system, title string, status ScrapeStatus) error {
	switch status {
	case ScrapeStatusPending, ScrapeStatusScraped, ScrapeStatusUnmatched:
	default:
		return fmt.Errorf("invalid scrape status %q", status)
	}
	return libraryUpdate(romsDir, system, title, func(record *LibraryGame) {
		record.ScrapeStatus = status
	})
}

// libraryRemove drops a game's record from the library file.
func libraryRemove(romsDir, system, title string) error {
	libraryMu.Lock()
	defer libraryMu.Unlock()

	lib, err := loadLibraryLocked(romsDir)
	if err != nil {
		return err
	}
	key := libraryGameKey(system, title)
	games := slices.DeleteFunc(slices.Clone(lib.Games), func(g LibraryGame) bool {
		return libraryGameKey(g.System, g.Title) == key
	})
	if len(games) == len(lib.Games) {
		return nil
	}
	lib.Games = games
	return saveLibraryLocked(romsDir, lib)
}

// libraryReconcile makes the card's library contain exactly the games
// currently found on it, preserving per-game state and dropping versions that
// no longer exist.
func libraryReconcile(romsDir string, games []GameEntry) error {
	libraryMu.Lock()
	defer libraryMu.Unlock()

	lib, err := loadLibraryLocked(romsDir)
	if err != nil {
		return err
	}
	byKey := make(map[string]LibraryGame, len(lib.Games))
	for _, game := range lib.Games {
		byKey[libraryGameKey(game.System, game.Title)] = game
	}

	current := make([]LibraryGame, 0, len(games))
	for _, game := range games {
		record, ok := byKey[libraryGameKey(game.System, game.Title)]
		if !ok {
			record = LibraryGame{ScrapeStatus: ScrapeStatusPending}
		} else {
			delete(byKey, libraryGameKey(game.System, game.Title))
		}
		record.System = game.System
		record.Title = game.Title
		if record.ScrapeStatus == "" {
			record.ScrapeStatus = ScrapeStatusPending
		}
		if record.Version != "" && !slices.ContainsFunc(game.Versions, func(version GameVersion) bool {
			return version.RelPath == record.Version
		}) {
			record.Version = ""
		}
		current = append(current, record)
	}
	// Records left over in byKey are games deleted from the card: drop their
	// entries and the scraped art they left behind.
	for _, record := range byKey {
		removeGameMedia(romsDir, record.System, record.Title)
	}
	slices.SortFunc(current, func(a, b LibraryGame) int {
		if c := strings.Compare(a.System, b.System); c != 0 {
			return c
		}
		return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
	})
	if slices.EqualFunc(lib.Games, current, libraryGameEqual) {
		return nil
	}
	lib.Games = current
	return saveLibraryLocked(romsDir, lib)
}

// --- Game options menu ---
//
// The editor for a card's library entries, opened by holding A in the
// browser. It edits one game's library record - version, core, scraped art -
// and deletes the game, through the ui.go primitives, the osk keyboard and
// the scraper's interactive search.

// holdOpenOptions is how long A must be held in the browser before the game
// options menu opens instead of launching the game.
const holdOpenOptions = 600 * time.Millisecond

// goPage is one screen of the game options flow. Back navigation walks the
// pages in reverse: preview → matches → keyboard → menu.
type goPage uint8

const (
	goMenu goPage = iota
	goVersion
	goCore
	goScrape  // on-screen keyboard, prefilled with the game name
	goMatches // search results
	goPreview // match art preview, X applies
	goDelete  // delete confirmation
)

// gameOptions is the game options flow for one game. All state is owned by
// the Ebiten loop goroutine; scraper calls run on goroutines that post their
// results through Browser.dispatch.
type gameOptions struct {
	game    GameEntry
	rec     LibraryGame // the library entry this flow edits
	cores   []string    // cores installed for the game's system
	page    goPage
	cursor  int
	menuRow int    // options-menu row to restore when a sub-page returns
	status  string // transient message shown in place of the key hints
	confirm *dialog

	repeater buttonRepeater

	kb osk

	searching bool
	matches   []ssMatch

	previewLoading bool
	previewArt     ssMatchArt // bytes applied by X
	previewBG      *ebiten.Image
	previewLogo    *ebiten.Image
	chosen         ssMatch

	romsDir string
	scraper *Scraper
}

// newGameOptions opens the editor for g.
func newGameOptions(g GameEntry, scraper *Scraper, mask uint32) *gameOptions {
	romsDir := g.RomsDir()
	o := &gameOptions{
		game:    g,
		rec:     libraryRecord(romsDir, g.System, g.Title),
		cores:   AvailableCores(g.System),
		romsDir: romsDir,
		scraper: scraper,
	}
	o.repeater.reset(mask)
	return o
}

// goRowKind identifies one row of the options menu.
type goRowKind uint8

const (
	rowVersion goRowKind = iota
	rowCore
	rowRescrape
	rowDelete
)

// menuRows builds the options menu rows: Version only for multi-version
// games, Core only when several cores are installed for the system.
func (o *gameOptions) menuRows() []goRowKind {
	var rows []goRowKind
	if len(o.game.Versions) > 1 {
		rows = append(rows, rowVersion)
	}
	if len(o.cores) > 1 {
		rows = append(rows, rowCore)
	}
	return append(rows, rowRescrape, rowDelete)
}

// backToMenu returns to the options menu with its row selection restored.
func (o *gameOptions) backToMenu() {
	o.cursor = o.menuRow
	o.page = goMenu
}

// update routes one input poll through the open page.
func (o *gameOptions) update(b *Browser, mask uint32) {
	pressed := o.repeater.poll(mask, DeviceIDJoypadUp, DeviceIDJoypadDown)

	switch o.page {
	case goMenu:
		o.updateMenu(b, pressed)
	case goVersion:
		o.updateVersion(b, pressed)
	case goCore:
		o.updateCore(b, pressed)
	case goScrape:
		o.updateScrape(b, pressed)
	case goMatches:
		o.updateMatches(b, pressed)
	case goPreview:
		o.updatePreview(b, pressed)
	case goDelete:
		o.updateDelete(b, pressed)
	}
}

func (o *gameOptions) updateMenu(b *Browser, pressed uint32) {
	rows := o.menuRows()
	o.cursor = min(o.cursor, len(rows)-1)
	o.cursor = moveCursor(o.cursor, pressed, len(rows), DeviceIDJoypadUp, DeviceIDJoypadDown)
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		b.sfx.PlayBack()
		o.status = ""
		b.closeGameOptions()
		return
	}
	if pressed&(1<<DeviceIDJoypadA) == 0 {
		return
	}
	b.sfx.PlayEnter()
	o.status = ""
	o.menuRow = o.cursor
	switch rows[o.cursor] {
	case rowVersion:
		o.cursor = o.currentVersionIndex()
		o.page = goVersion
	case rowCore:
		o.cursor = o.currentCoreIndex()
		o.page = goCore
	case rowRescrape:
		o.kb.open(o.game.Title)
		o.page = goScrape
	case rowDelete:
		o.confirm = &dialog{
			Title:   "Delete game",
			Body:    "Removes the ROM and its artwork. Savestates are kept.",
			Actions: []string{"Cancel", "Delete"},
		}
		o.page = goDelete
	}
}

func (o *gameOptions) updateVersion(b *Browser, pressed uint32) {
	o.cursor = moveCursor(o.cursor, pressed, len(o.game.Versions), DeviceIDJoypadUp, DeviceIDJoypadDown)
	switch {
	case pressed&(1<<DeviceIDJoypadB) != 0:
		b.sfx.PlayBack()
		o.backToMenu()
	case pressed&(1<<DeviceIDJoypadA) != 0:
		v := o.game.Versions[o.cursor]
		if err := librarySetVersion(o.romsDir, o.game.System, o.game.Title, v.RelPath); err != nil {
			o.status = err.Error()
			return
		}
		o.rec = libraryRecord(o.romsDir, o.game.System, o.game.Title)
		b.sfx.PlayEnter()
		o.backToMenu()
	}
}

func (o *gameOptions) updateCore(b *Browser, pressed uint32) {
	o.cursor = moveCursor(o.cursor, pressed, len(o.cores), DeviceIDJoypadUp, DeviceIDJoypadDown)
	switch {
	case pressed&(1<<DeviceIDJoypadB) != 0:
		b.sfx.PlayBack()
		o.backToMenu()
	case pressed&(1<<DeviceIDJoypadA) != 0:
		if err := librarySetCore(o.romsDir, o.game.System, o.game.Title, o.cores[o.cursor]); err != nil {
			o.status = err.Error()
			return
		}
		o.rec = libraryRecord(o.romsDir, o.game.System, o.game.Title)
		b.sfx.PlayEnter()
		o.backToMenu()
	}
}

func (o *gameOptions) updateScrape(b *Browser, pressed uint32) {
	switch o.kb.update(pressed) {
	case oskCancel:
		b.sfx.PlayBack()
		o.backToMenu()
	case oskSubmit:
		o.startSearch(b)
	}
}

// startSearch runs the ScreenScraper name search for the keyboard's text.
func (o *gameOptions) startSearch(b *Browser) {
	query := o.kb.text()
	if query == "" {
		o.status = "Enter a game name"
		return
	}
	if o.scraper == nil || !o.scraper.Available() {
		o.status = "ScreenScraper is not configured"
		return
	}
	o.status = ""
	o.searching = true
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	go func() {
		defer cancel()
		matches, err := o.scraper.SearchGames(ctx, query)
		b.onMain(func() {
			o.searching = false
			if err != nil {
				o.status = err.Error()
				return
			}
			if len(matches) == 0 {
				o.status = "No games found"
				return
			}
			o.matches = matches
			o.cursor = 0
			o.page = goMatches
		})
	}()
}

func (o *gameOptions) updateMatches(b *Browser, pressed uint32) {
	if o.searching || o.previewLoading {
		return
	}
	o.cursor = moveCursor(o.cursor, pressed, len(o.matches), DeviceIDJoypadUp, DeviceIDJoypadDown)
	switch {
	case pressed&(1<<DeviceIDJoypadB) != 0:
		b.sfx.PlayBack()
		o.status = ""
		o.page = goScrape
	case pressed&(1<<DeviceIDJoypadA) != 0:
		o.startPreview(b, o.matches[o.cursor])
	}
}

// startPreview fetches a match's art for the preview screen.
func (o *gameOptions) startPreview(b *Browser, match ssMatch) {
	o.status = ""
	o.previewLoading = true
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	go func() {
		defer cancel()
		art, err := o.scraper.MatchArt(ctx, match)
		var bg, wheel image.Image
		if err == nil {
			if len(art.BG) > 0 {
				bg, _ = decodeImageBytes(art.BG)
			}
			if len(art.Wheel) > 0 {
				wheel, _ = decodeImageBytes(art.Wheel)
			}
		}
		b.onMain(func() {
			o.previewLoading = false
			if err != nil {
				o.status = err.Error()
				return
			}
			o.previewArt = art
			o.chosen = match
			o.previewBG = ebitenImage(bg)
			o.previewLogo = ebitenImage(wheel)
			o.page = goPreview
		})
	}()
}

func (o *gameOptions) updatePreview(b *Browser, pressed uint32) {
	switch {
	case pressed&(1<<DeviceIDJoypadB) != 0:
		b.sfx.PlayBack()
		o.status = ""
		o.page = goMatches
	case pressed&(1<<DeviceIDJoypadX) != 0 && !o.previewLoading:
		o.status = ""
		o.previewLoading = true
		art := o.previewArt
		go func() {
			err := o.scraper.ApplyMatch(o.game, art)
			b.onMain(func() {
				o.previewLoading = false
				if err != nil {
					o.status = err.Error()
					return
				}
				o.rec = libraryRecord(o.romsDir, o.game.System, o.game.Title)
				b.sfx.PlayEnter()
				o.backToMenu()
			})
		}()
	}
}

func (o *gameOptions) updateDelete(b *Browser, pressed uint32) {
	switch o.confirm.update(pressed) {
	case dialogCancelled:
		b.sfx.PlayBack()
		o.backToMenu()
	case dialogConfirmed:
		if o.confirm.Selected != 1 {
			b.sfx.PlayBack()
			o.backToMenu()
			return
		}
		if err := o.deleteGame(b); err != nil {
			o.status = err.Error()
			o.backToMenu()
			return
		}
		b.sfx.PlayEnter()
		b.closeGameOptions()
	}
}

// deleteGame removes every ROM file of the game (the scan's grouping key is
// the base title, so disc sets and hidden playlist tracks go with it), its
// scraped art and its library entry. Savestates are kept.
func (o *gameOptions) deleteGame(b *Browser) error {
	sysDir := filepath.Join(o.romsDir, o.game.System)
	err := filepath.WalkDir(sysDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		if !validROMExts[ext] || !strings.EqualFold(parseBaseTitle(name), o.game.Title) {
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
		return fmt.Errorf("delete %s: %w", o.game.Title, err)
	}
	removeGameMedia(o.romsDir, o.game.System, o.game.Title)
	if err := libraryRemove(o.romsDir, o.game.System, o.game.Title); err != nil {
		return err
	}
	b.rescan()
	return nil
}

// currentVersionIndex returns the remembered version's position, 0 for the
// original version when nothing is remembered.
func (o *gameOptions) currentVersionIndex() int {
	for i, v := range o.game.Versions {
		if v.RelPath == o.rec.Version {
			return i
		}
	}
	return 0
}

// chosenCore returns the effective core: the one remembered in the library
// record when still installed, else the system's preferred one.
func (o *gameOptions) chosenCore() string {
	if slices.Contains(o.cores, o.rec.Core) {
		return o.rec.Core
	}
	if len(o.cores) > 0 {
		return o.cores[0]
	}
	return ""
}

func (o *gameOptions) currentCoreIndex() int {
	for i, core := range o.cores {
		if core == o.chosenCore() {
			return i
		}
	}
	return 0
}

// scrapeStatusValue words the scrape state on the options menu.
func scrapeStatusValue(status ScrapeStatus) string {
	switch status {
	case ScrapeStatusScraped:
		return "Scraped"
	case ScrapeStatusUnmatched:
		return "Unmatched"
	}
	return ""
}

// --- Draw ---

// draw renders the open page over the browser.
func (o *gameOptions) draw(screen *ebiten.Image, w, h int, thumb *artSlot) {
	switch o.page {
	case goMenu:
		o.drawMenu(screen, w, h, thumb)
	case goVersion:
		o.drawVersions(screen, w, h, thumb)
	case goCore:
		o.drawCores(screen, w, h, thumb)
	case goScrape:
		o.drawScrape(screen, w, h)
	case goMatches:
		o.drawMatches(screen, w, h, thumb)
	case goPreview:
		o.drawPreview(screen, w, h)
	case goDelete:
		o.confirm.draw(screen)
	}
	o.drawFooter(screen, w, h)
}

// drawCard paints the modal with the game header and returns the rect its
// rows are drawn in.
func (o *gameOptions) drawCard(screen *ebiten.Image, w, h, rowH, rowCount int, subtitle string, thumb *artSlot) image.Rectangle {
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
	drawText(screen, o.game.Title, float64(x+88), float64(y+18),
		TextOptions{Size: textTitle, Weight: weightSemiBold})
	drawText(screen, subtitle, float64(x+88), float64(y+22+int(textHeight("Ay", textTitle, weightSemiBold))),
		TextOptions{Size: textSmall, Color: theme.textMuted})
	drawSurface(screen, image.Rect(x+20, y+76, x+panelW-20, y+77), SurfaceOptions{Radius: 0, Fill: theme.border})
	return image.Rect(x, y+headerH, x+panelW, y+headerH+rowCount*rowH)
}

func (o *gameOptions) drawMenu(screen *ebiten.Image, w, h int, thumb *artSlot) {
	const rowH = 44
	rows := o.menuRows()
	r := o.drawCard(screen, w, h, rowH, len(rows), o.game.System, thumb)
	for i, kind := range rows {
		row := image.Rect(r.Min.X+16, r.Min.Y+i*rowH, r.Max.X-16, r.Min.Y+(i+1)*rowH-8)
		switch kind {
		case rowVersion:
			label := o.game.Versions[o.currentVersionIndex()].Label
			drawRow(screen, row, RowOptions{Label: "Version", Value: label, Chevron: true, Filled: true, Selected: i == o.cursor})
		case rowCore:
			drawRow(screen, row, RowOptions{Label: "Core", Value: coreDisplayName(o.chosenCore()), Chevron: true, Filled: true, Selected: i == o.cursor})
		case rowRescrape:
			drawRow(screen, row, RowOptions{Label: "Rescrape", Value: scrapeStatusValue(o.rec.ScrapeStatus), Filled: true, Selected: i == o.cursor})
		case rowDelete:
			drawRow(screen, row, RowOptions{Label: "Delete", Destructive: true, Filled: true, Selected: i == o.cursor})
		}
	}
}

func (o *gameOptions) drawVersions(screen *ebiten.Image, w, h int, thumb *artSlot) {
	const rowH = 44
	_, maxRows := scrollWindow(0, h-200, rowH)
	visible := min(len(o.game.Versions), maxRows)
	start, _ := scrollWindow(o.cursor, visible*rowH, rowH)

	r := o.drawCard(screen, w, h, rowH, visible, fmt.Sprintf("%d versions", len(o.game.Versions)), thumb)
	for i := start; i < len(o.game.Versions) && i-start < visible; i++ {
		drawRow(screen, image.Rect(r.Min.X+16, r.Min.Y+(i-start)*rowH, r.Max.X-16, r.Min.Y+(i-start+1)*rowH-8),
			RowOptions{Label: o.game.Versions[i].Label, Filled: true, Selected: i == o.cursor})
	}
}

func (o *gameOptions) drawCores(screen *ebiten.Image, w, h int, thumb *artSlot) {
	const rowH = 44
	_, maxRows := scrollWindow(0, h-200, rowH)
	visible := min(len(o.cores), maxRows)
	start, _ := scrollWindow(o.cursor, visible*rowH, rowH)

	r := o.drawCard(screen, w, h, rowH, visible, "Core", thumb)
	for i := start; i < len(o.cores) && i-start < visible; i++ {
		checked := o.cores[i] == o.chosenCore()
		drawRow(screen, image.Rect(r.Min.X+16, r.Min.Y+(i-start)*rowH, r.Max.X-16, r.Min.Y+(i-start+1)*rowH-8),
			RowOptions{Label: coreDisplayName(o.cores[i]), Checked: &checked, Filled: true, Selected: i == o.cursor})
	}
}

func (o *gameOptions) drawScrape(screen *ebiten.Image, w, h int) {
	const kbH = 40 + 14 + 4*42 + 3*8 // field + gap + keycap grid
	panelW := min(600, w-32)
	panelH := 64 + 8 + kbH + 12
	x := (w - panelW) / 2
	y := (h - panelH) / 2
	drawModal(screen, image.Rect(x, y, x+panelW, y+panelH))

	drawText(screen, "Rescrape", float64(x+20), float64(y+20), TextOptions{Size: textTitle, Weight: weightSemiBold})
	drawText(screen, o.game.Title+" · "+o.game.System, float64(x+20), float64(y+24+int(textHeight("Ay", textTitle, weightSemiBold))),
		TextOptions{Size: textSmall, Color: theme.textMuted})
	kbW := min(560, panelW-40)
	o.kb.draw(screen, image.Rect(x+(panelW-kbW)/2, y+64, x+(panelW+kbW)/2, y+64+kbH), false)
}

func (o *gameOptions) drawMatches(screen *ebiten.Image, w, h int, thumb *artSlot) {
	const rowH = 44
	if o.searching {
		r := o.drawCard(screen, w, h, rowH, 1, "Searching…", thumb)
		drawRow(screen, image.Rect(r.Min.X+16, r.Min.Y, r.Max.X-16, r.Min.Y+rowH-8),
			RowOptions{Label: "Searching ScreenScraper…", Filled: true})
		return
	}
	_, maxRows := scrollWindow(0, h-200, rowH)
	visible := min(len(o.matches), maxRows)
	start, _ := scrollWindow(o.cursor, visible*rowH, rowH)

	r := o.drawCard(screen, w, h, rowH, visible, fmt.Sprintf("%d results", len(o.matches)), thumb)
	for i := start; i < len(o.matches) && i-start < visible; i++ {
		drawRow(screen, image.Rect(r.Min.X+16, r.Min.Y+(i-start)*rowH, r.Max.X-16, r.Min.Y+(i-start+1)*rowH-8),
			RowOptions{Label: o.matches[i].Name, Value: o.matches[i].Value(), Filled: true, Selected: i == o.cursor})
	}
}

func (o *gameOptions) drawPreview(screen *ebiten.Image, w, h int) {
	drawModal(screen, image.Rect(0, 0, w, h))

	const cardW = 360
	cardH := h * 55 / 100
	x := (w - cardW) / 2
	y := (h-cardH)/2 - 10
	opts := ThumbnailOptions{
		Image:      o.previewBG,
		Logo:       o.previewLogo,
		WheelTitle: o.previewLogo == nil,
		Emblem:     o.previewBG == nil,
		Scrim:      true,
		Focused:    true,
		Filter:     ebiten.FilterLinear,
	}
	drawThumbnail(screen, image.Rect(x, y, x+cardW, y+cardH), opts)

	titleY := y + cardH + 14
	drawText(screen, o.chosen.Name, float64(w/2), float64(titleY),
		TextOptions{Size: textTitle, Weight: weightSemiBold, Align: alignCenter})
	drawText(screen, o.chosen.Value(), float64(w/2), float64(titleY+6+int(textHeight("Ay", textTitle, weightSemiBold))),
		TextOptions{Size: textSmall, Color: theme.textMuted, Align: alignCenter})

	if o.previewLoading {
		drawText(screen, "Saving…", float64(w/2), float64(h-70), TextOptions{Size: textSmall, Color: theme.textMuted, Align: alignCenter})
	}
}

// drawFooter paints the page's key hints, or the pending status message.
func (o *gameOptions) drawFooter(screen *ebiten.Image, w, h int) {
	if o.status != "" {
		drawText(screen, o.status, 16, float64(h-26), TextOptions{Size: textSmall, Color: theme.textMuted})
		return
	}
	var hints []KeyHint
	switch o.page {
	case goMenu, goVersion, goCore, goDelete:
		hints = []KeyHint{{"A", "Select"}, {"B", "Back"}}
	case goScrape:
		hints = []KeyHint{{"A", "Type"}, {"B", "Back"}}
	case goMatches:
		hints = []KeyHint{{"A", "Preview"}, {"B", "Back"}}
	case goPreview:
		hints = []KeyHint{{"X", "Set"}, {"B", "Back"}}
	}
	drawKeyHints(screen, 16, h-32, hints, false)
}
