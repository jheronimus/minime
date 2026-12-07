package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestGameLibraryReconcilePreservesStatePerCard(t *testing.T) {
	firstRoot := filepath.Join(t.TempDir(), "roms")
	secondRoot := filepath.Join(t.TempDir(), "roms")
	library := NewGameLibrary()
	games := []GameEntry{
		{Root: filepath.Dir(firstRoot), System: "gb", Title: "Zelda", Versions: []GameVersion{{RelPath: filepath.Join("hacks", "Zelda DX.gb")}}},
		{Root: filepath.Dir(secondRoot), System: "sfc", Title: "Zelda"},
	}

	if err := library.Reconcile([]string{firstRoot, secondRoot}, games); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if err := library.SetVersion(firstRoot, "gb", "Zelda", filepath.Join("hacks", "Zelda DX.gb")); err != nil {
		t.Fatalf("set version: %v", err)
	}
	if err := library.SetScrapeStatus(secondRoot, "sfc", "Zelda", ScrapeStatusUnmatched); err != nil {
		t.Fatalf("set scrape status: %v", err)
	}

	if err := library.Reconcile([]string{firstRoot, secondRoot}, games); err != nil {
		t.Fatalf("reconcile existing library: %v", err)
	}
	first := library.Record(firstRoot, "gb", "Zelda")
	if first.Version != filepath.Join("hacks", "Zelda DX.gb") || first.ScrapeStatus != ScrapeStatusPending {
		t.Fatalf("first card record = %+v", first)
	}
	second := library.Record(secondRoot, "sfc", "Zelda")
	if second.Version != "" || second.ScrapeStatus != ScrapeStatusUnmatched {
		t.Fatalf("second card record = %+v", second)
	}

	for _, root := range []string{firstRoot, secondRoot} {
		if _, err := os.Stat(libraryPath(root)); err != nil {
			t.Fatalf("library file for %s: %v", root, err)
		}
	}

	reloaded := NewGameLibrary()
	if err := reloaded.Reconcile([]string{firstRoot, secondRoot}, games); err != nil {
		t.Fatalf("reload library files: %v", err)
	}
	if got := reloaded.Record(firstRoot, "gb", "Zelda"); got.Version != first.Version {
		t.Fatalf("reloaded version = %q, want %q", got.Version, first.Version)
	}
	if got := reloaded.Record(secondRoot, "sfc", "Zelda").ScrapeStatus; got != ScrapeStatusUnmatched {
		t.Fatalf("reloaded scrape status = %q, want %q", got, ScrapeStatusUnmatched)
	}
}

func TestGameLibraryReconcileRemovesMissingGames(t *testing.T) {
	root := filepath.Join(t.TempDir(), "roms")
	library := NewGameLibrary()
	games := []GameEntry{{Root: filepath.Dir(root), System: "gb", Title: "Zelda"}}
	if err := library.Reconcile([]string{root}, games); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if err := library.Reconcile([]string{root}, nil); err != nil {
		t.Fatalf("empty reconcile: %v", err)
	}

	data, err := os.ReadFile(libraryPath(root))
	if err != nil {
		t.Fatalf("read library: %v", err)
	}
	var file libraryFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("decode library: %v", err)
	}
	if len(file.Games) != 0 {
		t.Fatalf("library still has stale games: %+v", file.Games)
	}
}

func TestGameLibraryDoesNotOverwriteCorruptFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "roms")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := libraryPath(root)
	if err := os.WriteFile(path, []byte("{"), 0644); err != nil {
		t.Fatalf("write corrupt library: %v", err)
	}

	err := NewGameLibrary().Reconcile([]string{root}, nil)
	if err == nil {
		t.Fatal("expected corrupt library error")
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("read library: %v", readErr)
	}
	if string(data) != "{" {
		t.Fatalf("corrupt library was changed to %q", data)
	}
}
