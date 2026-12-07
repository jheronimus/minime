package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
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

func TestCompareSettingsReplica(t *testing.T) {
	boot := t.TempDir()
	data := t.TempDir()
	sys := Card{Root: boot}
	dc := Card{Root: data, Data: true}
	bootSettings := filepath.Join(boot, ".minime", "config", "settings.json")
	dataSettings := filepath.Join(data, ".minime", "config", "settings.json")

	if _, ok := compareSettings(sys, dc); ok {
		t.Fatalf("an empty data card must not offer settings")
	}

	// A card from another system also carries a .minime/config; without the
	// replica marker it must be left alone.
	backdate := time.Now().Add(-72 * time.Hour)
	mustWriteFile(t, dataSettings, "{\"wifi_enabled\":false}\n")
	if err := os.Chtimes(dataSettings, backdate, backdate); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	if isReplica(dc) {
		t.Fatalf("a foreign config must not look like this device's replica")
	}

	if err := writeMarker(dc, replicaMarker); err != nil {
		t.Fatalf("writeMarker replica: %v", err)
	}
	mustWriteFile(t, bootSettings, "{}\n")

	// A freshly flashed boot card has no .synced marker, so the replica is
	// offered even though its own defaults were just written.
	d, ok := compareSettings(sys, dc)
	if !ok || !d.pull || !d.fresh {
		t.Fatalf("fresh boot card = %+v (ok=%v), want a pull offer", d, ok)
	}

	if err := writeMarker(sys, configSyncedMarker); err != nil {
		t.Fatalf("writeMarker synced: %v", err)
	}
	d, ok = compareSettings(sys, dc)
	if !ok || d.pull {
		t.Fatalf("replica older than this card = %+v (ok=%v), want a push", d, ok)
	}

	// A replica newer than this card is offered again.
	mustWriteFile(t, dataSettings, "{\"wifi_enabled\":false}\n")
	hourAgo := time.Now().Add(-time.Hour)
	entries, err := os.ReadDir(filepath.Dir(bootSettings))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		p := filepath.Join(filepath.Dir(bootSettings), e.Name())
		if err := os.Chtimes(p, hourAgo, hourAgo); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
	}
	d, ok = compareSettings(sys, dc)
	if !ok || !d.pull {
		t.Fatalf("newer replica = %+v (ok=%v), want a pull offer", d, ok)
	}
}
