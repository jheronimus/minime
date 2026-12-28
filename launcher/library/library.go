package library

import (
	"bufio"
	"bytes"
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

	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/settings"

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

// Save is one savestate of a game. Slot is its identity: the number names the
// files (saves/<title>/st<N>), so a save list never carries a position that
// disagrees with its slot.
type Save struct {
	Slot      int
	Thumbnail string    // .png beside the state; "" when the capture failed
	ModTime   time.Time // when the state was written; the view formats the age
}

// Game is one game on one card: the ROM versions the scan found, the saves on
// that card, and the record of what we know and chose about it. The scanner
// produces it, the library lists it, the launch flow fills ROM, CorePath and
// Slot, the session runs it, and the scraper writes art named after it. Only
// the record half is persisted; everything rebuilt from the card is json:"-".
type Game struct {
	// Root is the card the game lives on: saves, art and version choices
	// resolve against it, so they follow the ROM when the library is spread
	// over two cards.
	Root     string `json:"-"`
	Versions []struct {
		Label   string // display label, the filename without extension
		Path    string // full path
		RelPath string // path relative to roms/<system>
	} `json:"-"`
	Saves    []Save `json:"-"` // the card's savestates, lowest slot first
	ROM      string `json:"-"` // the version being launched
	CorePath string `json:"-"` // the core binary the launch resolved
	Slot     int    `json:"-"` // savestate to resume; -1 starts cold

	System       string       `json:"system"`
	Title        string       `json:"title"`
	Version      string       `json:"version,omitempty"` // chosen ROM, relative to roms/<system>
	Core         string       `json:"core,omitempty"`    // chosen libretro core, overriding the system default
	ScrapeStatus ScrapeStatus `json:"scrape_status"`

	// CoreOptions holds this game's core option overrides, keyed by core name.
	// Core settings saved for every game live in settings.json instead.
	CoreOptions map[string]map[string]string `json:"core_options,omitempty"`
}

// addVersion appends one ROM file to the game.
func (g *Game) addVersion(label, path, rel string) {
	g.Versions = append(g.Versions, struct{ Label, Path, RelPath string }{label, path, rel})
}

// Launch annotates g with the resolved core, the ROM to run and the savestate
// slot to resume, and returns it as the launch request.
func (g Game) Launch(corePath, rom string, slot int) Game {
	g.CorePath, g.ROM, g.Slot = corePath, rom, slot
	return g
}

// Save returns the game's savestate in the given slot, false when the slot is
// empty.
func (g Game) Save(slot int) (Save, bool) {
	for _, save := range g.Saves {
		if save.Slot == slot {
			return save, true
		}
	}
	return Save{}, false
}

// NewestSave returns the most recently written save, nil when the game has
// none.
func (g Game) NewestSave() *Save { return NewestSave(g.Saves) }

// RomsDir is the ROM root of the card the game lives on, whose library.json
// holds the game-scoped core settings.
func (g Game) RomsDir() string { return g.cardDir("roms") }

// SaveDir holds this game's savestates and screenshots.
func (g Game) SaveDir() string { return g.cardDir("saves") }

// cardDir returns name inside the card the game lives on, or inside the
// working directory when there is no per-card root.
func (g Game) cardDir(name string) string {
	if g.Root != "" {
		return filepath.Join(g.Root, name)
	}
	dir, _ := filepath.Abs(name)
	return dir
}

// clone returns a copy whose CoreOptions maps are independent of g's. The library compares records before and after an edit to skip no-op writes, and a shallow copy would share the nested maps being mutated.
func (g Game) clone() Game {
	c := g
	if g.CoreOptions != nil {
		c.CoreOptions = make(map[string]map[string]string, len(g.CoreOptions))
		for core, options := range g.CoreOptions {
			c.CoreOptions[core] = maps.Clone(options)
		}
	}
	return c
}

// gameEqual reports whether two records carry the same data. Game is not comparable because CoreOptions holds maps.
func gameEqual(a, b Game) bool {
	return a.System == b.System &&
		a.Title == b.Title &&
		a.Version == b.Version &&
		a.Core == b.Core &&
		a.ScrapeStatus == b.ScrapeStatus &&
		maps.EqualFunc(a.CoreOptions, b.CoreOptions, maps.Equal)
}

// restore copies the persisted half of record onto g, leaving the scan half.
func (g *Game) restore(record Game) {
	g.Version, g.Core, g.ScrapeStatus, g.CoreOptions = record.Version, record.Core, record.ScrapeStatus, record.CoreOptions
}

// Library is one card's game library: the card it belongs to and the games
// scanned from it. It is stored as library.json beside the ROM folders, and
// only the games' persisted halves reach the file.
type Library struct {
	Card  platform.Card `json:"-"`
	Games []Game        `json:"games"`
}

// Game finds a game by system and case-insensitive title.
func (l *Library) Game(system, title string) (*Game, bool) {
	key := libraryGameKey(system, title)
	for i := range l.Games {
		if libraryGameKey(l.Games[i].System, l.Games[i].Title) == key {
			return &l.Games[i], true
		}
	}
	return nil, false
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

// loadLibrary reads a card's library file fresh, so edits made while the card was away are never clobbered. A missing file is an empty library.
func LoadLibrary(romsDir string) (Library, error) {
	libraryMu.Lock()
	defer libraryMu.Unlock()
	return loadLibraryLocked(romsDir)
}

func loadLibraryLocked(romsDir string) (Library, error) {
	card := platform.Card{Root: filepath.Dir(filepath.Clean(romsDir))}
	raw, err := os.ReadFile(libraryPath(romsDir))
	if os.IsNotExist(err) {
		return Library{Card: card}, nil
	}
	if err != nil {
		return Library{}, fmt.Errorf("read game library %s: %w", libraryPath(romsDir), err)
	}
	var lib Library
	if err := json.Unmarshal(raw, &lib); err != nil {
		return Library{}, fmt.Errorf("decode game library %s: %w", libraryPath(romsDir), err)
	}
	lib.Card = card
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
	if err := settings.WriteFileAtomic(path, data, 0644); err != nil {
		return fmt.Errorf("write game library %s: %w", path, err)
	}
	return nil
}

// LibraryRecord returns a game's persisted state. Missing records are pending.
func LibraryRecord(romsDir, system, title string) Game {
	lib, err := LoadLibrary(romsDir)
	if err != nil {
		return Game{System: system, Title: title, ScrapeStatus: ScrapeStatusPending}
	}
	if record, ok := lib.Game(system, title); ok {
		return *record
	}
	return Game{System: system, Title: title, ScrapeStatus: ScrapeStatusPending}
}

// libraryUpdate loads the file, applies fn to the game's record and saves it back. A no-op edit skips the write.
func LibraryUpdate(romsDir, system, title string, fn func(*Game)) error {
	libraryMu.Lock()
	defer libraryMu.Unlock()

	lib, err := loadLibraryLocked(romsDir)
	if err != nil {
		return err
	}
	key := libraryGameKey(system, title)
	idx := slices.IndexFunc(lib.Games, func(g Game) bool {
		return libraryGameKey(g.System, g.Title) == key
	})
	var record Game
	if idx >= 0 {
		record = lib.Games[idx]
	} else {
		record = Game{System: system, Title: title, ScrapeStatus: ScrapeStatusPending}
	}
	before := record.clone()
	fn(&record)
	if gameEqual(record, before) {
		return nil
	}
	if idx >= 0 {
		lib.Games[idx] = record
	} else {
		lib.Games = append(lib.Games, record)
	}
	return saveLibraryLocked(romsDir, lib)
}

// LibrarySetVersion remembers the ROM selected for a game, relative to its system directory.
func LibrarySetVersion(romsDir, system, title, version string) error {
	return LibraryUpdate(romsDir, system, title, func(record *Game) {
		record.Version = version
	})
}

// LibrarySetCore remembers the libretro core a game launches with.
func LibrarySetCore(romsDir, system, title, core string) error {
	return LibraryUpdate(romsDir, system, title, func(record *Game) {
		record.Core = core
	})
}

// librarySetScrapeStatus persists the latest scraper result for a game.
func librarySetScrapeStatus(romsDir, system, title string, status ScrapeStatus) error {
	return LibraryUpdate(romsDir, system, title, func(record *Game) {
		record.ScrapeStatus = status
	})
}

// LibraryRemove drops a game's record from the library file.
func LibraryRemove(romsDir, system, title string) error {
	libraryMu.Lock()
	defer libraryMu.Unlock()

	lib, err := loadLibraryLocked(romsDir)
	if err != nil {
		return err
	}
	key := libraryGameKey(system, title)
	games := slices.DeleteFunc(slices.Clone(lib.Games), func(g Game) bool {
		return libraryGameKey(g.System, g.Title) == key
	})
	if len(games) == len(lib.Games) {
		return nil
	}
	lib.Games = games
	return saveLibraryLocked(romsDir, lib)
}

// libraryReconcile makes the card's library contain exactly the games currently found on it, preserving per-game state and dropping versions that no longer exist. settings lets the removed-game cleanup clear the persisted last-game focus.
func libraryReconcile(romsDir string, games []Game, store *settings.SettingsStore) error {
	libraryMu.Lock()
	defer libraryMu.Unlock()

	lib, err := loadLibraryLocked(romsDir)
	if err != nil {
		return err
	}
	byKey := make(map[string]Game, len(lib.Games))
	for _, game := range lib.Games {
		byKey[libraryGameKey(game.System, game.Title)] = game
	}

	current := make([]Game, 0, len(games))
	for _, game := range games {
		if record, ok := byKey[libraryGameKey(game.System, game.Title)]; ok {
			game.restore(record)
			delete(byKey, libraryGameKey(game.System, game.Title))
		}
		if game.ScrapeStatus == "" {
			game.ScrapeStatus = ScrapeStatusPending
		}
		if game.Version != "" && !slices.ContainsFunc(game.Versions, func(version struct{ Label, Path, RelPath string }) bool {
			return version.RelPath == game.Version
		}) {
			game.Version = ""
		}
		current = append(current, game)
	}
	// Records left over in byKey are games deleted from the card: drop their
	// entries and the scraped art they left behind.
	for _, record := range byKey {
		RemoveGameMedia(store, romsDir, record.System, record.Title)
	}
	slices.SortFunc(current, func(a, b Game) int {
		if c := strings.Compare(a.System, b.System); c != 0 {
			return c
		}
		return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
	})
	if slices.EqualFunc(lib.Games, current, gameEqual) {
		return nil
	}
	lib.Games = current
	return saveLibraryLocked(romsDir, lib)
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
	games   []Game
	scraper *Scraper
	// settings lets reconcile clear the persisted last-game focus when its
	// game disappears from the card.
	settings *settings.SettingsStore
	stopCh   chan struct{}
	wg       sync.WaitGroup
	notify   func() // called after games or art change; the view marks itself dirty
	// releaseArt drops render-cache composites built from a released artwork
	// image; wired by the composition root to the shell's cache.
	releaseArt func(*ebiten.Image)

	artMu    sync.Mutex
	art      map[string]*ArtSlot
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
		art:      make(map[string]*ArtSlot),
		artJobs:  make(chan artJob, 64),
		artReady: make(chan artResult, 64),
		stopCh:   make(chan struct{}),
	}
	l.artLimit.Store(8)
	l.Rescan()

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

// SetArtRelease wires the callback that drops render-cache composites built
// from a released artwork image; the cache lives in the shell, the images in
// this package, so the wiring layer connects them.
func (l *GameLibrary) SetArtRelease(fn func(img *ebiten.Image)) { l.releaseArt = fn }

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
	l.Rescan()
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

// SetSettings attaches the settings store reconcile consults when a game's removal clears the persisted last-game focus.
func (l *GameLibrary) SetSettings(s *settings.SettingsStore) {
	l.mu.Lock()
	l.settings = s
	l.mu.Unlock()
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
func (l *GameLibrary) Games() []Game {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.games)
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
				timer = time.AfterFunc(300*time.Millisecond, l.Rescan)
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

func (l *GameLibrary) Rescan() {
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
		var onCard []Game
		for _, g := range games {
			if g.RomsDir() == root {
				onCard = append(onCard, g)
			}
		}
		if err := libraryReconcile(root, onCard, l.settings); err != nil {
			libraryErr = err
			break
		}
	}
	for i := range games {
		games[i].Saves = FindSavestates(games[i].SaveDir(), GameTitle(games[i].Versions[0].Path))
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
// ArtKey identifies a game in the artwork cache, per card.
func ArtKey(g Game) string {
	return g.Root + "\x00" + g.System + "\x00" + g.Title
}

func (l *GameLibrary) ArtFor(g Game, near map[string]bool, thumbW, thumbH int) *ArtSlot {
	key := ArtKey(g)
	l.artMu.Lock()
	slot := l.art[key]
	if slot != nil && slot.state != artPending {
		l.artMu.Unlock()
		return slot
	}
	if slot == nil {
		slot = &ArtSlot{}
		l.art[key] = slot
		l.evictArtLocked(near)
	}
	slot.state = artLoading
	l.artMu.Unlock()

	job := artJob{
		key:       key,
		bgPaths:   artPaths(g.RomsDir(), g.System, g.Title),
		logoPaths: artLogoPaths(g.RomsDir(), g.System, g.Title),
		thumbW:    thumbW,
		thumbH:    thumbH,
	}
	if LibraryRecord(g.RomsDir(), g.System, g.Title).ScrapeStatus == ScrapeStatusUnmatched {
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
			slot := l.art[k]
			slot.release(l.releaseArt)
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
				slot.release(l.releaseArt)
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
			logo := DecodeFirstImage(job.logoPaths)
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

// systemCoreChoices lists the libretro cores that can run a system's games,
// most preferred first. The firmware decides which are installed; cores
// missing from the libretro directory are simply not offered.
var systemCoreChoices = map[string][]string{
	"32x":    {"picodrive_libretro"},
	"arcade": {"fbneo_libretro"},
	"dc":     {"flycast_libretro"},
	"fc":     {"fceumm_libretro", "nestopia_libretro"},
	"gb":     {"gambatte_libretro", "mgba_libretro", "sameboy_libretro"},
	"gbc":    {"gambatte_libretro", "mgba_libretro", "sameboy_libretro"},
	"gg":     {"picodrive_libretro", "genesis_plus_gx_libretro"},
	"gba":    {"mgba_libretro", "gpsp_libretro", "vba_next_libretro"},
	"lynx":   {"handy_libretro"},
	"md":     {"picodrive_libretro", "genesis_plus_gx_libretro"},
	"mdcd":   {"picodrive_libretro", "genesis_plus_gx_libretro"},
	"nds":    {"seedlessds_libretro"},
	"ngp":    {"mednafen_ngp_libretro"},
	"pce":    {"mednafen_pce_fast_libretro", "beetle_pce_libretro"},
	"pcecd":  {"mednafen_pce_fast_libretro", "beetle_pce_libretro"},
	"psx":    {"pcsx_rearmed_libretro", "mednafen_psx_libretro"},
	"sfc":    {"snes9x_libretro", "snes9x2010_libretro"},
	"sgfx":   {"mednafen_supergrafx_libretro"},
	"sms":    {"picodrive_libretro", "genesis_plus_gx_libretro"},
	"ss":     {"yabasanshiro_libretro"},
	"ws":     {"mednafen_wswan_libretro"},
}

// coreNames are the display names of the known libretro cores; unknown ones
// fall back to their cleaned-up binary name.
var coreNames = map[string]string{
	"beetle_pce":      "Beetle PCE",
	"fceumm":          "FCEUmm",
	"flycast":         "Flycast",
	"gambatte":        "Gambatte",
	"genesis_plus_gx": "Genesis Plus GX",
	"gpsp":            "gpSP",
	"mednafen_psx":    "Beetle PSX",
	"mgba":            "mGBA",
	"nestopia":        "Nestopia",
	"picodrive":       "PicoDrive",
	"sameboy":         "SameBoy",
	"seedlessds":      "SeedlessDS",
	"snes9x":          "Snes9x",
	"snes9x2010":      "Snes9x 2010",
	"vba_next":        "VBA Next",
	"yabasanshiro":    "YabaSanshiro",
}

var ValidROMExts = map[string]bool{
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

// CoreDir is where the firmware installs libretro cores. Overridden by tests.
var CoreDir = "/usr/lib/libretro"

// ExtraCoreDir is a second core directory on the card for cores the firmware
// does not ship, so a core under test runs without an image rebuild.
// Overridden by tests.
var ExtraCoreDir = filepath.Join(settings.AppRoot(), "libretro")

// corePath returns the core's library file, or "" when it is not installed.
func CorePath(core string) string {
	for _, dir := range [...]string{CoreDir, ExtraCoreDir} {
		p := filepath.Join(dir, core+".so")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// CoreDisplayName maps a core binary name to its UI label.
func CoreDisplayName(core string) string {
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
		if p := CorePath(core); p != "" {
			return p, nil
		}
	}
	return "", fmt.Errorf("no core installed for %s", system)
}

// AvailableCores lists the cores a system's games can run on, most preferred first. The game options menu shows the core picker only when this returns more than one.
func AvailableCores(system string) []string {
	var available []string
	for _, core := range systemCoreChoices[system] {
		if CorePath(core) != "" {
			available = append(available, core)
		}
	}
	return available
}

// ScanROMs scans one or more ROM roots and merges them into a single list. Each card is scanned separately: two copies of the same game stay two entries, because Minime libraries are small enough that a stray duplicate is a non-issue and silently hiding a file would be worse.
func ScanROMs(romsDirs ...string) ([]Game, error) {
	var all []Game
	for _, dir := range romsDirs {
		entries, err := scanROMsRoot(dir)
		if err != nil {
			return nil, err
		}
		all = append(all, entries...)
	}
	slices.SortFunc(all, func(a, b Game) int {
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

// scanROMsRoot walks roms/<system> folders, hides playlist-referenced images and dot-prefixed entries and collapses multi-disc/multi-version files.
func scanROMsRoot(romsDir string) ([]Game, error) {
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

	groups := make(map[groupKey]*Game)

	for _, sys := range platform.Systems {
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
			if !ValidROMExts[ext] {
				return nil
			}

			dir := filepath.Dir(path)
			if ext == ".m3u" || ext == ".cue" {
				if hiddenByDir[dir] == nil {
					hiddenByDir[dir] = make(map[string]bool)
				}
				for _, ref := range ParsePlaylistRefs(path, ext) {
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

			title := ParseBaseTitle(f.name)
			key := groupKey{system: sys, title: strings.ToLower(title)}
			entry := groups[key]
			if entry == nil {
				entry = &Game{
					Title:  title,
					System: sys,
					Root:   cardRoot,
				}
				groups[key] = entry
			}
			label := strings.TrimSuffix(f.name, filepath.Ext(f.name))
			entry.addVersion(label, f.path, f.relPath)
		}
	}

	entries := make([]Game, 0, len(groups))
	for _, entry := range groups {
		entry.Versions = collapseMultiDisc(entry.Versions)
		slices.SortFunc(entry.Versions, func(a, b struct{ Label, Path, RelPath string }) int {
			return strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label))
		})
		entries = append(entries, *entry)
	}

	return entries, nil
}

func ParsePlaylistRefs(path, ext string) []string {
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

func ParseBaseTitle(filename string) string {
	base := strings.TrimSuffix(filename, filepath.Ext(filename))
	if idx := strings.IndexAny(base, "(["); idx >= 0 {
		base = base[:idx]
	}
	return strings.TrimSpace(base)
}

// collapseMultiDisc groups (Disc N)/(Disk N) files of the same version into one entry (preferring .m3u or Disc 1) so multi-disc games don't trigger version picking.
func collapseMultiDisc(versions []struct{ Label, Path, RelPath string }) []struct{ Label, Path, RelPath string } {
	if len(versions) <= 1 {
		return versions
	}
	byVersion := make(map[string]struct{ Label, Path, RelPath string })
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
	out := make([]struct{ Label, Path, RelPath string }, 0, len(order))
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

type ArtSlot struct {
	state artState
	img   *ebiten.Image // screenshot background
	logo  *ebiten.Image // wheel logo drawn over the background
}

// release drops the render-cache composites built from this slot's textures,
// then the textures themselves. Order matters: a composite holds a pointer to
// the artwork it was drawn from, so releasing the texture first would leave the
// cache holding a freed image. releaseArt is nil when no cache is wired.
func (s *ArtSlot) release(releaseArt func(*ebiten.Image)) {
	for _, img := range []*ebiten.Image{s.img, s.logo} {
		if img == nil {
			continue
		}
		if releaseArt != nil {
			releaseArt(img)
		}
		img.Deallocate()
	}
}

// Ready reports whether the slot has finished loading art.
func (s *ArtSlot) Ready() bool { return s.state == artReady }

// Image returns the decoded background, or nil while pending.
func (s *ArtSlot) Image() *ebiten.Image { return s.img }

// Logo returns the decoded wheel logo, or nil while pending.
func (s *ArtSlot) Logo() *ebiten.Image { return s.logo }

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

// DecodeImageFile reads and decodes the image at path.
func DecodeImageFile(path string) (image.Image, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return decodeImage(data, path)
}

// DecodeFirstImage returns the first candidate path that reads and decodes, nil when none does.
func DecodeFirstImage(paths []string) image.Image {
	for _, p := range paths {
		if img, err := DecodeImageFile(p); err == nil {
			return img
		}
	}
	return nil
}

func decodeImage(data []byte, name string) (image.Image, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", name, err)
	}
	return img, nil
}

func decodeFirstCached(paths []string, w, h int, skipBlack bool) image.Image {
	for _, path := range paths {
		cached := thumbCachePath(path, w, h)
		if cached != "" {
			if img, err := DecodeImageFile(cached); err == nil {
				return img
			}
			img, err := DecodeImageFile(path)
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
		img, err := DecodeImageFile(path)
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
