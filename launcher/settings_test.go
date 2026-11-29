package main

import (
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
