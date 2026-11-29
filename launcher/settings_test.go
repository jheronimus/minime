package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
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
