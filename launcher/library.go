package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"image"
	_ "image/jpeg"
	"image/png"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/hajimehoshi/ebiten/v2"
	xdraw "golang.org/x/image/draw"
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

// clone returns a copy whose CoreOptions maps are independent of g's. The library compares records before and after an edit to skip no-op writes, and a shallow copy would share the nested maps being mutated.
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

// libraryGameEqual reports whether two records carry the same data. LibraryGame is no longer comparable because CoreOptions holds maps.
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

// loadLibrary reads a card's library file fresh, so edits made while the card was away are never clobbered. A missing file is an empty library.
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

// saveLibraryLocked writes the library file atomically, creating the ROM directory when needed. Callers must hold libraryMu.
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

// libraryUpdate loads the file, applies fn to the game's record and saves it back. A no-op edit skips the write.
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

// librarySetVersion remembers the ROM selected for a game, relative to its system directory.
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

// libraryReconcile makes the card's library contain exactly the games currently found on it, preserving per-game state and dropping versions that no longer exist.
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
	list    uiList // the current page's rows: cursor and scroll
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

// menuRows builds the options menu rows: Version only for multi-version games, Core only when several cores are installed for the system.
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
	o.list.cursor = o.menuRow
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

// menuUIItems converts the options-menu row kinds into list items.
func (o *gameOptions) menuUIItems() []MenuItem {
	rows := o.menuRows()
	items := make([]MenuItem, len(rows))
	for i, kind := range rows {
		switch kind {
		case rowVersion:
			items[i] = MenuItem{label: "Version", value: o.game.Versions[o.currentVersionIndex()].Label, chevron: true}
		case rowCore:
			items[i] = MenuItem{label: "Core", value: coreDisplayName(o.chosenCore()), chevron: true}
		case rowRescrape:
			items[i] = MenuItem{label: "Rescrape"}
		case rowDelete:
			items[i] = MenuItem{label: "Delete", destructive: true}
		}
	}
	return items
}

// versionItems, coreItems and matchItems build the sub-page rows.
func (o *gameOptions) versionItems() []MenuItem {
	items := make([]MenuItem, len(o.game.Versions))
	for i, v := range o.game.Versions {
		items[i] = MenuItem{label: v.Label}
	}
	return items
}

func (o *gameOptions) coreItems() []MenuItem {
	items := make([]MenuItem, len(o.cores))
	chosen := o.chosenCore()
	for i, c := range o.cores {
		on := c == chosen
		items[i] = MenuItem{label: coreDisplayName(c), checked: &on}
	}
	return items
}

func (o *gameOptions) matchItems() []MenuItem {
	items := make([]MenuItem, len(o.matches))
	for i, m := range o.matches {
		items[i] = MenuItem{label: m.Name, value: m.Value()}
	}
	return items
}

func (o *gameOptions) updateMenu(b *Browser, pressed uint32) {
	rows := o.menuRows()
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		b.sfx.PlayBack()
		o.status = ""
		b.closeGameOptions()
		return
	}
	o.list.Use(listCard, 0)
	o.list.SetItems(o.menuUIItems())
	if ev, _ := o.list.Update(pressed); ev != listConfirm {
		return
	}
	b.sfx.PlayEnter()
	o.status = ""
	o.menuRow = o.list.Cursor()
	switch rows[o.list.Cursor()] {
	case rowVersion:
		o.list.cursor = o.currentVersionIndex()
		o.page = goVersion
	case rowCore:
		o.list.cursor = o.currentCoreIndex()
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
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		b.sfx.PlayBack()
		o.backToMenu()
		return
	}
	o.list.Use(listCard, 0)
	o.list.SetItems(o.versionItems())
	if ev, _ := o.list.Update(pressed); ev != listConfirm {
		return
	}
	v := o.game.Versions[o.list.Cursor()]
	if err := librarySetVersion(o.romsDir, o.game.System, o.game.Title, v.RelPath); err != nil {
		o.status = err.Error()
		return
	}
	o.rec = libraryRecord(o.romsDir, o.game.System, o.game.Title)
	b.sfx.PlayEnter()
	o.backToMenu()
}

func (o *gameOptions) updateCore(b *Browser, pressed uint32) {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		b.sfx.PlayBack()
		o.backToMenu()
		return
	}
	o.list.Use(listCard, 0)
	o.list.SetItems(o.coreItems())
	if ev, _ := o.list.Update(pressed); ev != listConfirm {
		return
	}
	if err := librarySetCore(o.romsDir, o.game.System, o.game.Title, o.cores[o.list.Cursor()]); err != nil {
		o.status = err.Error()
		return
	}
	o.rec = libraryRecord(o.romsDir, o.game.System, o.game.Title)
	b.sfx.PlayEnter()
	o.backToMenu()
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
			o.list.Reset()
			o.page = goMatches
		})
	}()
}

func (o *gameOptions) updateMatches(b *Browser, pressed uint32) {
	if o.searching || o.previewLoading {
		return
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		b.sfx.PlayBack()
		o.status = ""
		o.page = goScrape
		return
	}
	o.list.Use(listCard, 0)
	o.list.SetItems(o.matchItems())
	if ev, _ := o.list.Update(pressed); ev != listConfirm {
		return
	}
	o.startPreview(b, o.matches[o.list.Cursor()])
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

// deleteGame removes every ROM file of the game (the scan's grouping key is the base title, so disc sets and hidden playlist tracks go with it), its scraped art and its library entry. Savestates are kept.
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
	// Rescan on the next Update, not here: this runs while Browser.update holds
	// the view lock, and the scan's notify path takes the same lock.
	b.onMain(b.rescan)
	return nil
}

// currentVersionIndex returns the remembered version's position, 0 for the original version when nothing is remembered.
func (o *gameOptions) currentVersionIndex() int {
	for i, v := range o.game.Versions {
		if v.RelPath == o.rec.Version {
			return i
		}
	}
	return 0
}

// chosenCore returns the effective core: the one remembered in the library record when still installed, else the system's preferred one.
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

// drawCard paints the modal with the game header and returns the rect its rows are drawn in.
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
	o.list.Use(listCard, 0)
	o.list.SetItems(o.menuUIItems())
	o.list.Draw(screen, r)
}

func (o *gameOptions) drawVersions(screen *ebiten.Image, w, h int, thumb *artSlot) {
	const rowH = 44
	visible := min(len(o.game.Versions), o.list.Capacity(h-200))

	r := o.drawCard(screen, w, h, rowH, visible, fmt.Sprintf("%d versions", len(o.game.Versions)), thumb)
	o.list.Use(listCard, 0)
	o.list.SetItems(o.versionItems())
	o.list.Draw(screen, r)
}

func (o *gameOptions) drawCores(screen *ebiten.Image, w, h int, thumb *artSlot) {
	const rowH = 44
	visible := min(len(o.cores), o.list.Capacity(h-200))

	r := o.drawCard(screen, w, h, rowH, visible, "Core", thumb)
	o.list.Use(listCard, 0)
	o.list.SetItems(o.coreItems())
	o.list.Draw(screen, r)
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
	visible := min(len(o.matches), o.list.Capacity(h-200))
	r := o.drawCard(screen, w, h, rowH, visible, fmt.Sprintf("%d results", len(o.matches)), thumb)
	o.list.Use(listCard, 0)
	o.list.SetItems(o.matchItems())
	o.list.Draw(screen, r)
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
	var hints []barItem
	switch o.page {
	case goMenu, goVersion, goCore, goDelete:
		hints = []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Back"}}
	case goScrape:
		hints = []barItem{{Badge: "A", Text: "Type"}, {Badge: "B", Text: "Back"}}
	case goMatches:
		hints = []barItem{{Badge: "A", Text: "Preview"}, {Badge: "B", Text: "Back"}}
	case goPreview:
		hints = []barItem{{Badge: "X", Text: "Set"}, {Badge: "B", Text: "Back"}}
	}
	drawKeyHints(screen, 16, h-32, hints, false)
}

// --- Library runtime ---
//
// GameLibrary owns the ROM library as a domain: the scanned game list, the
// fsnotify filewatch, the per-card library.json reconcile, the scraper
// hookup and the artwork decode cache. The browser view reads Games() and
// ArtFor(); nothing here knows about widgets or input.

// GameLibrary is the scanned ROM library plus its watchers and art cache.
type GameLibrary struct {
	mu      sync.RWMutex
	roots   []string
	games   []GameEntry
	scraper *Scraper
	stopCh  chan struct{}
	wg      sync.WaitGroup
	notify  func() // called after games or art change; the view marks itself dirty

	artMu    sync.Mutex
	art      map[string]*artSlot
	artJobs  chan artJob
	artReady chan artResult
	// artLimit caps the artwork cache; the view raises it for the TV grid,
	// which keeps a whole page plus neighbours warm.
	artLimit atomic.Int32

	watcher    *fsnotify.Watcher
	libraryErr error
}

// NewGameLibrary scans romsDir and starts watching for filesystem changes. Watch setup failures are tolerated: the list just won't refresh live.
func NewGameLibrary(romsDir string) *GameLibrary {
	l := &GameLibrary{
		roots:    []string{romsDir},
		art:      make(map[string]*artSlot),
		artJobs:  make(chan artJob, 64),
		artReady: make(chan artResult, 64),
		stopCh:   make(chan struct{}),
	}
	l.artLimit.Store(8)
	l.rescan()

	if w, err := fsnotify.NewWatcher(); err == nil {
		l.watcher = w
		for _, root := range l.roots {
			l.addCardWatches(root)
		}
		l.wg.Go(l.watchLoop)
	}
	// Decode artwork on several goroutines: a TV page asks for nine images at
	// once, and a single worker left the grid blank long enough to feel like a
	// page-change stall.
	for range 3 {
		l.wg.Go(l.artLoop)
	}
	return l
}

// SetNotify registers the callback fired after the game list or artwork changes.
func (l *GameLibrary) SetNotify(fn func()) { l.notify = fn }

func (l *GameLibrary) changed() {
	if l.notify != nil {
		l.notify()
	}
}

// SetRoots replaces the scanned ROM roots, e.g. when a data card is inserted or removed, and rescans immediately so the list reflects the new cards.
func (l *GameLibrary) SetRoots(romsDirs []string) {
	l.mu.Lock()
	changed := !slices.Equal(l.roots, romsDirs)
	if changed {
		l.roots = slices.Clone(romsDirs)
	}
	l.mu.Unlock()
	if !changed {
		return
	}
	if l.watcher != nil {
		for _, root := range romsDirs {
			l.addCardWatches(root)
		}
	}
	l.rescan()
}

// SetScraper attaches the background art scraper and enqueues the current library. Rescans made before this call skip scraping.
func (l *GameLibrary) SetScraper(s *Scraper) {
	l.mu.Lock()
	l.scraper = s
	games := slices.Clone(l.games)
	libraryErr := l.libraryErr
	l.mu.Unlock()
	if s != nil && libraryErr == nil {
		s.Enqueue(games)
	}
}

// SetArtLimit caps the artwork cache; the grid view raises it for the TV page size.
func (l *GameLibrary) SetArtLimit(n int) { l.artLimit.Store(int32(n)) }

// Close stops the background filewatch and artwork goroutines.
func (l *GameLibrary) Close() error {
	close(l.stopCh)
	if l.watcher != nil {
		_ = l.watcher.Close()
	}
	l.wg.Wait()
	return nil
}

// Games returns a snapshot of the scanned library.
func (l *GameLibrary) Games() []GameEntry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.games)
}

// Err returns the last library reconcile error, "" when healthy.
func (l *GameLibrary) Err() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.libraryErr != nil {
		return l.libraryErr.Error()
	}
	return ""
}

func (l *GameLibrary) addWatchTree(root string) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if path != root && strings.HasPrefix(d.Name(), ".") {
			return filepath.SkipDir
		}
		_ = l.watcher.Add(path)
		return nil
	})
}

func (l *GameLibrary) addCardWatches(romsDir string) {
	l.addWatchTree(romsDir)
	l.addWatchTree(filepath.Join(filepath.Dir(filepath.Clean(romsDir)), "saves"))
}

func (l *GameLibrary) watchLoop() {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		select {
		case <-l.stopCh:
			return
		case ev, ok := <-l.watcher.Events:
			if !ok {
				return
			}
			if strings.HasPrefix(filepath.Base(ev.Name), ".") {
				continue
			}
			if ev.Has(fsnotify.Create) {
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					l.addWatchTree(ev.Name)
				}
			}
			if root, ok := l.saveRootFor(ev.Name); ok {
				l.invalidateRootArt(root)
				continue
			}
			if !ev.Has(fsnotify.Create) && !ev.Has(fsnotify.Write) && !ev.Has(fsnotify.Remove) && !ev.Has(fsnotify.Rename) {
				continue
			}
			// Debounce bursts of events into a single rescan.
			if timer == nil {
				timer = time.AfterFunc(300*time.Millisecond, l.rescan)
			} else {
				timer.Reset(300 * time.Millisecond)
			}
		case _, ok := <-l.watcher.Errors:
			if !ok {
				return
			}
		}
	}
}

func (l *GameLibrary) saveRootFor(path string) (string, bool) {
	l.mu.RLock()
	roots := slices.Clone(l.roots)
	l.mu.RUnlock()
	for _, root := range roots {
		saveDir := filepath.Join(filepath.Dir(filepath.Clean(root)), "saves")
		rel, err := filepath.Rel(saveDir, path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.Dir(filepath.Clean(root)), true
		}
	}
	return "", false
}

func (l *GameLibrary) rescan() {
	defer l.changed()
	l.mu.RLock()
	roots := slices.Clone(l.roots)
	l.mu.RUnlock()
	games, err := ScanROMs(roots...)
	l.mu.Lock()
	if err != nil {
		l.libraryErr = err
		l.mu.Unlock()
		return
	}
	var libraryErr error
	for _, root := range roots {
		var onCard []GameEntry
		for _, g := range games {
			if g.RomsDir() == root {
				onCard = append(onCard, g)
			}
		}
		if err := libraryReconcile(root, onCard); err != nil {
			libraryErr = err
			break
		}
	}
	l.games = games
	scraper := l.scraper
	l.libraryErr = libraryErr
	l.mu.Unlock()

	if scraper != nil && libraryErr == nil {
		scraper.Enqueue(games)
	}
}

// ArtFor returns the artwork slot for a game, queueing a decode job the first
// time it is seen. near holds the keys that must survive eviction; the caller
// passes it while already holding the read side of the view's locks.
// thumbW/thumbH is the card box the background draws into, which sizes the
// thumbnail cache entry (0,0 decodes the original, e.g. preview panes).
func (l *GameLibrary) ArtFor(g GameEntry, near map[string]bool, thumbW, thumbH int) *artSlot {
	key := artKey(g)
	l.artMu.Lock()
	slot := l.art[key]
	if slot != nil && slot.state != artPending {
		l.artMu.Unlock()
		return slot
	}
	if slot == nil {
		slot = &artSlot{}
		l.art[key] = slot
		l.evictArtLocked(near)
	}
	slot.state = artLoading
	l.artMu.Unlock()

	job := artJob{
		key:       key,
		bgPaths:   artBgPaths(g.RomsDir(), g.System, g.Title),
		logoPaths: artLogoPaths(g.RomsDir(), g.System, g.Title),
		thumbW:    thumbW,
		thumbH:    thumbH,
	}
	if libraryRecord(g.RomsDir(), g.System, g.Title).ScrapeStatus == ScrapeStatusUnmatched {
		job.fallbackPaths = savestateThumbnailCandidates(g)
	}
	select {
	case l.artJobs <- job:
	default:
		// Queue full: mark it pending so a later frame retries instead of
		// leaving the tile permanently blank.
		l.artMu.Lock()
		if l.art[key] == slot {
			slot.state = artPending
		}
		l.artMu.Unlock()
	}
	return slot
}

// evictArtLocked trims the art cache down to artLimit. Must be called with artMu held.
func (l *GameLibrary) evictArtLocked(near map[string]bool) {
	limit := int(l.artLimit.Load())
	if len(l.art) <= limit {
		return
	}
	for k := range l.art {
		if !near[k] {
			delete(l.art, k)
		}
	}
}

// DrainArt consumes finished decode jobs on the main goroutine, uploading decoded images as Ebiten textures. Call once per frame before rendering.
func (l *GameLibrary) DrainArt() {
	for {
		select {
		case res := <-l.artReady:
			l.artMu.Lock()
			slot := l.art[res.key]
			if slot != nil {
				slot.state = artReady
				if res.bg != nil {
					slot.img = ebiten.NewImageFromImage(res.bg)
				}
				if res.logo != nil {
					slot.logo = ebiten.NewImageFromImage(res.logo)
				}
				l.changed()
			}
			l.artMu.Unlock()
		default:
			return
		}
	}
}

// artLoop decodes artwork files off the main goroutine. It primes the thumbnail cache prune once, then serves decode jobs.
func (l *GameLibrary) artLoop() {
	pruneThumbCache()
	for {
		select {
		case <-l.stopCh:
			return
		case job := <-l.artJobs:
			bg := decodeFirstCached(job.bgPaths, job.thumbW, job.thumbH, false)
			if bg == nil {
				bg = decodeFirstCached(job.fallbackPaths, job.thumbW, job.thumbH, true)
			}
			logo := decodeFirstImage(job.logoPaths)
			select {
			case l.artReady <- artResult{key: job.key, bg: bg, logo: logo}:
			case <-l.stopCh:
				return
			}
		}
	}
}

func (l *GameLibrary) invalidateRootArt(root string) {
	prefix := filepath.Clean(root) + "\x00"
	l.artMu.Lock()
	for key := range l.art {
		if strings.HasPrefix(key, prefix) {
			delete(l.art, key)
		}
	}
	l.artMu.Unlock()
	l.changed()
}

// InvalidateArt drops the cached artwork for a game so the next frame reloads it from disk. Called by the scraper when new art has landed. A title can exist on both cards, so every matching entry is dropped.
func (l *GameLibrary) InvalidateArt(system, title string) {
	suffix := "\x00" + system + "\x00" + title
	l.artMu.Lock()
	for k := range l.art {
		if strings.HasSuffix(k, suffix) {
			delete(l.art, k)
		}
	}
	l.artMu.Unlock()
	l.changed()
}

// Systems lists all supported system folder names under roms/.
var Systems = []string{
	"32x", "arcade", "fc", "gb", "gba", "gbc", "gg", "lynx",
	"md", "mdcd", "ngp", "pce", "pcecd", "psx",
	"sfc", "sgfx", "sms", "ws",
}

// systemCoreChoices lists the libretro cores that can run a system's games,
// most preferred first. The firmware decides which are installed; cores
// missing from the libretro directory are simply not offered.
var systemCoreChoices = map[string][]string{
	"32x":    {"picodrive_libretro"},
	"arcade": {"fbneo_libretro"},
	"fc":     {"fceumm_libretro", "nestopia_libretro"},
	"gb":     {"gambatte_libretro", "mgba_libretro", "sameboy_libretro"},
	"gbc":    {"gambatte_libretro", "mgba_libretro", "sameboy_libretro"},
	"gg":     {"picodrive_libretro", "genesis_plus_gx_libretro"},
	"gba":    {"mgba_libretro", "gpsp_libretro", "vba_next_libretro"},
	"lynx":   {"handy_libretro"},
	"md":     {"picodrive_libretro", "genesis_plus_gx_libretro"},
	"mdcd":   {"picodrive_libretro", "genesis_plus_gx_libretro"},
	"ngp":    {"mednafen_ngp_libretro"},
	"pce":    {"mednafen_pce_fast_libretro", "beetle_pce_libretro"},
	"pcecd":  {"mednafen_pce_fast_libretro", "beetle_pce_libretro"},
	"psx":    {"pcsx_rearmed_libretro", "mednafen_psx_libretro"},
	"sfc":    {"snes9x_libretro", "snes9x2010_libretro"},
	"sgfx":   {"mednafen_supergrafx_libretro"},
	"sms":    {"picodrive_libretro", "genesis_plus_gx_libretro"},
	"ws":     {"mednafen_wswan_libretro"},
}

// coreNames are the display names of the known libretro cores; unknown ones
// fall back to their cleaned-up binary name.
var coreNames = map[string]string{
	"beetle_pce":      "Beetle PCE",
	"fceumm":          "FCEUmm",
	"gambatte":        "Gambatte",
	"genesis_plus_gx": "Genesis Plus GX",
	"gpsp":            "gpSP",
	"mednafen_psx":    "Beetle PSX",
	"mgba":            "mGBA",
	"nestopia":        "Nestopia",
	"picodrive":       "PicoDrive",
	"sameboy":         "SameBoy",
	"snes9x":          "Snes9x",
	"snes9x2010":      "Snes9x 2010",
	"vba_next":        "VBA Next",
}

var validROMExts = map[string]bool{
	".zip": true, ".7z": true, ".cue": true, ".m3u": true, ".chd": true,
	".iso": true, ".cso": true, ".pbp": true, ".cdi": true, ".gdi": true,
	".gb": true, ".gbc": true, ".gba": true, ".nes": true, ".sfc": true,
	".smc": true, ".md": true, ".gen": true, ".bin": true, ".sms": true,
	".gg": true, ".32x": true, ".pce": true, ".sgx": true, ".ngp": true,
	".ngc": true, ".ws": true, ".wsc": true, ".lnx": true, ".n64": true,
	".z64": true, ".v64": true, ".nds": true,
}

var discTagRe = regexp.MustCompile(`(?i)\s*[\(\[]dis[ck]\s*\d+[\)\]]`)
var cueFileRe = regexp.MustCompile(`(?i)^\s*FILE\s+"([^"]+)"`)

// GameVersion represents a single ROM/playlist file for a game.
type GameVersion struct {
	Label   string // Display label (filename without extension)
	Path    string // Full path relative to working dir
	RelPath string // Path relative to roms/<system>
}

// GameEntry represents a collapsed game in the browser list. Root is the card
// the game lives on: saves, art and version choices resolve against it, so
// they follow the ROM when the library is spread over two cards.
type GameEntry struct {
	Title    string
	System   string
	Root     string
	Versions []GameVersion
}

// RomsDir is the scanned ROM root the game came from.
func (g GameEntry) RomsDir() string { return filepath.Join(g.Root, "roms") }

// SaveDir holds this game's savestates and screenshots.
func (g GameEntry) SaveDir() string { return filepath.Join(g.Root, "saves") }

// LaunchRequest is emitted when the user selects a game to run. Root is the
// card the ROM lives on; its saves and screenshots belong to that card. Title
// is the clean display name from the browser, not the ROM filename. Slot is the
// savestate to resume, or -1 to start fresh.
type LaunchRequest struct {
	CorePath string
	ROMPath  string
	System   string // roms/ folder name, used for bezel artwork
	Root     string
	Title    string
	Slot     int
}

// saveDirFor returns the savestate directory of the card the ROM lives on.
func saveDirFor(req *LaunchRequest) string {
	if req != nil && req.Root != "" {
		return filepath.Join(req.Root, "saves")
	}
	saveDir, _ := filepath.Abs("saves")
	return saveDir
}

// romsDirFor returns the ROM root of the card the game lives on, whose library.json holds the game-scoped core settings.
func romsDirFor(req *LaunchRequest) string {
	if req != nil && req.Root != "" {
		return filepath.Join(req.Root, "roms")
	}
	romsDir, _ := filepath.Abs("roms")
	return romsDir
}

// launchPrompt is the resume / start-over prompt shown when launching a game
// that already has a savestate (mockup 06).
type launchPrompt struct {
	req    *LaunchRequest
	title  string
	slot   int       // savestate slot Resume restores
	saved  time.Time // when that slot was written
	cursor int       // 0 = Resume, 1 = Start Over

	thumb *ebiten.Image
}

// newLaunchPrompt returns nil when the game has no savestates to offer.
func newLaunchPrompt(req *LaunchRequest, saveDir string) *launchPrompt {
	// Savestates stay keyed by the ROM-derived title; only the label the prompt
	// shows uses the clean game name.
	storageTitle := gameTitle(req.ROMPath)
	label := req.Title
	if label == "" {
		label = parseBaseTitle(filepath.Base(req.ROMPath))
	}
	slots := FindSavestates(saveDir, storageTitle)
	newest := newestSavestate(slots)
	if newest == nil {
		return nil
	}
	p := &launchPrompt{req: req, title: label, slot: newest.Slot, saved: newest.ModTime}
	if img, err := decodeImageFile(thumbnailPath(saveDir, storageTitle, newest.Slot)); err == nil {
		p.thumb = ebiten.NewImageFromImage(img)
	}
	return p
}

// coreDir is where the firmware installs libretro cores. Overridden by tests.
var coreDir = "/usr/lib/libretro"

// corePath returns the core's library file, or "" when it is not installed.
func corePath(core string) string {
	p := filepath.Join(coreDir, core+".so")
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// coreDisplayName maps a core binary name to its UI label.
func coreDisplayName(core string) string {
	base := strings.TrimSuffix(core, "_libretro")
	if name, ok := coreNames[base]; ok {
		return name
	}
	base = strings.ReplaceAll(base, "_", " ")
	if base != "" {
		base = strings.ToUpper(base[:1]) + base[1:]
	}
	return base
}

// ResolveCorePath locates the default libretro core binary for a system: the first of its candidate cores installed on this device.
func ResolveCorePath(system string) (string, error) {
	if _, ok := systemCoreChoices[system]; !ok {
		return "", fmt.Errorf("unknown system: %s", system)
	}
	for _, core := range systemCoreChoices[system] {
		if p := corePath(core); p != "" {
			return p, nil
		}
	}
	return "", fmt.Errorf("no core installed for %s", system)
}

// AvailableCores lists the cores a system's games can run on, most preferred first. The game options menu shows the core picker only when this returns more than one.
func AvailableCores(system string) []string {
	var available []string
	for _, core := range systemCoreChoices[system] {
		if corePath(core) != "" {
			available = append(available, core)
		}
	}
	return available
}

// ScanROMs scans one or more ROM roots and merges them into a single list. Each card is scanned separately: two copies of the same game stay two entries, because Minime libraries are small enough that a stray duplicate is a non-issue and silently hiding a file would be worse.
func ScanROMs(romsDirs ...string) ([]GameEntry, error) {
	var all []GameEntry
	for _, dir := range romsDirs {
		entries, err := scanROMsRoot(dir)
		if err != nil {
			return nil, err
		}
		all = append(all, entries...)
	}
	slices.SortFunc(all, func(a, b GameEntry) int {
		if c := strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)); c != 0 {
			return c
		}
		if c := strings.Compare(a.System, b.System); c != 0 {
			return c
		}
		return strings.Compare(a.Root, b.Root)
	})
	return all, nil
}

// scanROMsRoot walks roms/<system> folders, hides playlist-referenced images and dot-prefixed entries, collapses multi-disc/multi-version files, and sorts alphabetically.
func scanROMsRoot(romsDir string) ([]GameEntry, error) {
	cardRoot := filepath.Dir(filepath.Clean(romsDir))
	type groupKey struct {
		system string
		title  string
	}
	type rawFile struct {
		path    string
		relPath string
		name    string
		ext     string
	}

	groups := make(map[groupKey]*GameEntry)

	for _, sys := range Systems {
		sysDir := filepath.Join(romsDir, sys)
		if _, err := os.Stat(sysDir); err != nil {
			continue
		}

		hiddenByDir := make(map[string]map[string]bool)
		var files []rawFile

		err := filepath.WalkDir(sysDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			name := d.Name()
			if path != sysDir && strings.HasPrefix(name, ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(name))
			if !validROMExts[ext] {
				return nil
			}

			dir := filepath.Dir(path)
			if ext == ".m3u" || ext == ".cue" {
				if hiddenByDir[dir] == nil {
					hiddenByDir[dir] = make(map[string]bool)
				}
				for _, ref := range parsePlaylistRefs(path, ext) {
					hiddenByDir[dir][strings.ToLower(ref)] = true
				}
			}

			rel, relErr := filepath.Rel(sysDir, path)
			if relErr != nil {
				rel = name
			}
			files = append(files, rawFile{
				path:    path,
				relPath: rel,
				name:    name,
				ext:     ext,
			})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", sysDir, err)
		}

		for _, f := range files {
			dir := filepath.Dir(f.path)
			if hidden := hiddenByDir[dir]; hidden != nil && hidden[strings.ToLower(f.name)] {
				continue
			}

			title := parseBaseTitle(f.name)
			key := groupKey{system: sys, title: strings.ToLower(title)}
			entry := groups[key]
			if entry == nil {
				entry = &GameEntry{
					Title:  title,
					System: sys,
					Root:   cardRoot,
				}
				groups[key] = entry
			}
			label := strings.TrimSuffix(f.name, filepath.Ext(f.name))
			entry.Versions = append(entry.Versions, GameVersion{
				Label:   label,
				Path:    f.path,
				RelPath: f.relPath,
			})
		}
	}

	entries := make([]GameEntry, 0, len(groups))
	for _, entry := range groups {
		entry.Versions = collapseMultiDisc(entry.Versions)
		slices.SortFunc(entry.Versions, func(a, b GameVersion) int {
			return strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label))
		})
		entries = append(entries, *entry)
	}

	slices.SortFunc(entries, func(a, b GameEntry) int {
		if c := strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)); c != 0 {
			return c
		}
		return strings.Compare(a.System, b.System)
	})

	return entries, nil
}

func parsePlaylistRefs(path, ext string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() {
		_ = f.Close()
	}()

	var refs []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if ext == ".m3u" {
			if strings.HasPrefix(line, "#") {
				continue
			}
			refs = append(refs, filepath.Base(line))
		} else if ext == ".cue" {
			if m := cueFileRe.FindStringSubmatch(line); len(m) == 2 {
				refs = append(refs, filepath.Base(m[1]))
			}
		}
	}
	if scanner.Err() != nil {
		return nil
	}
	return refs
}

func parseBaseTitle(filename string) string {
	base := strings.TrimSuffix(filename, filepath.Ext(filename))
	if idx := strings.IndexAny(base, "(["); idx >= 0 {
		base = base[:idx]
	}
	return strings.TrimSpace(base)
}

// collapseMultiDisc groups (Disc N)/(Disk N) files of the same version into one entry (preferring .m3u or Disc 1) so multi-disc games don't trigger version picking.
func collapseMultiDisc(versions []GameVersion) []GameVersion {
	if len(versions) <= 1 {
		return versions
	}
	byVersion := make(map[string]GameVersion)
	var order []string
	for _, v := range versions {
		norm := strings.ToLower(strings.TrimSpace(discTagRe.ReplaceAllString(v.Label, "")))
		prev, exists := byVersion[norm]
		if !exists {
			byVersion[norm] = v
			order = append(order, norm)
			continue
		}
		// Prefer .m3u, otherwise lexicographically earlier (e.g. Disc 1 before Disc 2).
		prevM3U := strings.EqualFold(filepath.Ext(prev.Path), ".m3u")
		currM3U := strings.EqualFold(filepath.Ext(v.Path), ".m3u")
		if currM3U && !prevM3U {
			byVersion[norm] = v
		} else if !prevM3U && strings.ToLower(v.Label) < strings.ToLower(prev.Label) {
			byVersion[norm] = v
		}
	}
	out := make([]GameVersion, 0, len(order))
	for _, k := range order {
		out = append(out, byVersion[k])
	}
	return out
}

type artState int

const (
	artPending artState = iota
	artLoading
	artReady
)

type artSlot struct {
	state artState
	img   *ebiten.Image // screenshot background
	logo  *ebiten.Image // wheel logo drawn over the background
}

type artJob struct {
	key           string
	bgPaths       []string
	logoPaths     []string
	fallbackPaths []string
	// thumbW/thumbH size the card box the background will draw into; 0,0
	// skips the thumbnail cache (preview panes that draw at odd sizes).
	thumbW, thumbH int
}

type artResult struct {
	key  string
	bg   image.Image
	logo image.Image
}

func decodeFirstCached(paths []string, w, h int, skipBlack bool) image.Image {
	for _, path := range paths {
		cached := thumbCachePath(path, w, h)
		if cached != "" {
			if img, err := decodeImageFile(cached); err == nil {
				return img
			}
			img, err := decodeImageFile(path)
			if err != nil {
				continue
			}
			if skipBlack && isBlackImage(img) {
				continue
			}
			if boxImg, ok := coverScaleToBox(img, w, h); ok {
				writeThumbCache(cached, boxImg)
				return boxImg
			}
			return img
		}
		img, err := decodeImageFile(path)
		if err != nil {
			continue
		}
		if skipBlack && isBlackImage(img) {
			continue
		}
		return img
	}
	return nil
}

// artCacheDir holds card-sized copies of the scraper's full-size art under
// the data card, so cold starts and HDMI re-execs decode a small PNG instead
// of every card's original screenshot. Entries are keyed by source path,
// size and mtime, so a rescrape simply produces a new file and the prune
// removes orphans.
const (
	artCacheDir   = "/mnt/sdcard/.minime/cache/thumbs"
	thumbPrunDays = 30
)

// thumbCachePath maps a source art file to its cached card-sized copy, folding the file's size and mtime into the name: a rescrape writes new source files, which then simply address a fresh cache entry. An empty result means "no cache for this source" (missing file, or w/h unset).
func thumbCachePath(src string, w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	st, err := os.Stat(src)
	if err != nil || st.IsDir() {
		return ""
	}
	hash := fnv.New64a()
	_, _ = fmt.Fprintf(hash, "%s:%d:%d", src, st.Size(), st.ModTime().UnixNano())
	return filepath.Join(artCacheDir,
		fmt.Sprintf("%016x-%dx%d.png", hash.Sum64(), w, h))
}

// coverScaleToBox scales img to exactly w×h with a center-crop cover fit — the same pixels the card blits, so the draw-side filter works 1:1 both for downscales and for the small screenshots the scraper saves. ok is false only when there is no box to fit.
func coverScaleToBox(img image.Image, w, h int) (image.Image, bool) {
	b := img.Bounds()
	if w <= 0 || h <= 0 {
		return img, false
	}
	scale := math.Max(float64(w)/float64(b.Dx()), float64(h)/float64(b.Dy()))
	cw := min(int(float64(w)/scale+0.5), b.Dx())
	ch := min(int(float64(h)/scale+0.5), b.Dy())
	region := image.Rect(b.Min.X+(b.Dx()-cw)/2, b.Min.Y+(b.Dy()-ch)/2,
		b.Min.X+(b.Dx()-cw)/2+cw, b.Min.Y+(b.Dy()-ch)/2+ch)
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.CatmullRom.Scale(out, out.Bounds(), img, region, xdraw.Src, nil)
	return out, true
}

// writeThumbCache encodes the prepared box image to the cache atomically: a temp file plus rename, so a crash never leaves a half-written PNG that a later decode would fail on (the miss path just re-decodes the source).
func writeThumbCache(cached string, img image.Image) {
	dir := filepath.Dir(cached)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	f, err := os.CreateTemp(dir, ".thumb-*")
	if err != nil {
		return
	}
	if png.Encode(f, img) == nil && f.Close() == nil {
		_ = os.Rename(f.Name(), cached)
	} else {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}
}

// pruneThumbCache removes thumbnail cache files older than thumbPrunDays; rescraped sources leave their old entries behind by design (the key folds in the source identity), so age is the only cheap orphan signal.
func pruneThumbCache() {
	entries, err := os.ReadDir(artCacheDir)
	if err != nil {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -thumbPrunDays)
	for _, e := range entries {
		info, err := e.Info()
		if err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(artCacheDir, e.Name()))
		}
	}
}
