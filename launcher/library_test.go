package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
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
	if err := librarySetVersion(firstRoot, "gb", "Zelda", filepath.Join("hacks", "Zelda DX.gb")); err != nil {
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
	first := libraryRecord(firstRoot, "gb", "Zelda")
	if first.Version != filepath.Join("hacks", "Zelda DX.gb") || first.ScrapeStatus != ScrapeStatusPending {
		t.Fatalf("first card record = %+v", first)
	}
	second := libraryRecord(secondRoot, "sfc", "Zelda")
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
	if got := libraryRecord(firstRoot, "gb", "Zelda"); got.Version != first.Version {
		t.Fatalf("reloaded version = %q, want %q", got.Version, first.Version)
	}
	if got := libraryRecord(secondRoot, "sfc", "Zelda").ScrapeStatus; got != ScrapeStatusUnmatched {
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
	mediaDir := ssMediaDir(root, "gb")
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
	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = settings.Update(func(s *Settings) {
		s.LastGame = &LastGame{Root: cardRoot, System: "gb", Title: "Zelda"}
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
	if err := librarySetCore(romsDir, "gba", "Game", "gpsp_libretro"); err != nil {
		t.Fatalf("set core: %v", err)
	}
	if got := libraryRecord(romsDir, "gba", "Game").Core; got != "gpsp_libretro" {
		t.Fatalf("core = %q, want gpsp_libretro", got)
	}
	// Setting the same value again must not rewrite the file.
	info, err := os.Stat(libraryPath(romsDir))
	if err != nil {
		t.Fatalf("stat library: %v", err)
	}
	if err := librarySetCore(romsDir, "gba", "Game", "gpsp_libretro"); err != nil {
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

	record := libraryRecord(root, "gba", "Metroid Fusion")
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

	options := libraryRecord(root, "gba", "Game").CoreOptions["mgba"]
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
	if err := libraryRemove(root, "gba", "Game"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if record := libraryRecord(root, "gba", "Game"); record.CoreOptions != nil {
		t.Fatalf("options survived removal: %+v", record.CoreOptions)
	}
}

// gameEditFixture builds a card with a two-version GBA game, a fake core directory carrying two GBA cores, and a browser to post results through.
func gameEditFixture(t *testing.T) (*Browser, *gameEdit, string) {
	t.Helper()
	root := t.TempDir()
	roms := filepath.Join(root, "roms", "gba")
	for _, name := range []string{"Sonic (USA).gba", "Sonic (Europe).gba"} {
		mustWriteFile(t, filepath.Join(roms, name), "")
	}

	core := t.TempDir()
	oldCoreDir := coreDir
	coreDir = core
	t.Cleanup(func() { coreDir = oldCoreDir })
	for _, name := range []string{"mgba_libretro", "gpsp_libretro"} {
		mustWriteFile(t, filepath.Join(core, name+".so"), "")
	}

	games, err := ScanROMs(filepath.Join(root, "roms"))
	if err != nil {
		t.Fatalf("ScanROMs: %v", err)
	}
	if len(games) != 1 || len(games[0].Versions) != 2 {
		t.Fatalf("games = %+v", games)
	}

	b := &Browser{roots: []string{root}, dispatch: make(chan func(), 16)}
	ge := newGameEdit(games[0], nil)
	b.edit = ge
	return b, ge, filepath.Join(root, "roms")
}

// drainDispatch drains the browser's posted results; cond-style helpers call it before checking their condition.
func drainDispatch(b *Browser) {
	for {
		select {
		case fn := <-b.dispatch:
			fn()
		default:
			return
		}
	}
}

func TestGameEditVersionAndCore(t *testing.T) {
	b, ge, roms := gameEditFixture(t)

	// Rows: Version, Core (two cores installed), Rescrape, Delete.
	if rows := ge.rows(); len(rows) != 4 || rows[0] != geRowVersion || rows[1] != geRowCore {
		t.Fatalf("rows = %v", rows)
	}

	// A on Version opens the picker; B returns to the editor.
	ge.update(b, 1<<DeviceIDJoypadA)
	if ge.page != geScreenVersion {
		t.Fatalf("page = %v, want geScreenVersion", ge.page)
	}
	ge.update(b, 1<<DeviceIDJoypadB)
	if ge.page != geScreenEdit {
		t.Fatalf("page = %v, want geScreenEdit", ge.page)
	}

	ge.update(b, 1<<DeviceIDJoypadA)
	ge.update(b, 1<<DeviceIDJoypadDown)
	ge.update(b, 1<<DeviceIDJoypadA)
	if ge.page != geScreenEdit {
		t.Fatalf("page = %v, want geScreenEdit after pick", ge.page)
	}
	want := ge.game.Versions[1].RelPath
	if got := libraryRecord(roms, "gba", "Sonic").Version; got != want {
		t.Fatalf("version = %q, want %q", got, want)
	}

	// Core row: Down to it, A opens the picker, Down picks the second core.
	ge.update(b, 1<<DeviceIDJoypadDown)
	ge.update(b, 1<<DeviceIDJoypadA)
	if ge.page != geScreenCore || len(ge.cores) != 2 {
		t.Fatalf("page = %v cores = %v", ge.page, ge.cores)
	}
	ge.update(b, 1<<DeviceIDJoypadDown)
	ge.update(b, 1<<DeviceIDJoypadA)
	if got := libraryRecord(roms, "gba", "Sonic").Core; got != "gpsp_libretro" {
		t.Fatalf("core = %q, want gpsp_libretro", got)
	}

	// B on the editor closes the flow.
	ge.update(b, 1<<DeviceIDJoypadB)
	if b.edit != nil {
		t.Fatal("flow still open after B")
	}
}

// TestBrowserLaunchVersionDefaults pins the picker removal: a launch uses the remembered version, else the game's original (first) version.
func TestBrowserLaunchVersionDefaults(t *testing.T) {
	b, ge, roms := gameEditFixture(t)
	g := ge.game

	req := b.launchOrPick(g)
	if req == nil || req.ROMPath != g.Versions[0].Path {
		t.Fatalf("default launch = %+v, want the original version", req)
	}

	if err := librarySetVersion(roms, g.System, g.Title, g.Versions[1].RelPath); err != nil {
		t.Fatalf("set version: %v", err)
	}
	req = b.launchOrPick(g)
	if req == nil || req.ROMPath != g.Versions[1].Path {
		t.Fatalf("launch = %+v, want the remembered version", req)
	}
}

// TestBrowserSelectOpensOptions covers the Select trigger: Select opens the game options menu, A still launches.
func TestBrowserSelectOpensOptions(t *testing.T) {
	b, ge, _ := gameEditFixture(t)
	b.games = []GameEntry{ge.game}
	b.edit = nil // drive the browser directly, not the open flow

	// A launches.
	if req := b.update(1 << DeviceIDJoypadA); req == nil || req.ROMPath != ge.game.Versions[0].Path {
		t.Fatalf("launch = %+v, want the original version", req)
	}
	b.edit = nil

	// Select opens the game editor without launching.
	if req := b.update(1 << DeviceIDJoypadSelect); req != nil {
		t.Fatalf("select must not launch, got %+v", req)
	}
	b.mu.RLock()
	open := b.edit != nil && b.edit.page == geScreenEdit
	b.mu.RUnlock()
	if !open {
		t.Fatal("select did not open the game editor")
	}
}

// TestGameEditRescrapeFlow drives the whole rescrape path against a stub server: keyboard → search → preview → back to matches → preview → apply.
func TestGameEditRescrapeFlow(t *testing.T) {
	b, ge, roms := gameEditFixture(t)
	scraper := rescrapeStub(t, roms)
	ge.scraper = scraper
	defer func() { _ = scraper.Close() }()

	// Editor → Rescrape row (third): the keyboard opens prefilled.
	ge.pages[geScreenEdit].cursor = 2
	ge.update(b, 1<<DeviceIDJoypadA)
	if ge.kb == nil || ge.kb.text() != ge.game.Title {
		t.Fatalf("kb = %v, want prefilled with %q", ge.kb, ge.game.Title)
	}

	// START submits the search.
	ge.update(b, 1<<DeviceIDJoypadStart)
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return ge.page == geScreenMatches && !ge.searching
	})
	if len(ge.matches) != 2 {
		t.Fatalf("matches = %+v", ge.matches)
	}

	// A on a match previews its art.
	ge.update(b, 1<<DeviceIDJoypadA)
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return ge.page == geScreenPreview
	})
	if len(ge.previewArt.BG) == 0 || len(ge.previewArt.Wheel) == 0 {
		t.Fatalf("preview art = %+v", ge.previewArt)
	}

	// B walks back to the matches, A forward again.
	ge.update(b, 1<<DeviceIDJoypadB)
	if ge.page != geScreenMatches {
		t.Fatalf("page = %v, want geScreenMatches after B", ge.page)
	}
	ge.update(b, 1<<DeviceIDJoypadA)
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return ge.page == geScreenPreview
	})

	// X applies the match: art written, status scraped, back to the editor.
	ge.update(b, 1<<DeviceIDJoypadX)
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return ge.page == geScreenEdit
	})
	mediaDir := ssMediaDir(roms, ge.game.System)
	for _, name := range []string{"Sonic.png", "Sonic_wheel.png"} {
		if !fileExists(filepath.Join(mediaDir, name)) {
			t.Fatalf("%s was not applied", name)
		}
	}
	if got := libraryRecord(roms, ge.game.System, ge.game.Title).ScrapeStatus; got != ScrapeStatusScraped {
		t.Fatalf("scrape status = %q, want scraped", got)
	}
}

// TestGameEditRescrapeBackToMenu covers the full back walk: matches → keyboard (text kept) → editor.
func TestGameEditRescrapeBackToMenu(t *testing.T) {
	b, ge, roms := gameEditFixture(t)
	scraper := rescrapeStub(t, roms)
	ge.scraper = scraper
	defer func() { _ = scraper.Close() }()

	ge.pages[geScreenEdit].cursor = 2 // Rescrape row
	ge.update(b, 1<<DeviceIDJoypadA)
	ge.kb.open(oskRequest{initial: "Custom query"})
	ge.update(b, 1<<DeviceIDJoypadStart)
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return ge.page == geScreenMatches && !ge.searching
	})

	ge.update(b, 1<<DeviceIDJoypadB)
	if ge.kb == nil || ge.kb.text() != "Custom query" {
		t.Fatalf("kb = %v, want keyboard with text kept", ge.kb)
	}
	ge.update(b, 0)
	ge.update(b, 1<<DeviceIDJoypadB)
	if ge.page != geScreenEdit || ge.kb != nil {
		t.Fatalf("page = %v kb = %v, want the editor", ge.page, ge.kb)
	}
}

func TestGameOptionsDelete(t *testing.T) {
	root := t.TempDir()
	roms := filepath.Join(root, "roms")
	psx := filepath.Join(roms, "psx")
	mustWriteFile(t, filepath.Join(psx, "Game (Disc 1).cue"), "FILE \"Game (Disc 1).bin\" BINARY\n")
	mustWriteFile(t, filepath.Join(psx, "Game (Disc 1).bin"), "data")
	mustWriteFile(t, filepath.Join(psx, "Game (Disc 2).cue"), "FILE \"Game (Disc 2).bin\" BINARY\n")
	mustWriteFile(t, filepath.Join(psx, "Game (Disc 2).bin"), "data")
	mustWriteFile(t, filepath.Join(ssMediaDir(roms, "psx"), "Game.png"), "art")
	mustWriteFile(t, filepath.Join(root, "saves", "Game", "Game.st0"), "state")

	games, err := ScanROMs(roms)
	if err != nil {
		t.Fatalf("ScanROMs: %v", err)
	}
	if len(games) != 1 {
		t.Fatalf("games = %+v", games)
	}

	b := &Browser{roots: []string{root}, dispatch: make(chan func(), 16)}
	ge := newGameEdit(games[0], nil)
	b.edit = ge

	// Enter Delete and answer Cancel: nothing is removed.
	ge.pages[geScreenEdit].cursor = len(ge.rows()) - 1
	ge.update(b, 1<<DeviceIDJoypadA)
	if ge.page != geScreenDelete {
		t.Fatalf("page = %v, want geScreenDelete", ge.page)
	}
	ge.update(b, 0)                  // release A before the next press
	ge.update(b, 1<<DeviceIDJoypadA) // Cancel is selected by default
	if ge.page != geScreenEdit {
		t.Fatalf("page = %v, want geScreenEdit after cancel", ge.page)
	}
	if !fileExists(filepath.Join(psx, "Game (Disc 1).cue")) {
		t.Fatal("cancel deleted the game")
	}

	// Enter Delete and confirm.
	ge.update(b, 0) // release the cancel press
	ge.pages[geScreenEdit].cursor = len(ge.rows()) - 1
	ge.update(b, 1<<DeviceIDJoypadA)
	ge.update(b, 0)
	ge.confirm.Selected = 1
	ge.update(b, 1<<DeviceIDJoypadA)
	if b.edit != nil {
		t.Fatal("flow still open after delete")
	}
	for _, name := range []string{
		"Game (Disc 1).cue", "Game (Disc 1).bin", "Game (Disc 2).cue", "Game (Disc 2).bin",
		filepath.Join(".info", "media", "Game.png"),
	} {
		if fileExists(filepath.Join(psx, name)) {
			t.Errorf("%s survived deletion", name)
		}
	}
	if !fileExists(filepath.Join(root, "saves", "Game", "Game.st0")) {
		t.Error("savestate was deleted")
	}

	drainDispatch(b)
	b.mu.RLock()
	count := len(b.games)
	b.mu.RUnlock()
	if count != 0 {
		t.Fatalf("browser still lists %d games after delete", count)
	}
}

// rescrapeStub builds a scraper pointed at a stub ScreenScraper server whose search finds two matches and whose jeuInfos serves png art for the first.
func rescrapeStub(t *testing.T, romsDir string) *Scraper {
	t.Helper()
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/jeuRecherche.php", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"response":{"jeux":[`+
			`{"id":"126","nom":"Sonic the Hedgehog","regions":{"wor":"World"},"systeme":{"id":"12","text":"Game Boy Advance"}},`+
			`{"id":"127","nom":"Sonic 2","regions":{"us":"USA"},"systeme":{"id":"1","text":"Mega Drive"}}]}}`)
	})
	mux.HandleFunc("/api2/jeuInfos.php", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("jeuid") != "126" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `{"response":{"jeu":{"medias":[`+
			`{"type":"ss","parent":"jeu","url":"%s/media/ss.png","format":"png","region":"wor"},`+
			`{"type":"wheel","parent":"jeu","url":"%s/media/wheel.png","format":"png","region":"wor"}]}}}`, srvURL, srvURL)
	})
	mux.HandleFunc("/media/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(testPNG(t, 8, 6))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	srvURL = srv.URL
	stubScraperEnv(t, srvURL+"/api2/jeuInfos.php")
	oldSearch := ssSearchURL
	ssSearchURL = srvURL + "/api2/jeuRecherche.php"
	t.Cleanup(func() { ssSearchURL = oldSearch })

	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})
	return NewScraper(settings, newStubWiFi(), romsDir, nil, nil)
}
