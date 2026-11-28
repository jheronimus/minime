package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"image/color"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/ebitenutil"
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
		sort.Slice(entry.Versions, func(i, j int) bool {
			return strings.ToLower(entry.Versions[i].Label) < strings.ToLower(entry.Versions[j].Label)
		})
		entries = append(entries, *entry)
	}

	sort.Slice(entries, func(i, j int) bool {
		ti := strings.ToLower(entries[i].Title)
		tj := strings.ToLower(entries[j].Title)
		if ti != tj {
			return ti < tj
		}
		return entries[i].System < entries[j].System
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

	prevMask uint32
	watcher  *fsnotify.Watcher
	stopCh   chan struct{}
	wg       sync.WaitGroup
}

// NewBrowser scans romsDir and starts watching for filesystem changes.
func NewBrowser(romsDir string, input *InputService) (*Browser, error) {
	b := &Browser{
		romsDir: romsDir,
		input:   input,
		stopCh:  make(chan struct{}),
	}
	b.rescan()

	w, err := fsnotify.NewWatcher()
	if err == nil {
		b.watcher = w
		b.addWatchTree(romsDir)
		b.wg.Go(b.watchLoop)
	}

	return b, nil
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
	var timerC <-chan time.Time

	for {
		select {
		case <-b.stopCh:
			if timer != nil {
				timer.Stop()
			}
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
			if ev.Has(fsnotify.Create) || ev.Has(fsnotify.Write) || ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
				if timer == nil {
					timer = time.NewTimer(300 * time.Millisecond)
					timerC = timer.C
				} else {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(300 * time.Millisecond)
				}
			}
		case err, ok := <-b.watcher.Errors:
			if !ok {
				return
			}
			_ = err
		case <-timerC:
			timer = nil
			timerC = nil
			b.rescan()
		}
	}
}

func (b *Browser) rescan() {
	games, err := ScanROMs(b.romsDir)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		b.status = err.Error()
		return
	}
	b.games = games
	if b.cursor >= len(b.games) && len(b.games) > 0 {
		b.cursor = len(b.games) - 1
	} else if len(b.games) == 0 {
		b.cursor = 0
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
	pressed := mask &^ b.prevMask
	b.prevMask = mask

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
	if pressed&(1<<DeviceIDJoypadUp) != 0 && b.cursor > 0 {
		b.cursor--
		b.status = ""
	}
	if pressed&(1<<DeviceIDJoypadDown) != 0 && b.cursor < len(b.games)-1 {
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

func (b *Browser) openPicker(g GameEntry) {
	copyEntry := g
	b.picking = &copyEntry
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

// Draw renders the simple text game list or version picker.
func (b *Browser) Draw(screen *ebiten.Image) {
	screen.Fill(color.RGBA{18, 18, 22, 255})

	b.mu.RLock()
	defer b.mu.RUnlock()

	const lineH = 16
	_, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	maxRows := (h - 48) / lineH
	if maxRows < 1 {
		maxRows = 1
	}

	if b.picking != nil {
		ebitenutil.DebugPrintAt(screen, fmt.Sprintf("Select version: %s (%s)", b.picking.Title, b.picking.System), 16, 12)
		start := 0
		if b.verCur >= maxRows {
			start = b.verCur - maxRows + 1
		}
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

	ebitenutil.DebugPrintAt(screen, fmt.Sprintf("Minime (%d games)", len(b.games)), 16, 12)
	if len(b.games) == 0 {
		ebitenutil.DebugPrintAt(screen, "No ROMs found in roms/<system>/", 16, 36)
	} else {
		start := 0
		if b.cursor >= maxRows {
			start = b.cursor - maxRows + 1
		}
		for i := start; i < len(b.games) && i-start < maxRows; i++ {
			g := b.games[i]
			prefix := "  "
			if i == b.cursor {
				prefix = "> "
			}
			suffix := fmt.Sprintf(" [%s]", g.System)
			if len(g.Versions) > 1 {
				suffix += fmt.Sprintf(" (%d)", len(g.Versions))
			}
			ebitenutil.DebugPrintAt(screen, prefix+g.Title+suffix, 16, 36+(i-start)*lineH)
		}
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
		ebitenutil.DebugPrintAt(screen, "A: Launch   Select: Pick version", 16, h-20)
	}
}
