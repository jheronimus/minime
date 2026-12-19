package game

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/jheronimus/minime/launcher/platform"
)

func TestLibraryReconcilePreservesStatePerCard(t *testing.T) {
	firstRoot := filepath.Join(t.TempDir(), "roms")
	secondRoot := filepath.Join(t.TempDir(), "roms")
	games := []GameEntry{
		{Root: filepath.Dir(firstRoot), System: "gb", Title: "Zelda", Versions: []GameVersion{{RelPath: filepath.Join("hacks", "Zelda DX.gb")}}},
		{Root: filepath.Dir(secondRoot), System: "sfc", Title: "Zelda"},
	}

	if err := libraryReconcile(firstRoot, games[:1], nil); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if err := libraryReconcile(secondRoot, games[1:], nil); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if err := LibrarySetVersion(firstRoot, "gb", "Zelda", filepath.Join("hacks", "Zelda DX.gb")); err != nil {
		t.Fatalf("set version: %v", err)
	}
	if err := librarySetScrapeStatus(secondRoot, "sfc", "Zelda", ScrapeStatusUnmatched); err != nil {
		t.Fatalf("set scrape status: %v", err)
	}

	if err := libraryReconcile(firstRoot, games[:1], nil); err != nil {
		t.Fatalf("reconcile existing library: %v", err)
	}
	if err := libraryReconcile(secondRoot, games[1:], nil); err != nil {
		t.Fatalf("reconcile existing library: %v", err)
	}
	first := LibraryRecord(firstRoot, "gb", "Zelda")
	if first.Version != filepath.Join("hacks", "Zelda DX.gb") || first.ScrapeStatus != ScrapeStatusPending {
		t.Fatalf("first card record = %+v", first)
	}
	second := LibraryRecord(secondRoot, "sfc", "Zelda")
	if second.Version != "" || second.ScrapeStatus != ScrapeStatusUnmatched {
		t.Fatalf("second card record = %+v", second)
	}

	for _, root := range []string{firstRoot, secondRoot} {
		if _, err := os.Stat(libraryPath(root)); err != nil {
			t.Fatalf("library file for %s: %v", root, err)
		}
	}

	// A fresh process reloads the files from disk.
	if err := libraryReconcile(firstRoot, games[:1], nil); err != nil {
		t.Fatalf("reload library files: %v", err)
	}
	if got := LibraryRecord(firstRoot, "gb", "Zelda"); got.Version != first.Version {
		t.Fatalf("reloaded version = %q, want %q", got.Version, first.Version)
	}
	if got := LibraryRecord(secondRoot, "sfc", "Zelda").ScrapeStatus; got != ScrapeStatusUnmatched {
		t.Fatalf("reloaded scrape status = %q, want %q", got, ScrapeStatusUnmatched)
	}
}

func TestLibraryReconcileRemovesMissingGames(t *testing.T) {
	root := filepath.Join(t.TempDir(), "roms")
	if err := libraryReconcile(root, []GameEntry{{Root: filepath.Dir(root), System: "gb", Title: "Zelda"}}, nil); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if err := libraryReconcile(root, nil, nil); err != nil {
		t.Fatalf("empty reconcile: %v", err)
	}

	data, err := os.ReadFile(libraryPath(root))
	if err != nil {
		t.Fatalf("read library: %v", err)
	}
	var file Library
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("decode library: %v", err)
	}
	if len(file.Games) != 0 {
		t.Fatalf("library still has stale games: %+v", file.Games)
	}
}

// TestLibraryReconcileCleansRemovedGameMedia pins the watcher contract: when a game's ROM disappears from the card, its scraped art goes with it.
func TestLibraryReconcileCleansRemovedGameMedia(t *testing.T) {
	root := filepath.Join(t.TempDir(), "roms")
	game := GameEntry{Root: filepath.Dir(root), System: "gb", Title: "Zelda"}
	if err := libraryReconcile(root, []GameEntry{game}, nil); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	mediaDir := SSMediaDir(root, "gb")
	if err := os.MkdirAll(mediaDir, 0755); err != nil {
		t.Fatalf("mkdir media: %v", err)
	}
	for _, name := range []string{"Zelda.png", "Zelda_wheel.png"} {
		if err := os.WriteFile(filepath.Join(mediaDir, name), []byte("art"), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	if err := libraryReconcile(root, nil, nil); err != nil {
		t.Fatalf("reconcile without game: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mediaDir, "Zelda.png")); !os.IsNotExist(err) {
		t.Fatalf("screenshot survived removal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mediaDir, "Zelda_wheel.png")); !os.IsNotExist(err) {
		t.Fatalf("wheel survived removal: %v", err)
	}
}

// TestLibraryReconcileClearsLastGame pins the removed-game contract: the persisted last-game focus survives while its game stays on the card and is cleared when the game is removed.
func TestLibraryReconcileClearsLastGame(t *testing.T) {
	root := filepath.Join(t.TempDir(), "roms")
	cardRoot := filepath.Dir(root)
	settings := platform.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = settings.Update(func(s *platform.Settings) {
		s.LastGame = &platform.LastGame{Root: cardRoot, System: "gb", Title: "Zelda"}
	})

	zelda := GameEntry{Root: cardRoot, System: "gb", Title: "Zelda"}
	metroid := GameEntry{Root: cardRoot, System: "gb", Title: "Metroid"}
	if err := libraryReconcile(root, []GameEntry{zelda, metroid}, settings); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	// Removing a different game keeps the focus.
	if err := libraryReconcile(root, []GameEntry{zelda}, settings); err != nil {
		t.Fatalf("reconcile without Metroid: %v", err)
	}
	if settings.Snapshot().LastGame == nil {
		t.Fatal("last game cleared while its game remained")
	}
	if err := libraryReconcile(root, nil, settings); err != nil {
		t.Fatalf("reconcile without Zelda: %v", err)
	}
	if got := settings.Snapshot().LastGame; got != nil {
		t.Fatalf("last game = %+v, want nil", got)
	}
}

func TestLibraryDoesNotOverwriteCorruptFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "roms")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := libraryPath(root)
	if err := os.WriteFile(path, []byte("{"), 0644); err != nil {
		t.Fatalf("write corrupt library: %v", err)
	}

	err := libraryReconcile(root, nil, nil)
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

func TestLibrarySetCorePersists(t *testing.T) {
	romsDir := t.TempDir()
	if err := LibrarySetCore(romsDir, "gba", "Game", "gpsp_libretro"); err != nil {
		t.Fatalf("set core: %v", err)
	}
	if got := LibraryRecord(romsDir, "gba", "Game").Core; got != "gpsp_libretro" {
		t.Fatalf("core = %q, want gpsp_libretro", got)
	}
	// Setting the same value again must not rewrite the file.
	info, err := os.Stat(libraryPath(romsDir))
	if err != nil {
		t.Fatalf("stat library: %v", err)
	}
	if err := LibrarySetCore(romsDir, "gba", "Game", "gpsp_libretro"); err != nil {
		t.Fatalf("re-set core: %v", err)
	}
	after, err := os.Stat(libraryPath(romsDir))
	if err != nil {
		t.Fatalf("stat library: %v", err)
	}
	if !info.ModTime().Equal(after.ModTime()) {
		t.Fatal("no-op set rewrote the library file")
	}
}

func TestLibraryCoreOptionsPersistAcrossReconcile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "roms")
	game := GameEntry{Root: filepath.Dir(root), System: "gba", Title: "Metroid Fusion"}
	if err := libraryReconcile(root, []GameEntry{game}, nil); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if err := libraryUpdate(root, "gba", "Metroid Fusion", func(record *LibraryGame) {
		record.CoreOptions = map[string]map[string]string{"mgba": {"color": "auto", "region": "pal"}}
	}); err != nil {
		t.Fatalf("set options: %v", err)
	}

	info, err := os.Stat(libraryPath(root))
	if err != nil {
		t.Fatalf("stat library: %v", err)
	}
	if err := libraryReconcile(root, []GameEntry{game}, nil); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	after, err := os.Stat(libraryPath(root))
	if err != nil {
		t.Fatalf("stat library: %v", err)
	}
	if !info.ModTime().Equal(after.ModTime()) {
		t.Fatal("reconcile rewrote an unchanged library")
	}

	record := LibraryRecord(root, "gba", "Metroid Fusion")
	if got := record.CoreOptions["mgba"]["color"]; got != "auto" {
		t.Fatalf("reconciled game option = %q, want auto", got)
	}
	if got := record.CoreOptions["mgba"]["region"]; got != "pal" {
		t.Fatalf("reconciled game option = %q, want pal", got)
	}
}

// TestLibraryUpdateSavesInPlaceMapEdits pins the deep copy in libraryUpdate: promotion deletes keys from the nested map rather than replacing it.
func TestLibraryUpdateSavesInPlaceMapEdits(t *testing.T) {
	root := t.TempDir()
	if err := libraryUpdate(root, "gba", "Game", func(record *LibraryGame) {
		record.CoreOptions = map[string]map[string]string{"mgba": {"color": "auto", "region": "pal"}}
	}); err != nil {
		t.Fatalf("seed options: %v", err)
	}
	if err := libraryUpdate(root, "gba", "Game", func(record *LibraryGame) {
		delete(record.CoreOptions["mgba"], "color")
	}); err != nil {
		t.Fatalf("promote: %v", err)
	}

	options := LibraryRecord(root, "gba", "Game").CoreOptions["mgba"]
	if _, ok := options["color"]; ok {
		t.Fatal("in-place deletion was not saved")
	}
	if got := options["region"]; got != "pal" {
		t.Fatalf("untouched option = %q, want pal", got)
	}
}

func TestLibraryRemoveDropsCoreOptions(t *testing.T) {
	root := t.TempDir()
	if err := libraryUpdate(root, "gba", "Game", func(record *LibraryGame) {
		record.CoreOptions = map[string]map[string]string{"mgba": {"color": "auto"}}
	}); err != nil {
		t.Fatalf("set options: %v", err)
	}
	if err := LibraryRemove(root, "gba", "Game"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if record := LibraryRecord(root, "gba", "Game"); record.CoreOptions != nil {
		t.Fatalf("options survived removal: %+v", record.CoreOptions)
	}
}

// TestScanROMsTwoCards covers the two-card library: each card is scanned on its own, so a game that exists on both cards stays two entries, and every entry knows the card its saves and art belong to.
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

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
