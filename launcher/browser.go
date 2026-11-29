package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"

	// Register the artwork formats for image.Decode.
	_ "image/jpeg"
	_ "image/png"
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
	"github.com/hajimehoshi/ebiten/v2/ebitenutil"
	"github.com/hajimehoshi/ebiten/v2/vector"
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

// systemNames holds the display name of every supported system.
var systemNames = map[string]string{
	"32x":    "Sega 32X",
	"arcade": "Arcade",
	"dc":     "Dreamcast",
	"fc":     "Famicom",
	"gb":     "Game Boy",
	"gba":    "Game Boy Advance",
	"gbc":    "Game Boy Color",
	"gg":     "Game Gear",
	"lynx":   "Atari Lynx",
	"md":     "Mega Drive",
	"mdcd":   "Mega CD",
	"n64":    "Nintendo 64",
	"nds":    "Nintendo DS",
	"ngp":    "Neo Geo Pocket",
	"pce":    "PC Engine",
	"pcecd":  "PC Engine CD",
	"psp":    "PSP",
	"psx":    "PlayStation",
	"sfc":    "Super Nintendo",
	"sgfx":   "SuperGrafx",
	"sms":    "Master System",
	"ss":     "Saturn",
	"ws":     "WonderSwan",
}

// GameVersion represents a single ROM/playlist file for a game.
type GameVersion struct {
	Label   string // Display label (filename without extension)
	Path    string // Full path relative to working dir
	RelPath string // Path relative to roms/<system>
}

// GameEntry represents a collapsed game in the browser list.
type GameEntry struct {
	Title    string
	System   string
	Versions []GameVersion
}

// LaunchRequest is emitted when the user selects a game to run.
type LaunchRequest struct {
	CorePath string
	ROMPath  string
}

// EnsureDirs creates roms/<system>, bios, and saves directories if missing.
func EnsureDirs(root string) error {
	for _, sys := range Systems {
		if err := os.MkdirAll(filepath.Join(root, "roms", sys), 0755); err != nil {
			return fmt.Errorf("create roms/%s: %w", sys, err)
		}
	}
	for _, dir := range []string{"bios", "saves"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	return nil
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
	candidates := []string{
		filepath.Join(".cache", "cores", name),
		filepath.Join("/usr/lib/libretro", name),
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("core not found: %s", name)
}

// ScanROMs walks roms/<system> folders, hides playlist-referenced images and
// dot-prefixed entries, collapses multi-disc/multi-version files, and sorts alphabetically.
func ScanROMs(romsDir string) ([]GameEntry, error) {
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

func versionsFilePath(romsDir, system string) string {
	return filepath.Join(romsDir, system, ".info", "versions.json")
}

// LoadVersions reads the saved version map (title -> relPath) for a system.
func LoadVersions(romsDir, system string) map[string]string {
	data, err := os.ReadFile(versionsFilePath(romsDir, system))
	if err != nil {
		return map[string]string{}
	}
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil || m == nil {
		return map[string]string{}
	}
	return m
}

// SaveVersion persists the chosen version for a game in roms/<system>/.info/versions.json.
func SaveVersion(romsDir, system, title, relPath string) error {
	infoDir := filepath.Join(romsDir, system, ".info")
	if err := os.MkdirAll(infoDir, 0755); err != nil {
		return fmt.Errorf("create .info dir: %w", err)
	}
	m := LoadVersions(romsDir, system)
	m[title] = relPath
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal versions: %w", err)
	}
	return os.WriteFile(versionsFilePath(romsDir, system), data, 0644)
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
	img   *ebiten.Image
}

type artJob struct {
	key   string
	paths []string
}

type artResult struct {
	key string
	img image.Image
}

// Browser manages the ROM list, version picker, and fsnotify filewatch.
type Browser struct {
	romsDir string
	input   *InputService

	mu      sync.RWMutex
	games   []GameEntry
	cursor  int
	status  string
	picking *GameEntry
	verCur  int

	prevMask    uint32
	repeatDir   uint32
	repeatStart time.Time
	repeatLast  time.Time

	// Grid artwork cache, keyed by artKey(game). Slots are decoded off-thread
	// and uploaded on the main goroutine during Draw.
	scraper  *Scraper
	artMu    sync.Mutex
	art      map[string]*artSlot
	artJobs  chan artJob
	artReady chan artResult

	watcher *fsnotify.Watcher
	stopCh  chan struct{}
	wg      sync.WaitGroup
}

// NewBrowser scans romsDir and starts watching for filesystem changes.
// Watch setup failures are tolerated: the list just won't refresh live.
func NewBrowser(romsDir string, input *InputService) *Browser {
	b := &Browser{
		romsDir:  romsDir,
		input:    input,
		art:      make(map[string]*artSlot),
		artJobs:  make(chan artJob, 8),
		artReady: make(chan artResult, 8),
		stopCh:   make(chan struct{}),
	}
	b.rescan()

	if w, err := fsnotify.NewWatcher(); err == nil {
		b.watcher = w
		b.addWatchTree(romsDir)
		b.wg.Go(b.watchLoop)
	}
	b.wg.Go(b.artLoop)

	return b
}

// SetScraper attaches the background art scraper and enqueues the current
// library. Rescans made before this call skip scraping.
func (b *Browser) SetScraper(s *Scraper) {
	b.mu.Lock()
	b.scraper = s
	games := slices.Clone(b.games)
	b.mu.Unlock()
	if s != nil {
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

func (b *Browser) rescan() {
	games, err := ScanROMs(b.romsDir)
	b.mu.Lock()
	if err != nil {
		b.status = err.Error()
		b.mu.Unlock()
		return
	}
	b.games = games
	b.cursor = min(b.cursor, max(0, len(b.games)-1))
	scraper := b.scraper
	b.mu.Unlock()

	if scraper != nil {
		scraper.Enqueue(games)
	}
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
	pressed := b.pollButtons(mask)

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.picking != nil {
		if pressed&(1<<DeviceIDJoypadUp) != 0 && b.verCur > 0 {
			b.verCur--
		}
		if pressed&(1<<DeviceIDJoypadDown) != 0 && b.verCur < len(b.picking.Versions)-1 {
			b.verCur++
		}
		if pressed&(1<<DeviceIDJoypadB) != 0 {
			b.picking = nil
			return nil
		}
		if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 {
			v := b.picking.Versions[b.verCur]
			sys := b.picking.System
			title := b.picking.Title
			b.picking = nil
			_ = SaveVersion(b.romsDir, sys, title, v.RelPath)
			return b.buildLaunch(sys, v.Path)
		}
		return nil
	}

	if len(b.games) == 0 {
		return nil
	}
	if pressed&(1<<DeviceIDJoypadLeft) != 0 && b.cursor > 0 {
		b.cursor--
		b.status = ""
	}
	if pressed&(1<<DeviceIDJoypadRight) != 0 && b.cursor < len(b.games)-1 {
		b.cursor++
		b.status = ""
	}

	g := b.games[b.cursor]
	if pressed&(1<<DeviceIDJoypadSelect) != 0 && len(g.Versions) > 1 {
		b.openPicker(g)
		return nil
	}

	if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 {
		if len(g.Versions) == 1 {
			return b.buildLaunch(g.System, g.Versions[0].Path)
		}
		saved := LoadVersions(b.romsDir, g.System)[g.Title]
		if saved != "" {
			for _, v := range g.Versions {
				if v.RelPath == saved {
					return b.buildLaunch(g.System, v.Path)
				}
			}
		}
		b.openPicker(g)
	}

	return nil
}

// pollButtons edge-detects button presses and auto-repeats held horizontal
// directions (250ms delay, 60ms rate) for fast scrolling through the grid.
func (b *Browser) pollButtons(mask uint32) (pressed uint32) {
	justPressed := mask & ^b.prevMask
	b.prevMask = mask
	pressed = justPressed

	now := time.Now()
	var dir uint32
	for _, btn := range []uint32{DeviceIDJoypadLeft, DeviceIDJoypadRight} {
		if mask&(1<<btn) != 0 {
			dir = 1 << btn
			break
		}
	}
	if dir == 0 {
		b.repeatDir = 0
		return pressed
	}
	if dir != b.repeatDir {
		b.repeatDir = dir
		b.repeatStart = now
		b.repeatLast = now
		return pressed
	}
	if now.Sub(b.repeatStart) >= 250*time.Millisecond && now.Sub(b.repeatLast) >= 60*time.Millisecond {
		b.repeatLast = now
		pressed |= dir
	}
	return pressed
}

func (b *Browser) openPicker(g GameEntry) {
	b.picking = &g // g is a value parameter, safe to retain
	b.verCur = 0
	saved := LoadVersions(b.romsDir, g.System)[g.Title]
	for i, v := range g.Versions {
		if v.RelPath == saved {
			b.verCur = i
			break
		}
	}
}

func (b *Browser) buildLaunch(system, romPath string) *LaunchRequest {
	corePath, err := ResolveCorePath(system)
	if err != nil {
		b.status = err.Error()
		return nil
	}
	b.status = ""
	return &LaunchRequest{
		CorePath: corePath,
		ROMPath:  romPath,
	}
}

// Draw renders the full-screen game carousel or the version picker.
func (b *Browser) Draw(screen *ebiten.Image) {
	screen.Fill(color.RGBA{18, 18, 22, 255})

	b.drainArt()

	b.mu.RLock()
	defer b.mu.RUnlock()

	w := screen.Bounds().Dx()
	h := screen.Bounds().Dy()

	if b.picking != nil {
		const lineH = 16
		maxRows := max(1, (h-48)/lineH)
		ebitenutil.DebugPrintAt(screen, fmt.Sprintf("Select version: %s (%s)", b.picking.Title, b.picking.System), 16, 12)
		start := max(0, b.verCur-maxRows+1)
		for i := start; i < len(b.picking.Versions) && i-start < maxRows; i++ {
			prefix := "  "
			if i == b.verCur {
				prefix = "> "
			}
			ebitenutil.DebugPrintAt(screen, prefix+b.picking.Versions[i].Label, 16, 36+(i-start)*lineH)
		}
		ebitenutil.DebugPrintAt(screen, "A: Launch & Save   B: Back", 16, h-20)
		return
	}

	if b.status != "" {
		const maxCols = 72
		if len(b.status) > maxCols {
			ebitenutil.DebugPrintAt(screen, b.status[:maxCols], 16, h-32)
			ebitenutil.DebugPrintAt(screen, b.status[maxCols:], 16, h-16)
		} else {
			ebitenutil.DebugPrintAt(screen, b.status, 16, h-20)
		}
	} else {
		ebitenutil.DebugPrintAt(screen, "< >: Browse   A: Launch   Select: Pick version", 16, h-20)
	}

	if len(b.games) == 0 {
		ebitenutil.DebugPrintAt(screen, "No ROMs found in roms/<system>/", 16, 36)
		return
	}

	g := b.games[b.cursor]
	near := make(map[string]bool, 8)
	for i := b.cursor - 2; i <= b.cursor+2; i++ {
		if i >= 0 && i < len(b.games) {
			near[artKey(b.games[i])] = true
		}
	}
	if i := b.cursor + 1; i < len(b.games) {
		b.ensureArt(b.games[i], near)
	}
	if i := b.cursor - 1; i >= 0 {
		b.ensureArt(b.games[i], near)
	}

	// Header: system display name over game title (top-left).
	name := g.System
	if n, ok := systemNames[g.System]; ok {
		name = n
	}
	ebitenutil.DebugPrintAt(screen, name, 16, 10)
	ebitenutil.DebugPrintAt(screen, g.Title, 16, 24)

	// Art tile: aspect-fit into the area between header and footer.
	const (
		marginX = 12
		topPad  = 44
		botPad  = 40
	)
	slot := b.ensureArt(g, near)
	if slot.state == artReady && slot.img != nil {
		sb := slot.img.Bounds()
		availW := w - marginX*2
		availH := h - topPad - botPad
		scale := min(float64(availW)/float64(sb.Dx()), float64(availH)/float64(sb.Dy()))

		opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
		opts.GeoM.Scale(scale, scale)
		opts.GeoM.Translate(float64(marginX+(availW-int(float64(sb.Dx())*scale))/2), float64(topPad+(availH-int(float64(sb.Dy())*scale))/2))
		screen.DrawImage(slot.img, opts)

		tileW := int(float64(sb.Dx()) * scale)
		tileH := int(float64(sb.Dy()) * scale)
		tileX := marginX + (availW-tileW)/2
		tileY := topPad + (availH-tileH)/2
		vector.StrokeRect(screen, float32(tileX), float32(tileY), float32(tileW), float32(tileH), 2, colAccent, false)
	} else {
		ebitenutil.DebugPrintAt(screen, g.Title, (w-len(g.Title)*6)/2, topPad+(h-topPad-botPad)/2)
	}
}

// ensureArt returns the artwork slot for a game, queueing a decode job the
// first time it is seen. near holds the keys that must survive eviction; the
// caller passes it while already holding b.mu for reading.
func (b *Browser) ensureArt(g GameEntry, near map[string]bool) *artSlot {
	key := artKey(g)
	b.artMu.Lock()
	slot := b.art[key]
	if slot == nil {
		slot = &artSlot{}
		b.art[key] = slot
		b.evictArtLocked(near)
		b.artMu.Unlock()

		select {
		case b.artJobs <- artJob{key: key, paths: ssArtPaths(b.romsDir, g.System, g.Title)}:
			slot.state = artLoading
		default:
		}
		return slot
	}
	b.artMu.Unlock()
	return slot
}

// evictArtLocked trims the art cache down to the games near the cursor. Must
// be called with artMu held.
func (b *Browser) evictArtLocked(near map[string]bool) {
	if len(b.art) <= 8 {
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
				if res.img != nil {
					slot.img = ebiten.NewImageFromImage(res.img)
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
			img := decodeArtFile(job.paths)
			select {
			case b.artReady <- artResult{key: job.key, img: img}:
			case <-b.stopCh:
				return
			}
		}
	}
}

// decodeArtFile loads the first candidate image that exists and decodes,
// returning nil when none does.
func decodeArtFile(paths []string) image.Image {
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		img, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			continue
		}
		return img
	}
	return nil
}

// InvalidateArt drops the cached artwork for a game so the next Draw reloads
// it from disk. Called by the scraper when new art has landed.
func (b *Browser) InvalidateArt(system, title string) {
	b.artMu.Lock()
	delete(b.art, system+"\x00"+title)
	b.artMu.Unlock()
}

// artKey identifies a game in the artwork cache.
func artKey(g GameEntry) string {
	return g.System + "\x00" + g.Title
}
