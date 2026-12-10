package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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

	if err := libraryReconcile(firstRoot, games[:1]); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if err := libraryReconcile(secondRoot, games[1:]); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if err := librarySetVersion(firstRoot, "gb", "Zelda", filepath.Join("hacks", "Zelda DX.gb")); err != nil {
		t.Fatalf("set version: %v", err)
	}
	if err := librarySetScrapeStatus(secondRoot, "sfc", "Zelda", ScrapeStatusUnmatched); err != nil {
		t.Fatalf("set scrape status: %v", err)
	}

	if err := libraryReconcile(firstRoot, games[:1]); err != nil {
		t.Fatalf("reconcile existing library: %v", err)
	}
	if err := libraryReconcile(secondRoot, games[1:]); err != nil {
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
	if err := libraryReconcile(firstRoot, games[:1]); err != nil {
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
	if err := libraryReconcile(root, []GameEntry{{Root: filepath.Dir(root), System: "gb", Title: "Zelda"}}); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if err := libraryReconcile(root, nil); err != nil {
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

// TestLibraryReconcileCleansRemovedGameMedia pins the watcher contract: when
// a game's ROM disappears from the card, its scraped art goes with it.
func TestLibraryReconcileCleansRemovedGameMedia(t *testing.T) {
	root := filepath.Join(t.TempDir(), "roms")
	game := GameEntry{Root: filepath.Dir(root), System: "gb", Title: "Zelda"}
	if err := libraryReconcile(root, []GameEntry{game}); err != nil {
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

	if err := libraryReconcile(root, nil); err != nil {
		t.Fatalf("reconcile without game: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mediaDir, "Zelda.png")); !os.IsNotExist(err) {
		t.Fatalf("screenshot survived removal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mediaDir, "Zelda_wheel.png")); !os.IsNotExist(err) {
		t.Fatalf("wheel survived removal: %v", err)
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

	err := libraryReconcile(root, nil)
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
	if err := libraryReconcile(root, []GameEntry{game}); err != nil {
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
	if err := libraryReconcile(root, []GameEntry{game}); err != nil {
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

// TestLibraryUpdateSavesInPlaceMapEdits pins the deep copy in libraryUpdate:
// promotion deletes keys from the nested map rather than replacing it.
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

// gameOptionsFixture builds a card with a two-version GBA game, a fake core
// directory carrying two GBA cores, and a browser to post results through.
func gameOptionsFixture(t *testing.T) (*Browser, *gameOptions, string) {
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
	coreExt := ".so"
	if runtime.GOOS == "darwin" {
		coreExt = ".dylib"
	}
	for _, name := range []string{"mgba_libretro", "gpsp_libretro"} {
		mustWriteFile(t, filepath.Join(core, name+coreExt), "")
	}

	games, err := ScanROMs(filepath.Join(root, "roms"))
	if err != nil {
		t.Fatalf("ScanROMs: %v", err)
	}
	if len(games) != 1 || len(games[0].Versions) != 2 {
		t.Fatalf("games = %+v", games)
	}

	b := &Browser{roots: []string{root}, dispatch: make(chan func(), 16)}
	o := newGameOptions(games[0], nil, 0)
	b.opts = o
	return b, o, filepath.Join(root, "roms")
}

// drainDispatch drains the browser's posted results; cond-style helpers call
// it before checking their condition.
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

func TestGameOptionsVersionAndCore(t *testing.T) {
	b, o, roms := gameOptionsFixture(t)

	// Rows: Version, Core (two cores installed), Rescrape, Delete.
	if rows := o.menuRows(); len(rows) != 4 || rows[0] != rowVersion || rows[1] != rowCore {
		t.Fatalf("menu rows = %v", rows)
	}

	// A on Version opens the version page on the remembered entry.
	o.update(b, 1<<DeviceIDJoypadA)
	if o.page != goVersion {
		t.Fatalf("page = %v, want goVersion", o.page)
	}

	// B returns to the menu without changing anything.
	o.update(b, 1<<DeviceIDJoypadB)
	if o.page != goMenu {
		t.Fatalf("page = %v, want goMenu", o.page)
	}

	o.update(b, 1<<DeviceIDJoypadA)
	o.update(b, 1<<DeviceIDJoypadDown)
	o.update(b, 1<<DeviceIDJoypadA)
	if o.page != goMenu {
		t.Fatalf("page = %v, want goMenu after pick", o.page)
	}
	want := o.game.Versions[1].RelPath
	if got := libraryRecord(roms, "gba", "Sonic").Version; got != want {
		t.Fatalf("version = %q, want %q", got, want)
	}

	// Core page: picking the second core persists it.
	o.update(b, 1<<DeviceIDJoypadDown)
	o.update(b, 1<<DeviceIDJoypadA)
	if o.page != goCore || len(o.cores) != 2 {
		t.Fatalf("page = %v cores = %v", o.page, o.cores)
	}
	o.update(b, 1<<DeviceIDJoypadDown)
	o.update(b, 1<<DeviceIDJoypadA)
	if got := libraryRecord(roms, "gba", "Sonic").Core; got != "gpsp_libretro" {
		t.Fatalf("core = %q, want gpsp_libretro", got)
	}

	// B on the menu closes the flow.
	o.update(b, 1<<DeviceIDJoypadB)
	if b.opts != nil {
		t.Fatal("flow still open after B")
	}
}

// TestBrowserLaunchVersionDefaults pins the picker removal: a launch uses the
// remembered version, else the game's original (first) version.
func TestBrowserLaunchVersionDefaults(t *testing.T) {
	b, o, roms := gameOptionsFixture(t)
	g := o.game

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

// TestBrowserHoldAOpensOptions covers the hold-A trigger: a tap launches on
// release, holding past the threshold opens the game options menu instead.
func TestBrowserHoldAOpensOptions(t *testing.T) {
	b, o, _ := gameOptionsFixture(t)
	b.games = []GameEntry{o.game}
	b.opts = nil // drive the browser directly, not the open flow

	// Tap: press then release launches.
	if req := b.update(1 << DeviceIDJoypadA); req != nil {
		t.Fatalf("press must not launch before release, got %+v", req)
	}
	req := b.update(0)
	if req == nil || req.ROMPath != o.game.Versions[0].Path {
		t.Fatalf("tap launch = %+v, want the original version", req)
	}

	// Hold: A kept down past the threshold opens the options menu.
	if req := b.update(1 << DeviceIDJoypadA); req != nil {
		t.Fatalf("press must not launch before release, got %+v", req)
	}
	b.mu.Lock()
	b.aHeldAt = time.Now().Add(-holdOpenOptions)
	b.mu.Unlock()
	if req := b.update(1 << DeviceIDJoypadA); req != nil {
		t.Fatalf("hold must not launch, got %+v", req)
	}
	b.mu.RLock()
	open := b.opts != nil && b.opts.page == goMenu
	b.mu.RUnlock()
	if !open {
		t.Fatal("holding A did not open the game options menu")
	}
}

// TestGameOptionsRescrapeFlow drives the whole rescrape path against a stub
// server: keyboard → search → preview → back to matches → preview → apply.
func TestGameOptionsRescrapeFlow(t *testing.T) {
	b, o, roms := gameOptionsFixture(t)
	scraper := rescrapeStub(t, roms)
	o.scraper = scraper
	defer func() { _ = scraper.Close() }()

	// Menu → Rescrape row (third): the keyboard opens prefilled.
	o.update(b, 1<<DeviceIDJoypadDown)
	o.update(b, 0)
	o.update(b, 1<<DeviceIDJoypadDown)
	o.update(b, 0)
	o.update(b, 1<<DeviceIDJoypadA)
	if o.page != goScrape || o.kb.text() != o.game.Title {
		t.Fatalf("page = %v text = %q", o.page, o.kb.text())
	}

	// START submits the search.
	o.update(b, 1<<DeviceIDJoypadStart)
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return o.page == goMatches
	})
	if len(o.matches) != 2 {
		t.Fatalf("matches = %+v", o.matches)
	}

	// A on a match previews its art.
	o.update(b, 1<<DeviceIDJoypadA)
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return o.page == goPreview
	})
	if len(o.previewArt.BG) == 0 || len(o.previewArt.Wheel) == 0 {
		t.Fatalf("preview art = %+v", o.previewArt)
	}

	// B walks back to the matches, A forward again.
	o.update(b, 1<<DeviceIDJoypadB)
	if o.page != goMatches {
		t.Fatalf("page = %v, want goMatches after B", o.page)
	}
	o.update(b, 1<<DeviceIDJoypadA)
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return o.page == goPreview
	})

	// X applies the match: art written, status scraped, back to the menu.
	o.update(b, 1<<DeviceIDJoypadX)
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return o.page == goMenu
	})
	mediaDir := ssMediaDir(roms, o.game.System)
	for _, name := range []string{"Sonic.png", "Sonic_wheel.png"} {
		if !fileExists(filepath.Join(mediaDir, name)) {
			t.Fatalf("%s was not applied", name)
		}
	}
	if got := libraryRecord(roms, o.game.System, o.game.Title).ScrapeStatus; got != ScrapeStatusScraped {
		t.Fatalf("scrape status = %q, want scraped", got)
	}
}

// TestGameOptionsRescrapeBackToMenu covers the full back walk: matches →
// keyboard (text kept) → options menu.
func TestGameOptionsRescrapeBackToMenu(t *testing.T) {
	b, o, roms := gameOptionsFixture(t)
	scraper := rescrapeStub(t, roms)
	o.scraper = scraper
	defer func() { _ = scraper.Close() }()

	o.cursor = 2 // Rescrape row
	o.update(b, 1<<DeviceIDJoypadA)
	o.kb.open("Custom query")
	o.update(b, 1<<DeviceIDJoypadStart)
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return o.page == goMatches
	})

	o.update(b, 1<<DeviceIDJoypadB)
	if o.page != goScrape || o.kb.text() != "Custom query" {
		t.Fatalf("page = %v text = %q, want keyboard with text kept", o.page, o.kb.text())
	}
	o.update(b, 0)
	o.update(b, 1<<DeviceIDJoypadB)
	if o.page != goMenu {
		t.Fatalf("page = %v, want goMenu", o.page)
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
	o := newGameOptions(games[0], nil, 0)
	b.opts = o

	// Enter Delete and answer Cancel: nothing is removed.
	o.cursor = len(o.menuRows()) - 1
	o.update(b, 1<<DeviceIDJoypadA)
	if o.page != goDelete {
		t.Fatalf("page = %v, want goDelete", o.page)
	}
	o.update(b, 0)                  // release A before the next press
	o.update(b, 1<<DeviceIDJoypadA) // Cancel is selected by default
	if o.page != goMenu {
		t.Fatalf("page = %v, want goMenu after cancel", o.page)
	}
	if !fileExists(filepath.Join(psx, "Game (Disc 1).cue")) {
		t.Fatal("cancel deleted the game")
	}

	// Enter Delete and confirm.
	o.update(b, 0) // release the cancel press
	o.cursor = len(o.menuRows()) - 1
	o.update(b, 1<<DeviceIDJoypadA)
	o.update(b, 0)
	o.confirm.Selected = 1
	o.update(b, 1<<DeviceIDJoypadA)
	if b.opts != nil {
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

// rescrapeStub builds a scraper pointed at a stub ScreenScraper server whose
// search finds two matches and whose jeuInfos serves png art for the first.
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
