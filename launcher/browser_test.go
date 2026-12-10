package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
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

	b := NewBrowser(roms, nil)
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

// TestBrowserSeedInputAfterSession covers the regression where quitting a game
// reopened the resume prompt: the A held while confirming Quit Game registered
// as a fresh press in the browser, and its release launched the game again.
func TestBrowserSeedInputAfterSession(t *testing.T) {
	root := t.TempDir()
	roms := filepath.Join(root, "roms", "gba")
	mustWriteFile(t, filepath.Join(roms, "Sonic (USA).gba"), "")

	// buildLaunch needs an installed core for the system.
	core := t.TempDir()
	oldCoreDir := coreDir
	coreDir = core
	t.Cleanup(func() { coreDir = oldCoreDir })
	coreExt := ".so"
	if runtime.GOOS == "darwin" {
		coreExt = ".dylib"
	}
	mustWriteFile(t, filepath.Join(core, "mgba_libretro"+coreExt), "")

	games, err := ScanROMs(filepath.Join(root, "roms"))
	if err != nil || len(games) != 1 {
		t.Fatalf("ScanROMs: %v %+v", err, games)
	}

	input := NewInputService(nil)
	defer func() { _ = input.Close() }()
	pad := &inputNode{path: "/dev/input/event9", scheme: SchemeAnbernic, stop: make(chan struct{})}
	input.mu.Lock()
	input.nodes[pad.path] = pad
	input.mu.Unlock()

	b := &Browser{roots: []string{root}, input: input, dispatch: make(chan func(), 16)}
	b.games = games

	// A tap launches: press, then release.
	if req := b.update(1 << DeviceIDJoypadA); req != nil {
		t.Fatalf("press must not launch before release, got %+v", req)
	}
	if req := b.update(0); req == nil {
		t.Fatal("tap did not launch")
	}

	// The session hands control back while A is still held from quitting.
	pad.mask.Store(1 << DeviceIDJoypadA)
	b.SeedInput()
	if req := b.update(1 << DeviceIDJoypadA); req != nil {
		t.Fatalf("A held through the handoff must not launch, got %+v", req)
	}
	if req := b.update(0); req != nil {
		t.Fatalf("A release after the handoff must not launch, got %+v", req)
	}
}
