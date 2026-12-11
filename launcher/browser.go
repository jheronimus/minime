package main

import (
	"bufio"
	"fmt"
	"hash/fnv"
	"image"
	"image/png"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/hajimehoshi/ebiten/v2"
	xdraw "golang.org/x/image/draw"
)

// Systems lists all supported system folder names under roms/.
var Systems = []string{
	"32x", "arcade", "dc", "fc", "gb", "gba", "gbc", "gg", "lynx",
	"md", "mdcd", "n64", "nds", "ngp", "pce", "pcecd", "psp", "psx",
	"sfc", "sgfx", "sms", "ss", "ws",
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
	"n64":    {"mupen64plus_next_libretro"},
	"nds":    {"melonds_libretro"},
	"ngp":    {"mednafen_ngp_libretro"},
	"pce":    {"mednafen_pce_fast_libretro", "beetle_pce_libretro"},
	"pcecd":  {"mednafen_pce_fast_libretro", "beetle_pce_libretro"},
	"psp":    {"ppsspp_libretro"},
	"psx":    {"pcsx_rearmed_libretro", "mednafen_psx_libretro"},
	"sfc":    {"snes9x_libretro", "snes9x2010_libretro"},
	"sgfx":   {"mednafen_supergrafx_libretro"},
	"sms":    {"picodrive_libretro", "genesis_plus_gx_libretro"},
	"ss":     {"yabause_libretro"},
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
	ext := ".so"
	if runtime.GOOS == "darwin" {
		ext = ".dylib"
	}
	p := filepath.Join(coreDir, core+ext)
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

// artState tracks whether a game's artwork tile is pending, decoding, or
// ready (img is nil when no artwork file exists).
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

// Browser manages the ROM list, the game options flow, and the fsnotify
// filewatch.
type Browser struct {
	roots []string
	input *InputService

	mu     sync.RWMutex
	games  []GameEntry
	cursor int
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

	// dispatch hands results from background workers (rescrape search,
	// preview, apply) to the Update goroutine, the only writer of UI state.
	dispatch chan func()

	// Grid artwork cache, keyed by artKey(game). Slots are decoded off-thread
	// and uploaded on the main goroutine during Draw.
	libraryErr error
	scraper    *Scraper
	artMu      sync.Mutex
	art        map[string]*artSlot
	artJobs    chan artJob
	artReady   chan artResult

	// canvas caches the settled launcher frame so an idle Draw costs one
	// blit instead of re-issuing every primitive's draw calls. dirty latches
	// a re-render; it is atomic because watchers and the scraper mutate art
	// state off the app goroutine.
	canvas   *ebiten.Image
	dirty    atomic.Bool
	themeVer uint64

	watcher *fsnotify.Watcher
	stopCh  chan struct{}
	wg      sync.WaitGroup
}

// NewBrowser scans romsDir and starts watching for filesystem changes. Watch setup failures are tolerated: the list just won't refresh live.
func NewBrowser(romsDir string, input *InputService) *Browser {
	b := &Browser{
		roots:    []string{romsDir},
		input:    input,
		art:      make(map[string]*artSlot),
		artJobs:  make(chan artJob, 64),
		artReady: make(chan artResult, 64),
		dispatch: make(chan func(), 16),
		stopCh:   make(chan struct{}),
	}
	b.rescan()
	b.dirty.Store(true)

	if w, err := fsnotify.NewWatcher(); err == nil {
		b.watcher = w
		for _, root := range b.roots {
			b.addCardWatches(root)
		}
		b.wg.Go(b.watchLoop)
	}
	// Decode artwork on several goroutines: a TV page asks for nine images at
	// once, and a single worker left the grid blank long enough to feel like a
	// page-change stall.
	for range 3 {
		b.wg.Go(b.artLoop)
	}

	return b
}

// SetRoots replaces the scanned ROM roots, e.g. when a data card is inserted or removed, and rescans immediately so the list reflects the new cards.
func (b *Browser) SetRoots(romsDirs []string) {
	b.mu.Lock()
	changed := !slices.Equal(b.roots, romsDirs)
	if changed {
		b.roots = slices.Clone(romsDirs)
	}
	b.mu.Unlock()
	if !changed {
		return
	}
	if b.watcher != nil {
		for _, root := range romsDirs {
			b.addCardWatches(root)
		}
	}
	b.rescan()
}

// SetSounds attaches the interface sounds played while resolving the launch prompt.
func (b *Browser) SetSounds(sfx *SoundEffects) {
	b.sfx = sfx
}

// SetScraper attaches the background art scraper and enqueues the current library. Rescans made before this call skip scraping.
func (b *Browser) SetScraper(s *Scraper) {
	b.mu.Lock()
	b.scraper = s
	games := slices.Clone(b.games)
	libraryErr := b.libraryErr
	b.mu.Unlock()
	if s != nil && libraryErr == nil {
		s.Enqueue(games)
	}
}

// Close stops the background filewatch goroutine.
func (b *Browser) Close() error {
	close(b.stopCh)
	if b.watcher != nil {
		_ = b.watcher.Close()
	}
	b.wg.Wait()
	if b.canvas != nil {
		b.canvas.Deallocate()
	}
	return nil
}

func (b *Browser) addWatchTree(root string) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if path != root && strings.HasPrefix(d.Name(), ".") {
			return filepath.SkipDir
		}
		_ = b.watcher.Add(path)
		return nil
	})
}

func (b *Browser) addCardWatches(romsDir string) {
	b.addWatchTree(romsDir)
	b.addWatchTree(filepath.Join(filepath.Dir(filepath.Clean(romsDir)), "saves"))
}

func (b *Browser) watchLoop() {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		select {
		case <-b.stopCh:
			return
		case ev, ok := <-b.watcher.Events:
			if !ok {
				return
			}
			if strings.HasPrefix(filepath.Base(ev.Name), ".") {
				continue
			}
			if ev.Has(fsnotify.Create) {
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					b.addWatchTree(ev.Name)
				}
			}
			if root, ok := b.saveRootFor(ev.Name); ok {
				b.invalidateRootArt(root)
				continue
			}
			if !ev.Has(fsnotify.Create) && !ev.Has(fsnotify.Write) && !ev.Has(fsnotify.Remove) && !ev.Has(fsnotify.Rename) {
				continue
			}
			// Debounce bursts of events into a single rescan.
			if timer == nil {
				timer = time.AfterFunc(300*time.Millisecond, b.rescan)
			} else {
				timer.Reset(300 * time.Millisecond)
			}
		case _, ok := <-b.watcher.Errors:
			if !ok {
				return
			}
		}
	}
}

func (b *Browser) saveRootFor(path string) (string, bool) {
	b.mu.RLock()
	roots := slices.Clone(b.roots)
	b.mu.RUnlock()
	for _, root := range roots {
		saveDir := filepath.Join(filepath.Dir(filepath.Clean(root)), "saves")
		rel, err := filepath.Rel(saveDir, path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.Dir(filepath.Clean(root)), true
		}
	}
	return "", false
}

func (b *Browser) rescan() {
	defer b.dirty.Store(true)
	b.mu.RLock()
	roots := slices.Clone(b.roots)
	b.mu.RUnlock()
	games, err := ScanROMs(roots...)
	b.mu.Lock()
	if err != nil {
		b.status = err.Error()
		b.mu.Unlock()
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
	b.games = games
	b.cursor = min(b.cursor, max(0, len(b.games)-1))
	scraper := b.scraper
	b.libraryErr = libraryErr
	if libraryErr != nil {
		b.status = libraryErr.Error()
	}
	b.mu.Unlock()

	if scraper != nil && libraryErr == nil {
		scraper.Enqueue(games)
	}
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
	b.mu.Unlock()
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
	prevCursor := b.cursor
	if b.hdmi {
		// TV grid: left/right walk one card with rollover, up/down jump a
		// row (three columns) and wrap around the library.
		n := len(b.games)
		if pressed&(1<<DeviceIDJoypadLeft) != 0 {
			b.cursor = (b.cursor - 1 + n) % n
			b.status = ""
		}
		if pressed&(1<<DeviceIDJoypadRight) != 0 {
			b.cursor = (b.cursor + 1) % n
			b.status = ""
		}
		if pressed&(1<<DeviceIDJoypadUp) != 0 {
			b.cursor = (b.cursor - gridColumns + n) % n
			b.status = ""
		}
		if pressed&(1<<DeviceIDJoypadDown) != 0 {
			b.cursor = (b.cursor + gridColumns) % n
			b.status = ""
		}
	} else {
		// Left/right roll over at the library edges. slideFrom is nudged one
		// card past the opposite end on a wrap so the strip still glides the
		// right way.
		n := len(b.games)
		if n > 1 {
			if pressed&(1<<DeviceIDJoypadLeft) != 0 {
				b.slideFrom = b.cursor
				b.cursor = (b.cursor - 1 + n) % n
				if b.cursor == n-1 {
					b.slideFrom = n
				}
				b.slideStart = time.Now()
				b.status = ""
			}
			if pressed&(1<<DeviceIDJoypadRight) != 0 {
				b.slideFrom = b.cursor
				b.cursor = (b.cursor + 1) % n
				if b.cursor == 0 {
					b.slideFrom = -1
				}
				b.slideStart = time.Now()
				b.status = ""
			}
		}
	}

	if b.cursor != prevCursor {
		b.sfx.PlayCard()
	}
	g := b.games[b.cursor]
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

	drawKeyHints(screen, 24, h-52, []KeyHint{{"A", "Confirm"}, {"B", "Cancel"}}, false)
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
	b.drainArt()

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
		b.opts.draw(dst, w, h, b.ensureArt(b.opts.game, nil, 0, 0))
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
		drawKeyHints(dst, 16, h-32, []KeyHint{
			{"A", "Play"},
			{"SELECT", "Edit"},
			{"MENU", "Settings"},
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
	start := (b.cursor / perPage) * perPage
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
			Focused:   i == b.cursor,
			StyleSeed: g.System + "\x00" + g.Title,
		}
		if slot.state == artReady {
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
		slideUnits = float64(b.slideFrom-b.cursor) * (1 - p) * (1 - p)
	}

	near := make(map[string]bool, 8)
	for i := b.cursor - 2; i <= b.cursor+2; i++ {
		if i >= 0 && i < len(b.games) {
			near[artKey(b.games[i])] = true
		}
	}

	for off := -1; off <= 1; off++ {
		i := b.cursor + off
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
		if slot.state == artReady {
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
	if i := b.cursor + 2; i < len(b.games) {
		b.ensureArt(b.games[i], near, cardW, cardH)
	}
	if i := b.cursor - 2; i >= 0 {
		b.ensureArt(b.games[i], near, cardW, cardH)
	}
}

// ensureArt returns the artwork slot for a game, queueing a decode job the first time it is seen. near holds the keys that must survive eviction; the caller passes it while already holding b.mu for reading. thumbW/thumbH is the card box the background draws into, which sizes the thumbnail cache entry (0,0 decodes the original, e.g. for preview panes).
func (b *Browser) ensureArt(g GameEntry, near map[string]bool, thumbW, thumbH int) *artSlot {
	key := artKey(g)
	b.artMu.Lock()
	slot := b.art[key]
	if slot != nil && slot.state != artPending {
		b.artMu.Unlock()
		return slot
	}
	if slot == nil {
		slot = &artSlot{}
		b.art[key] = slot
		b.evictArtLocked(near)
	}
	slot.state = artLoading
	b.artMu.Unlock()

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
	case b.artJobs <- job:
	default:
		// Queue full: mark it pending so a later Draw retries instead of
		// leaving the tile permanently blank.
		b.artMu.Lock()
		if b.art[key] == slot {
			slot.state = artPending
		}
		b.artMu.Unlock()
	}
	return slot
}

// evictArtLocked trims the art cache down to the games near the cursor. Must be called with artMu held.
func (b *Browser) evictArtLocked(near map[string]bool) {
	limit := 8
	if b.hdmi {
		// Keep the current TV page plus its neighbours, which are prefetched.
		limit = 3 * gridColumns * gridRows
	}
	if len(b.art) <= limit {
		return
	}
	for k := range b.art {
		if !near[k] {
			delete(b.art, k)
		}
	}
}

// drainArt consumes finished decode jobs on the main goroutine, uploading decoded images as Ebiten textures.
func (b *Browser) drainArt() {
	for {
		select {
		case res := <-b.artReady:
			b.artMu.Lock()
			slot := b.art[res.key]
			if slot != nil {
				slot.state = artReady
				if res.bg != nil {
					slot.img = ebiten.NewImageFromImage(res.bg)
				}
				if res.logo != nil {
					slot.logo = ebiten.NewImageFromImage(res.logo)
				}
				b.dirty.Store(true)
			}
			b.artMu.Unlock()
		default:
			return
		}
	}
}

// artLoop decodes artwork files off the main goroutine. It primes the thumbnail cache prune once, then serves decode jobs.
func (b *Browser) artLoop() {
	pruneThumbCache()
	for {
		select {
		case <-b.stopCh:
			return
		case job := <-b.artJobs:
			bg := decodeFirstCached(job.bgPaths, job.thumbW, job.thumbH, false)
			if bg == nil {
				bg = decodeFirstCached(job.fallbackPaths, job.thumbW, job.thumbH, true)
			}
			logo := decodeFirstImage(job.logoPaths)
			select {
			case b.artReady <- artResult{key: job.key, bg: bg, logo: logo}:
			case <-b.stopCh:
				return
			}
		}
	}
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

// decodeFirstCached decodes the first path that yields a usable image, preferring the card-sized thumbnail cache over the full-size source. w/h of 0 decodes the source directly (no caching). skipBlack mirrors decodeFirstNonBlackImage for savestate fallbacks; the cache is only written from sources that passed the same check.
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

func (b *Browser) invalidateRootArt(root string) {
	prefix := filepath.Clean(root) + "\x00"
	b.artMu.Lock()
	for key := range b.art {
		if strings.HasPrefix(key, prefix) {
			delete(b.art, key)
		}
	}
	b.artMu.Unlock()
	b.dirty.Store(true)
}

// Invalidate requests a full canvas re-render on the next Draw.
func (b *Browser) Invalidate() {
	b.dirty.Store(true)
}

// InvalidateArt drops the cached artwork for a game so the next Draw reloads it from disk. Called by the scraper when new art has landed. A title can exist on both cards, so every matching entry is dropped.
func (b *Browser) InvalidateArt(system, title string) {
	suffix := "\x00" + system + "\x00" + title
	b.artMu.Lock()
	for k := range b.art {
		if strings.HasSuffix(k, suffix) {
			delete(b.art, k)
		}
	}
	b.artMu.Unlock()
	b.dirty.Store(true)
}

// artKey identifies a game in the artwork cache, per card.
func artKey(g GameEntry) string {
	return g.Root + "\x00" + g.System + "\x00" + g.Title
}
