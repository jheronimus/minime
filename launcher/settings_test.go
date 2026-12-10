package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSettingsSnapshotIsDeepCopy(t *testing.T) {
	store := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = store.Update(func(s *Settings) {
		s.CoreOptions = map[string]map[string]string{
			"gambatte": {"mode": "ON"},
		}
	})

	// Mutating a snapshot must not touch the store.
	snap := store.Snapshot()
	snap.CoreOptions["gambatte"]["mode"] = "mutated"
	if got := store.Snapshot().CoreOptions["gambatte"]["mode"]; got != "ON" {
		t.Fatalf("snapshot mutation leaked into the store: mode=%s", got)
	}

	// Store writes mutate the inner map in place (SetOption-style), so a
	// snapshot taken beforehand must stay untouched.
	snap = store.Snapshot()
	_ = store.Update(func(s *Settings) {
		s.CoreOptions["gambatte"]["mode"] = "changed"
	})
	if got := snap.CoreOptions["gambatte"]["mode"]; got != "ON" {
		t.Fatalf("store write leaked into a taken snapshot: mode=%s", got)
	}
}

// TestSettingsSnapshotConcurrentUpdate runs readers that range over snapshot
// maps while writers mutate the store's maps in place; go test -race flags
// the shared-map hazard if Snapshot ever stops cloning.
func TestSettingsSnapshotConcurrentUpdate(t *testing.T) {
	store := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = store.Update(func(s *Settings) {
		s.CoreOptions = map[string]map[string]string{"core": {}}
	})

	var readers, writers sync.WaitGroup
	stop := make(chan struct{})
	readers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			for range store.Snapshot().CoreOptions["core"] {
			}
		}
	})
	for i := range 4 {
		writers.Go(func() {
			key := string(rune('a' + i))
			for range 200 {
				_ = store.Update(func(s *Settings) {
					s.CoreOptions["core"][key] = "v"
				})
			}
		})
	}
	writers.Wait()
	close(stop)
	readers.Wait()
}

func TestSettingsRecreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")

	// Missing file: recreated with valid JSON on construction.
	NewSettingsStore(path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("missing settings file not recreated: %v", err)
	}
	if !json.Valid(raw) {
		t.Fatalf("recreated settings not valid JSON: %q", raw)
	}

	// Empty file: recreated.
	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}
	NewSettingsStore(path)
	if raw, _ = os.ReadFile(path); len(bytes.TrimSpace(raw)) == 0 {
		t.Fatal("empty settings file not recreated")
	}

	// Corrupt file: recreated, with the bad bytes kept aside for diagnosis.
	if err := os.WriteFile(path, []byte("{oops"), 0644); err != nil {
		t.Fatal(err)
	}
	NewSettingsStore(path)
	bad, err := os.ReadFile(path + ".bad")
	if err != nil || !bytes.Equal(bad, []byte("{oops")) {
		t.Fatalf("corrupt settings not quarantined: %q err=%v", bad, err)
	}
	if raw, _ = os.ReadFile(path); !json.Valid(raw) {
		t.Fatalf("corrupt settings not recreated: %q", raw)
	}

	// A valid file is left untouched: no rewrite, no quarantine.
	valid := []byte("{\n  \"volume\": 33\n}")
	if err := os.WriteFile(path, valid, 0644); err != nil {
		t.Fatal(err)
	}
	NewSettingsStore(path)
	if raw, _ = os.ReadFile(path); !bytes.Equal(raw, valid) {
		t.Fatalf("valid settings file rewritten: %q", raw)
	}
}

// TestSyncSettingsCardReplica covers the data-card settings replica: pushing
// onto an empty card, leaving a foreign card alone, offering a newer replica
// and silently refreshing a stale one.
func TestSyncSettingsCardReplica(t *testing.T) {
	boot := t.TempDir()
	data := t.TempDir()
	sys := Card{Root: boot}
	dc := Card{Root: data, Data: true}
	bootConfig := filepath.Join(boot, ".minime", "config")
	dataConfig := filepath.Join(data, ".minime", "config")
	bootSettings := filepath.Join(bootConfig, "settings.json")
	dataSettings := filepath.Join(dataConfig, "settings.json")
	noPrompt := func(SyncDecision) bool {
		t.Error("sync prompted when it must not")
		return false
	}
	// backdate stamps every file in a config tree, so a scenario controls
	// which copy is newer.
	backdate := func(dir string, age time.Duration) {
		stamp := time.Now().Add(-age)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir %s: %v", dir, err)
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if err := os.Chtimes(p, stamp, stamp); err != nil {
				t.Fatalf("Chtimes %s: %v", p, err)
			}
		}
	}

	// An empty data card receives the boot card's settings without prompting.
	mustWriteFile(t, bootSettings, "{}\n")
	if adopted, err := SyncSettings(sys, dc, noPrompt); adopted || err != nil {
		t.Fatalf("empty card sync = adopted=%v err=%v, want a silent push", adopted, err)
	}
	if _, err := os.Stat(dataSettings); err != nil || !isReplica(dc) {
		t.Fatalf("empty card not mirrored: replica=%v err=%v", isReplica(dc), err)
	}

	// A card from another system also carries a .minime/config; without the
	// replica marker it must be left alone.
	for _, p := range []string{dataSettings, filepath.Join(dataConfig, replicaMarker)} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	mustWriteFile(t, dataSettings, "{\"wifi_enabled\":false}\n")
	if adopted, err := SyncSettings(sys, dc, noPrompt); adopted || err != nil {
		t.Fatalf("foreign card sync = adopted=%v err=%v, want a no-op", adopted, err)
	}
	if raw, _ := os.ReadFile(bootSettings); string(raw) != "{}\n" {
		t.Fatalf("foreign card overwrote the boot card: %q", raw)
	}

	// A newer replica on a marked card is offered. Declining changes nothing.
	if err := writeMarker(dc, replicaMarker); err != nil {
		t.Fatalf("writeMarker replica: %v", err)
	}
	backdate(dataConfig, 72*time.Hour)
	backdate(bootConfig, 73*time.Hour)
	declined := false
	adopted, err := SyncSettings(sys, dc, func(d SyncDecision) bool {
		if d.Fresh {
			t.Errorf("synced boot card reported Fresh=true: %+v", d)
		}
		declined = true
		return false
	})
	if err != nil || adopted || !declined {
		t.Fatalf("declined replica = adopted=%v err=%v prompted=%v", adopted, err, declined)
	}
	if raw, _ := os.ReadFile(bootSettings); string(raw) != "{}\n" {
		t.Fatalf("declined replica changed the boot card: %q", raw)
	}

	// A nil prompt declines adoption.
	if adopted, err := SyncSettings(sys, dc, nil); adopted || err != nil {
		t.Fatalf("nil prompt = adopted=%v err=%v, want no adoption", adopted, err)
	}

	// Accepting applies the data card's copy and stamps the boot card synced.
	if adopted, err := SyncSettings(sys, dc, func(SyncDecision) bool { return true }); !adopted || err != nil {
		t.Fatalf("accepted replica = adopted=%v err=%v, want adoption", adopted, err)
	}
	if raw, _ := os.ReadFile(bootSettings); string(raw) != "{\"wifi_enabled\":false}\n" {
		t.Fatalf("accepted replica not applied: %q", raw)
	}

	// With the boot card synced, a stale replica is refreshed from it without
	// prompting.
	backdate(bootConfig, time.Hour)
	backdate(dataConfig, 2*time.Hour)
	if adopted, err := SyncSettings(sys, dc, noPrompt); adopted || err != nil {
		t.Fatalf("stale replica = adopted=%v err=%v, want a silent push", adopted, err)
	}
	bootRaw, _ := os.ReadFile(bootSettings)
	dataRaw, _ := os.ReadFile(dataSettings)
	if string(dataRaw) != string(bootRaw) {
		t.Fatalf("stale replica not refreshed from the boot card: data %q != boot %q", dataRaw, bootRaw)
	}

	// A freshly flashed boot card has no .synced marker: its replica is
	// offered even though its own defaults were just written.
	if err := os.Remove(filepath.Join(bootConfig, configSyncedMarker)); err != nil {
		t.Fatalf("remove synced marker: %v", err)
	}
	mustWriteFile(t, dataSettings, "{\"volume\":40}\n")
	sawFresh := false
	if adopted, err := SyncSettings(sys, dc, func(d SyncDecision) bool {
		sawFresh = d.Fresh
		return false
	}); adopted || err != nil || !sawFresh {
		t.Fatalf("fresh boot card offer = adopted=%v err=%v fresh=%v, want a declined fresh offer", adopted, err, sawFresh)
	}
	if raw, _ := os.ReadFile(bootSettings); string(raw) != "{\"wifi_enabled\":false}\n" {
		t.Fatalf("declined fresh offer changed the boot card: %q", raw)
	}
}
