package main

import (
	"bufio"
	"fmt"
	"image"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/hajimehoshi/ebiten/v2"
)

// Systems lists all supported system folder names under roms/.
var Systems = []string{
	"32x", "arcade", "dc", "fc", "gb", "gba", "gbc", "gg", "lynx",
	"md", "mdcd", "n64", "nds", "ngp", "pce", "pcecd", "psp", "psx",
	"sfc", "sgfx", "sms", "ss", "ws",
}

var systemCores = map[string]string{
	"32x":    "picodrive_libretro",
	"arcade": "fbneo_libretro",
	"dc":     "flycast_libretro",
	"fc":     "fceumm_libretro",
	"gb":     "gambatte_libretro",
	"gba":    "mgba_libretro",
	"gbc":    "gambatte_libretro",
	"gg":     "picodrive_libretro",
	"lynx":   "handy_libretro",
	"md":     "picodrive_libretro",
	"mdcd":   "picodrive_libretro",
	"n64":    "mupen64plus_next_libretro",
	"nds":    "melonds_libretro",
	"ngp":    "mednafen_ngp_libretro",
	"pce":    "mednafen_pce_fast_libretro",
	"pcecd":  "mednafen_pce_fast_libretro",
	"psp":    "ppsspp_libretro",
	"psx":    "pcsx_rearmed_libretro",
	"sfc":    "snes9x_libretro",
	"sgfx":   "mednafen_supergrafx_libretro",
	"sms":    "picodrive_libretro",
	"ss":     "yabause_libretro",
	"ws":     "mednafen_wswan_libretro",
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

// ResolveCorePath locates the libretro core binary for a system.
func ResolveCorePath(system string) (string, error) {
	base, ok := systemCores[system]
	if !ok {
		return "", fmt.Errorf("unknown system: %s", system)
	}
	ext := ".so"
	if runtime.GOOS == "darwin" {
		ext = ".dylib"
	}
	name := base + ext
	p := filepath.Join("/usr/lib/libretro", name)
	if _, err := os.Stat(p); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("core not found: %s", name)
}

// ScanROMs scans one or more ROM roots and merges them into a single list.
// Each card is scanned separately: two copies of the same game stay two
// entries, because Minime libraries are small enough that a stray duplicate is
// a non-issue and silently hiding a file would be worse.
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

// scanROMsRoot walks roms/<system> folders, hides playlist-referenced images and
// dot-prefixed entries, collapses multi-disc/multi-version files, and sorts alphabetically.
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
	return refs
}

func parseBaseTitle(filename string) string {
	base := strings.TrimSuffix(filename, filepath.Ext(filename))
	if idx := strings.IndexAny(base, "(["); idx >= 0 {
		base = base[:idx]
	}
	return strings.TrimSpace(base)
}

// collapseMultiDisc groups (Disc N)/(Disk N) files of the same version into one
// entry (preferring .m3u or Disc 1) so multi-disc games don't trigger version picking.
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
}

type artResult struct {
	key  string
	bg   image.Image
	logo image.Image
}

// Browser manages the ROM list, version picker, and fsnotify filewatch.
type Browser struct {
	roots []string
	input *InputService

	mu      sync.RWMutex
	games   []GameEntry
	cursor  int
	status  string
	picking *GameEntry
	verCur  int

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

	// Grid artwork cache, keyed by artKey(game). Slots are decoded off-thread
	// and uploaded on the main goroutine during Draw.
	library    *GameLibrary
	libraryErr error
	scraper    *Scraper
	artMu      sync.Mutex
	art        map[string]*artSlot
	artJobs    chan artJob
	artReady   chan artResult

	watcher *fsnotify.Watcher
	stopCh  chan struct{}
	wg      sync.WaitGroup
}

// NewBrowser scans romsDir and starts watching for filesystem changes.
// Watch setup failures are tolerated: the list just won't refresh live.
func NewBrowser(romsDir string, input *InputService) *Browser {
	b := &Browser{
		roots:    []string{romsDir},
		input:    input,
		library:  NewGameLibrary(),
		art:      make(map[string]*artSlot),
		artJobs:  make(chan artJob, 64),
		artReady: make(chan artResult, 64),
		stopCh:   make(chan struct{}),
	}
	b.rescan()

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

// SetRoots replaces the scanned ROM roots, e.g. when a data card is inserted
// or removed, and rescans immediately so the list reflects the new cards.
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

// SetSounds attaches the interface sounds played while resolving the launch
// prompt.
func (b *Browser) SetSounds(sfx *SoundEffects) {
	b.sfx = sfx
}

// SetScraper attaches the background art scraper and enqueues the current
// library. Rescans made before this call skip scraping.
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
	libraryErr := b.library.Reconcile(roots, games)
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

// SetHDMIMode switches between the handheld carousel and the TV grid.
func (b *Browser) SetHDMIMode(on bool) {
	b.mu.Lock()
	b.hdmi = on
	b.mu.Unlock()
}

// SetStatus sets a brief status/error message shown at the bottom of the browser.
func (b *Browser) SetStatus(msg string) {
	b.mu.Lock()
	b.status = msg
	b.mu.Unlock()
}

// Update processes navigation input and returns a LaunchRequest if a game is chosen.
func (b *Browser) Update() *LaunchRequest {
	var mask uint32
	if b.input != nil {
		mask = b.input.RawState()
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.prompt != nil {
		return b.updatePrompt(mask)
	}
	pressed := b.pollButtons(mask)

	if b.picking != nil {
		b.verCur = moveCursor(b.verCur, pressed, len(b.picking.Versions), DeviceIDJoypadUp, DeviceIDJoypadDown)
		if pressed&(1<<DeviceIDJoypadB) != 0 {
			b.picking = nil
			return nil
		}
		if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 {
			v := b.picking.Versions[b.verCur]
			sys := b.picking.System
			title := b.picking.Title
			root := b.picking.Root
			b.picking = nil
			if err := b.library.SetVersion(filepath.Join(root, "roms"), sys, title, v.RelPath); err != nil {
				b.status = err.Error()
				return nil
			}
			return b.withPrompt(b.buildLaunch(sys, v.Path, root, title))
		}
		return nil
	}

	if len(b.games) == 0 {
		return nil
	}
	if b.hdmi {
		// TV grid: left/right walk one card with rollover, up/down jump a
		// row (three columns) and wrap around the library.
		if n := len(b.games); n > 0 {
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
		}
		g := b.games[b.cursor]
		if pressed&(1<<DeviceIDJoypadSelect) != 0 && len(g.Versions) > 1 {
			b.openPicker(g)
			return nil
		}
		if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 {
			return b.beginLaunch(g)
		}
		return nil
	}
	// Left/right roll over at the library edges. slideFrom is nudged one card
	// past the opposite end on a wrap so the strip still glides the right way.
	if n := len(b.games); n > 1 {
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

	g := b.games[b.cursor]
	if pressed&(1<<DeviceIDJoypadSelect) != 0 && len(g.Versions) > 1 {
		b.openPicker(g)
		return nil
	}

	if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 {
		return b.beginLaunch(g)
	}

	return nil
}

// beginLaunch resolves the game's version before handing it to withPrompt.
func (b *Browser) beginLaunch(g GameEntry) *LaunchRequest {
	return b.withPrompt(b.launchOrPick(g))
}

// withPrompt shows the resume prompt when the game already has savestates, so
// progress is never resumed or restarted by accident. It returns the request
// only when launching can proceed directly.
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

// updatePrompt resolves the Resume / Start Over chooser and returns the request
// with its savestate slot set when the player confirms.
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

// drawPrompt renders the resume prompt (mockup 06): the saved frame with its
// badge above the Resume / Start Over actions.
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
		Badge:   fmt.Sprintf("Saved %s · Slot %d", relativeTime(p.saved), p.slot+1),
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

// launchOrPick launches the remembered version of g, or opens the picker when
// the game has several versions and none is remembered.
func (b *Browser) launchOrPick(g GameEntry) *LaunchRequest {
	if len(g.Versions) == 1 {
		return b.buildLaunch(g.System, g.Versions[0].Path, g.Root, g.Title)
	}
	saved := b.library.Record(g.RomsDir(), g.System, g.Title).Version
	if saved != "" {
		for _, v := range g.Versions {
			if v.RelPath == saved {
				return b.buildLaunch(g.System, v.Path, g.Root, g.Title)
			}
		}
	}
	b.openPicker(g)
	return nil
}

// pollButtons edge-detects button presses and auto-repeats held horizontal
// directions (250ms delay, 60ms rate) for fast scrolling through the grid.
func (b *Browser) pollButtons(mask uint32) (pressed uint32) {
	return b.repeater.poll(mask, DeviceIDJoypadLeft, DeviceIDJoypadRight)
}

func (b *Browser) openPicker(g GameEntry) {
	b.picking = &g // g is a value parameter, safe to retain
	b.verCur = 0
	saved := b.library.Record(g.RomsDir(), g.System, g.Title).Version
	for i, v := range g.Versions {
		if v.RelPath == saved {
			b.verCur = i
			break
		}
	}
}

func (b *Browser) buildLaunch(system, romPath, root, title string) *LaunchRequest {
	corePath, err := ResolveCorePath(system)
	if err != nil {
		b.status = err.Error()
		return nil
	}
	b.status = ""
	return &LaunchRequest{
		CorePath: corePath,
		ROMPath:  romPath,
		Root:     root,
		Title:    title,
		Slot:     -1,
	}
}

// Draw renders the full-screen game carousel or the version picker.
func (b *Browser) Draw(screen *ebiten.Image) {
	screen.Fill(theme.bg)

	b.drainArt()

	b.mu.RLock()
	defer b.mu.RUnlock()

	w := screen.Bounds().Dx()
	h := screen.Bounds().Dy()

	if b.picking != nil {
		b.drawVersionPicker(screen, w, h)
		return
	}

	// Bottom status line or key hints.
	if b.status != "" {
		s := b.status
		if tw := textWidth(s, textSmall, weightRegular); tw > float64(w-32) {
			r := []rune(s)
			s = string(r[:max(1, len(r)*int(w-32)/int(tw))])
		}
		drawText(screen, s, 16, float64(h-26), TextOptions{Size: textSmall, Color: theme.textMuted})
	} else {
		drawKeyHints(screen, 16, h-32, []KeyHint{
			{"A", "Launch"},
			{"MENU", "Settings"},
		}, false)
	}

	if len(b.games) == 0 {
		titleSize := textTitle + 6
		subtitleSize := textBody
		messageHeight := textHeight("No games found", titleSize, weightSemiBold) +
			8 + textHeight("Add games to roms/<system> to get started", subtitleSize, weightRegular)
		y := float64((h - int(messageHeight)) / 2)
		drawText(screen, "No games found", float64(w/2), y,
			TextOptions{Size: titleSize, Weight: weightSemiBold, Color: theme.text, Align: alignCenter})
		drawText(screen, "Add games to roms/<system> to get started", float64(w/2),
			y+textHeight("No games found", titleSize, weightSemiBold)+8,
			TextOptions{Size: subtitleSize, Color: theme.textMuted, Align: alignCenter})
		return
	}

	if b.hdmi {
		b.drawGrid(screen, w, h)
	} else {
		b.drawCarousel(screen, w, h)
	}
	if b.prompt != nil {
		b.drawPrompt(screen)
	}
}

// TV grid geometry: larger cards make better use of the screen than the
// previous four-by-four layout.
const (
	gridColumns = 3
	gridRows    = 3
)

// drawGrid renders the HDMI launcher page: a 3×3 card grid with the focused
// card ringed in the accent color. The cursor selects the page implicitly.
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
		slot := b.ensureArt(g, near)
		opts := ThumbnailOptions{
			Scrim:     true,
			Title:     g.Title,
			Focused:   i == b.cursor,
			Fit:       fitCover,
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
			b.ensureArt(b.games[i], near)
		}
	}
}

// slideDuration is the carousel glide time between cursor positions.
const slideDuration = 150 * time.Millisecond

// drawCarousel renders the flat horizontal carousel (mockup 01): a full-bleed
// center card with the adjacent library peeking from the screen edges, each
// card showing its scraped art under a scrim and title.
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
		slot := b.ensureArt(g, near)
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
				opts.Fit = fitCover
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
		b.ensureArt(b.games[i], near)
	}
	if i := b.cursor - 2; i >= 0 {
		b.ensureArt(b.games[i], near)
	}
}

// drawVersionPicker renders the multi-ROM chooser as a modal list with a
// game-thumbnail header (mockup 05).
func (b *Browser) drawVersionPicker(screen *ebiten.Image, w, h int) {
	const (
		panelW = 420
		rowH   = 44
	)
	rows := len(b.picking.Versions)
	_, maxRows := scrollWindow(0, h-200, rowH)
	visible := min(rows, maxRows)
	start, _ := scrollWindow(b.verCur, visible*rowH, rowH)

	panelH := 84 + visible*rowH + 12
	x := (w - panelW) / 2
	y := (h - panelH) / 2
	drawModal(screen, image.Rect(x, y, x+panelW, y+panelH))

	// Header: game thumbnail beside the title and version count.
	slot := b.ensureArt(*b.picking, nil)
	thumb := image.Rect(x+20, y+16, x+72, y+68)
	opts := ThumbnailOptions{Filter: ebiten.FilterLinear}
	if slot.state == artReady && slot.img != nil {
		opts.Image = slot.img
	} else {
		opts.Emblem = true
	}
	drawThumbnail(screen, thumb, opts)
	drawText(screen, b.picking.Title, float64(x+88), float64(y+18),
		TextOptions{Size: textTitle, Weight: weightSemiBold})
	drawText(screen, fmt.Sprintf("%d versions available", rows), float64(x+88), float64(y+22+int(textHeight("Ay", textTitle, weightSemiBold))),
		TextOptions{Size: textSmall, Color: theme.textMuted})
	drawSurface(screen, image.Rect(x+20, y+76, x+panelW-20, y+77), SurfaceOptions{Radius: 0, Fill: theme.border})

	ry := y + 84
	for i := start; i < rows && i-start < visible; i++ {
		drawRow(screen, image.Rect(x+16, ry, x+panelW-16, ry+rowH-8), RowOptions{
			Label:    b.picking.Versions[i].Label,
			Filled:   true,
			Selected: i == b.verCur,
		})
		ry += rowH
	}

	drawKeyHints(screen, 16, h-32, []KeyHint{
		{"A", "Launch & Save"},
		{"B", "Back"},
	}, false)
}

// ensureArt returns the artwork slot for a game, queueing a decode job the
// first time it is seen. near holds the keys that must survive eviction; the
// caller passes it while already holding b.mu for reading.
func (b *Browser) ensureArt(g GameEntry, near map[string]bool) *artSlot {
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
	}
	if b.library.Record(g.RomsDir(), g.System, g.Title).ScrapeStatus == ScrapeStatusUnmatched {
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

// evictArtLocked trims the art cache down to the games near the cursor. Must
// be called with artMu held.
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

// drainArt consumes finished decode jobs on the main goroutine, uploading
// decoded images as Ebiten textures.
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
			}
			b.artMu.Unlock()
		default:
			return
		}
	}
}

// artLoop decodes artwork files off the main goroutine.
func (b *Browser) artLoop() {
	for {
		select {
		case <-b.stopCh:
			return
		case job := <-b.artJobs:
			bg := decodeFirstImage(job.bgPaths)
			if bg == nil {
				bg = decodeFirstNonBlackImage(job.fallbackPaths)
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

func (b *Browser) invalidateRootArt(root string) {
	prefix := filepath.Clean(root) + "\x00"
	b.artMu.Lock()
	for key := range b.art {
		if strings.HasPrefix(key, prefix) {
			delete(b.art, key)
		}
	}
	b.artMu.Unlock()
}

// InvalidateArt drops the cached artwork for a game so the next Draw reloads
// it from disk. Called by the scraper when new art has landed. A title can
// exist on both cards, so every matching entry is dropped.
func (b *Browser) InvalidateArt(system, title string) {
	suffix := "\x00" + system + "\x00" + title
	b.artMu.Lock()
	for k := range b.art {
		if strings.HasSuffix(k, suffix) {
			delete(b.art, k)
		}
	}
	b.artMu.Unlock()
}

// artKey identifies a game in the artwork cache, per card.
func artKey(g GameEntry) string {
	return g.Root + "\x00" + g.System + "\x00" + g.Title
}
