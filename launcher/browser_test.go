package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
)

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestEnsureDirs(t *testing.T) {
	root := t.TempDir()
	if err := CheckDirs(root); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	for _, sys := range Systems {
		info, err := os.Stat(filepath.Join(root, "roms", sys))
		if err != nil || !info.IsDir() {
			t.Fatalf("expected roms/%s dir, got err=%v", sys, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "roms", "ds")); !os.IsNotExist(err) {
		t.Fatalf("unexpected roms/ds dir")
	}
	for _, dir := range []string{"bios", "saves"} {
		info, err := os.Stat(filepath.Join(root, dir))
		if err != nil || !info.IsDir() {
			t.Fatalf("expected %s dir, got err=%v", dir, err)
		}
	}
}

func TestScanROMsCollapsingAndSorting(t *testing.T) {
	root := t.TempDir()
	roms := filepath.Join(root, "roms")

	// Multi-version on same system (including nested folder).
	mustWriteFile(t, filepath.Join(roms, "gb", "Zelda (USA).gb"), "")
	mustWriteFile(t, filepath.Join(roms, "gb", "hacks", "Zelda (DX Hack).gb"), "")
	// Same title on different system stays separate.
	mustWriteFile(t, filepath.Join(roms, "gbc", "Zelda (USA).gbc"), "")

	// Hidden folders and files must be skipped.
	mustWriteFile(t, filepath.Join(roms, "gb", ".hidden", "Secret.gb"), "")
	mustWriteFile(t, filepath.Join(roms, "gb", "._AppleDouble.gb"), "")

	// Multi-disc with .cue + .bin tracks: .bin hidden, Disc 1 & Disc 2 collapsed to 1 version.
	mustWriteFile(t, filepath.Join(roms, "psx", "Alundra (USA) (Disc 1).cue"), "FILE \"Alundra (USA) (Disc 1).bin\" BINARY\n")
	mustWriteFile(t, filepath.Join(roms, "psx", "Alundra (USA) (Disc 1).bin"), "")
	mustWriteFile(t, filepath.Join(roms, "psx", "Alundra (USA) (Disc 2).cue"), "FILE \"Alundra (USA) (Disc 2).bin\" BINARY\n")
	mustWriteFile(t, filepath.Join(roms, "psx", "Alundra (USA) (Disc 2).bin"), "")

	// .m3u playlist hiding .chd files.
	mustWriteFile(t, filepath.Join(roms, "psx", "Metal Gear (USA).m3u"), "Metal Gear (USA) (Disc 1).chd\nMetal Gear (USA) (Disc 2).chd\n")
	mustWriteFile(t, filepath.Join(roms, "psx", "Metal Gear (USA) (Disc 1).chd"), "")
	mustWriteFile(t, filepath.Join(roms, "psx", "Metal Gear (USA) (Disc 2).chd"), "")

	games, err := ScanROMs(roms)
	if err != nil {
		t.Fatalf("ScanROMs: %v", err)
	}

	if len(games) != 4 {
		t.Fatalf("expected 4 games, got %d: %+v", len(games), games)
	}

	// Sorted alphabetically, unsorted by system: Alundra (psx), Metal Gear (psx), Zelda (gb), Zelda (gbc).
	wantOrder := []struct {
		title    string
		system   string
		versions int
	}{
		{"Alundra", "psx", 1},
		{"Metal Gear", "psx", 1},
		{"Zelda", "gb", 2},
		{"Zelda", "gbc", 1},
	}
	for i, want := range wantOrder {
		g := games[i]
		if g.Title != want.title || g.System != want.system || len(g.Versions) != want.versions {
			t.Errorf("game[%d] = %+v, want %+v", i, g, want)
		}
	}
	if filepath.Base(games[1].Versions[0].Path) != "Metal Gear (USA).m3u" {
		t.Errorf("expected .m3u for Metal Gear, got %s", games[1].Versions[0].Path)
	}
}

func TestBrowserFileWatch(t *testing.T) {
	root := t.TempDir()
	if err := CheckDirs(root); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	roms := filepath.Join(root, "roms")

	b := NewBrowser(BrowserConfig{Root: roms})
	defer func() {
		_ = b.Close()
	}()

	mustWriteFile(t, filepath.Join(roms, "gb", "Tetris (World).gb"), "")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.RLock()
		count := len(b.games)
		b.mu.RUnlock()
		if count == 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for fsnotify rescan")
}

// TestBrowserFocusesLastGame covers the boot focus contract: the cursor lands
// on the persisted last-played game, and a game that only appears later (the
// data card mounts after the first scan) still takes focus.
func TestBrowserFocusesLastGame(t *testing.T) {
	root := t.TempDir()
	roms := filepath.Join(root, "roms")
	cardRoot := filepath.Dir(roms)
	mustWriteFile(t, filepath.Join(roms, "gb", "Alpha.gb"), "")
	mustWriteFile(t, filepath.Join(roms, "gb", "Beta.gb"), "")

	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	setLast := func(g *LastGame) {
		_ = settings.Update(func(s *Settings) { s.LastGame = g })
	}
	b := NewBrowser(BrowserConfig{Root: roms})
	defer func() { _ = b.Close() }()
	focusedTitle := func() string {
		b.mu.RLock()
		defer b.mu.RUnlock()
		return b.games[b.shelf.sel].Title
	}

	setLast(&LastGame{Root: cardRoot, System: "gb", Title: "Beta"})
	b.SetSettings(settings)
	if got := focusedTitle(); got != "Beta" {
		t.Fatalf("boot focus = %q, want Beta", got)
	}

	// A last game missing from the scan leaves the cursor where it is until the game appears.
	setLast(&LastGame{Root: cardRoot, System: "sfc", Title: "Gamma"})
	b.SetSettings(settings)
	if got := focusedTitle(); got != "Beta" {
		t.Fatalf("focus before Gamma appears = %q, want Beta", got)
	}
	mustWriteFile(t, filepath.Join(roms, "sfc", "Gamma.sfc"), "")
	b.lib.rescan()
	if got := focusedTitle(); got != "Gamma" {
		t.Fatalf("late focus = %q, want Gamma", got)
	}
}

// TestBrowserDrawRepaintsStaleCanvas pins the handoff after a game exits: the
// app invalidates the browser and presents a frame whose screen still holds
// the last game frame, so a stale canvas must be redrawn and blitted even when
// the frame itself is not worth presenting. Only a current canvas may idle.
func TestBrowserDrawRepaintsStaleCanvas(t *testing.T) {
	b := &Browser{shelf: MenuList{kind: ListCarousel}}
	dst := ebiten.NewImage(640, 480)

	b.invalidate()
	if !b.Draw(dst, false) {
		t.Fatal("a stale canvas must be redrawn and blitted even without a present")
	}
	if b.canvasVer != b.version.Load() {
		t.Fatalf("canvas still stale after Draw: canvasVer=%d version=%d", b.canvasVer, b.version.Load())
	}

	// With the canvas current and nothing to present, the browser writes
	// nothing so Ebiten can skip the buffer swap.
	if b.Draw(dst, false) {
		t.Fatal("a current canvas should idle when the frame is not presented")
	}
}

// TestBrowserUpdatePressedInput covers the pressed-mask contract: the browser
// consumes this frame's edge-detected buttons from the app's input arbiter —
// each call's mask is already a press, so two A polls launch twice.
func TestBrowserUpdatePressedInput(t *testing.T) {
	root := t.TempDir()
	roms := filepath.Join(root, "roms", "gba")
	mustWriteFile(t, filepath.Join(roms, "Sonic (USA).gba"), "")

	core := t.TempDir()
	oldCoreDir := coreDir
	coreDir = core
	t.Cleanup(func() { coreDir = oldCoreDir })
	mustWriteFile(t, filepath.Join(core, "mgba_libretro.so"), "")

	b := NewBrowser(BrowserConfig{Root: filepath.Join(root, "roms")})
	b.refreshGames()
	if len(b.games) != 1 {
		t.Fatalf("games = %+v", b.games)
	}

	for i := range 2 {
		if req := b.update(1 << DeviceIDJoypadA); req == nil {
			t.Fatalf("poll %d: A did not launch", i)
		}
	}
}
