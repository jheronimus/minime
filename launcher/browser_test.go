package main

import (
	"os"
	"path/filepath"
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

	b := NewBrowser(roms)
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

	b := NewBrowser(filepath.Join(root, "roms"))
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
