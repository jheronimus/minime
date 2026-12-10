package main

import (
	"path/filepath"
	"testing"
)

func TestNewCardManagerUsesInitramfsDataCardMountpoint(t *testing.T) {
	manager := NewCardManager(t.TempDir())
	if manager.root != "/mnt/sdcard2" {
		t.Fatalf("data card root = %q, want /mnt/sdcard2", manager.root)
	}
}

// TestScanROMsTwoCards covers the two-card library: each card is scanned on its
// own, so a game that exists on both cards stays two entries, and every entry
// knows the card its saves and art belong to.
func TestScanROMsTwoCards(t *testing.T) {
	boot := t.TempDir()
	data := t.TempDir()
	mustWriteFile(t, filepath.Join(boot, "roms", "gb", "Zelda (USA).gb"), "")
	mustWriteFile(t, filepath.Join(data, "roms", "gb", "Zelda (USA).gb"), "")
	mustWriteFile(t, filepath.Join(data, "roms", "sfc", "Mario (USA).sfc"), "")

	games, err := ScanROMs(filepath.Join(boot, "roms"), filepath.Join(data, "roms"))
	if err != nil {
		t.Fatalf("ScanROMs: %v", err)
	}
	if len(games) != 3 {
		t.Fatalf("expected 3 entries (duplicates are not collapsed), got %d: %+v", len(games), games)
	}

	perCard := make(map[string]int)
	for _, g := range games {
		if g.Root != boot && g.Root != data {
			t.Fatalf("entry %q has root %q, want one of the scanned cards", g.Title, g.Root)
		}
		if want := filepath.Join(g.Root, "saves"); g.SaveDir() != want {
			t.Fatalf("entry %q save dir = %q, want %q", g.Title, g.SaveDir(), want)
		}
		perCard[g.Root]++
	}
	if perCard[boot] != 1 || perCard[data] != 2 {
		t.Fatalf("per-card counts = %v, want %d:1 and %d:2", perCard, 1, 2)
	}
}
