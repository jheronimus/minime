package shell

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jheronimus/minime/launcher/library"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/platform/platformtest"
	"github.com/jheronimus/minime/launcher/settings"

	"github.com/hajimehoshi/ebiten/v2"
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
	if err := platform.CheckDirs(root); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	for _, sys := range platform.Systems {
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

	games, err := library.ScanROMs(roms)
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

func TestListFileWatch(t *testing.T) {
	root := t.TempDir()
	if err := platform.CheckDirs(root); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	roms := filepath.Join(root, "roms")

	b := NewGameList(GameListConfig{Root: roms})
	defer func() { _ = b.Close() }()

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

// TestListFocusesLastGame covers the boot focus contract: the cursor lands on
// the persisted last-played game, and a game that only appears later (the data
// card mounts after the first scan) still takes focus.
func TestListFocusesLastGame(t *testing.T) {
	root := t.TempDir()
	roms := filepath.Join(root, "roms")
	cardRoot := filepath.Dir(roms)
	mustWriteFile(t, filepath.Join(roms, "gb", "Alpha.gb"), "")
	mustWriteFile(t, filepath.Join(roms, "gb", "Beta.gb"), "")

	store := settings.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	setLast := func(g *settings.LastGame) {
		_ = store.Update(func(cfg *settings.Settings) { cfg.LastGame = g })
	}
	b := NewGameList(GameListConfig{Root: roms})
	defer func() { _ = b.Close() }()
	restore := func() { store.Restore(settings.BootSinks{LastGame: b.FocusLastGame}) }
	focusedTitle := func() string {
		b.mu.RLock()
		defer b.mu.RUnlock()
		return b.games[b.sel].Title
	}

	setLast(&settings.LastGame{Root: cardRoot, System: "gb", Title: "Beta"})
	b.SetSettings(store)
	restore()
	if got := focusedTitle(); got != "Beta" {
		t.Fatalf("boot focus = %q, want Beta", got)
	}

	// A last game missing from the scan leaves the cursor where it is until the game appears.
	setLast(&settings.LastGame{Root: cardRoot, System: "sfc", Title: "Gamma"})
	restore()
	if got := focusedTitle(); got != "Beta" {
		t.Fatalf("focus before Gamma appears = %q, want Beta", got)
	}
	mustWriteFile(t, filepath.Join(roms, "sfc", "Gamma.sfc"), "")
	b.lib.Rescan()
	if got := focusedTitle(); got != "Gamma" {
		t.Fatalf("late focus = %q, want Gamma", got)
	}
}

// TestListDrawRepaintsStaleCanvas pins the handoff after a game exits: the list
// is invalidated and presents a frame whose screen still holds the last game
// frame, so a stale canvas must be redrawn and blitted even when the frame
// itself is not worth presenting. Only a current canvas may idle.
func TestListDrawRepaintsStaleCanvas(t *testing.T) {
	b := NewGameList(GameListConfig{Root: t.TempDir()})
	defer func() { _ = b.Close() }()
	dst := ebiten.NewImage(640, 480)

	b.Invalidate()
	if !b.Draw(dst, false) {
		t.Fatal("a stale canvas must be redrawn and blitted even without a present")
	}
	if b.canvasVer != b.version.Load() {
		t.Fatalf("canvas still stale after Draw: canvasVer=%d version=%d", b.canvasVer, b.version.Load())
	}

	// With the canvas current and nothing to present, the list writes nothing
	// so Ebiten can skip the buffer swap.
	if b.Draw(dst, false) {
		t.Fatal("a current canvas should idle when the frame is not presented")
	}
}

func TestListUpdatePressedInput(t *testing.T) {
	root := t.TempDir()
	roms := filepath.Join(root, "roms", "gba")
	mustWriteFile(t, filepath.Join(roms, "Sonic (USA).gba"), "")

	core := t.TempDir()
	oldCoreDir := library.CoreDir
	library.CoreDir = core
	t.Cleanup(func() { library.CoreDir = oldCoreDir })
	mustWriteFile(t, filepath.Join(core, "mgba_libretro.so"), "")

	b := NewGameList(GameListConfig{Root: filepath.Join(root, "roms")})
	b.refreshGames()
	if len(b.games) != 1 {
		t.Fatalf("games = %+v", b.games)
	}

	for i := range 2 {
		if req := b.update(press(platform.DeviceIDJoypadA)); req == nil {
			t.Fatalf("poll %d: A did not launch", i)
		}
	}
}

// gameEditFixture builds a list and an open editor over a two-version Game Boy
// Advance game, with two cores installed.
func gameEditFixture(t *testing.T) (*GameList, *gameEdit, string) {
	t.Helper()
	root := t.TempDir()
	roms := filepath.Join(root, "roms", "gba")
	for _, name := range []string{"Sonic (USA).gba", "Sonic (Europe).gba"} {
		mustWriteFile(t, filepath.Join(roms, name), "")
	}

	core := t.TempDir()
	oldCoreDir := library.CoreDir
	library.CoreDir = core
	t.Cleanup(func() { library.CoreDir = oldCoreDir })
	for _, name := range []string{"mgba_libretro", "gpsp_libretro"} {
		mustWriteFile(t, filepath.Join(core, name+".so"), "")
	}

	games, err := library.ScanROMs(filepath.Join(root, "roms"))
	if err != nil {
		t.Fatalf("ScanROMs: %v", err)
	}
	if len(games) != 1 || len(games[0].Versions) != 2 {
		t.Fatalf("games = %+v", games)
	}

	b := NewGameList(GameListConfig{Root: filepath.Join(root, "roms")})
	t.Cleanup(func() { _ = b.Close() })
	ge := newGameEdit(b, games[0])
	b.edit = ge
	return b, ge, filepath.Join(root, "roms")
}

// drainDispatch drains the list's posted results; cond-style helpers call it
// before checking their condition.
func drainDispatch(b *GameList) { b.dispatch.Drain() }

func TestGameEditVersionAndCore(t *testing.T) {
	b, ge, roms := gameEditFixture(t)

	// Rows: Version, Core (two cores installed), Rescrape, Delete.
	if items := ge.editItems(); len(items) != 4 || items[0].name != "Version" || items[1].name != "Core" {
		t.Fatalf("items = %v", items)
	}

	// A on Version opens the picker; B returns to the editor.
	ge.update(b, press(platform.DeviceIDJoypadA))
	if ge.page != geScreenVersion {
		t.Fatalf("page = %v, want geScreenVersion", ge.page)
	}
	ge.update(b, press(platform.DeviceIDJoypadB))
	if ge.page != geScreenEdit {
		t.Fatalf("page = %v, want geScreenEdit", ge.page)
	}

	ge.update(b, press(platform.DeviceIDJoypadA))
	ge.update(b, press(platform.DeviceIDJoypadDown))
	ge.update(b, press(platform.DeviceIDJoypadA))
	if ge.page != geScreenEdit {
		t.Fatalf("page = %v, want geScreenEdit after pick", ge.page)
	}
	want := ge.game.Versions[1].RelPath
	if got := library.LibraryRecord(roms, "gba", "Sonic").Version; got != want {
		t.Fatalf("version = %q, want %q", got, want)
	}

	// Core row: Down to it, A opens the picker, Down picks the second core.
	ge.update(b, press(platform.DeviceIDJoypadDown))
	ge.update(b, press(platform.DeviceIDJoypadA))
	if ge.page != geScreenCore || len(ge.cores) != 2 {
		t.Fatalf("page = %v cores = %v", ge.page, ge.cores)
	}
	ge.update(b, press(platform.DeviceIDJoypadDown))
	ge.update(b, press(platform.DeviceIDJoypadA))
	if got := library.LibraryRecord(roms, "gba", "Sonic").Core; got != "gpsp_libretro" {
		t.Fatalf("core = %q, want gpsp_libretro", got)
	}

	// B on the editor closes the flow.
	ge.update(b, press(platform.DeviceIDJoypadB))
	if b.edit != nil {
		t.Fatal("flow still open after B")
	}
}

// TestListLaunchVersionDefaults pins the picker removal: a launch uses the
// remembered version, else the game's original (first) version.
func TestListLaunchVersionDefaults(t *testing.T) {
	b, ge, roms := gameEditFixture(t)
	g := ge.game

	req := b.launchOrPick(g)
	if req == nil || req.ROM != g.Versions[0].Path {
		t.Fatalf("default launch = %+v, want the original version", req)
	}

	if err := library.LibrarySetVersion(roms, g.System, g.Title, g.Versions[1].RelPath); err != nil {
		t.Fatalf("set version: %v", err)
	}
	req = b.launchOrPick(g)
	if req == nil || req.ROM != g.Versions[1].Path {
		t.Fatalf("launch = %+v, want the remembered version", req)
	}
}

// TestListSelectOpensOptions covers the Select trigger: Select opens the game
// options menu, A still launches.
func TestListSelectOpensOptions(t *testing.T) {
	b, ge, _ := gameEditFixture(t)
	b.games = []library.Game{ge.game}
	b.edit = nil // drive the list directly, not the open flow

	// A launches.
	if req := b.update(press(platform.DeviceIDJoypadA)); req == nil || req.ROM != ge.game.Versions[0].Path {
		t.Fatalf("launch = %+v, want the original version", req)
	}
	b.edit = nil

	// Select opens the game editor without launching.
	if req := b.update(press(platform.DeviceIDJoypadSelect)); req != nil {
		t.Fatalf("select must not launch, got %+v", req)
	}
	b.mu.RLock()
	open := b.edit != nil && b.edit.page == geScreenEdit
	b.mu.RUnlock()
	if !open {
		t.Fatal("select did not open the game editor")
	}
}

// TestGameEditRescrapeFlow drives the whole rescrape path against a stub
// server: keyboard → search → preview → back to matches → preview → apply.
func TestGameEditRescrapeFlow(t *testing.T) {
	b, ge, roms := gameEditFixture(t)
	scraper := rescrapeStub(t, roms)
	ge.scraper = scraper
	defer func() { _ = scraper.Close() }()

	// Editor → Rescrape row (third): the keyboard opens prefilled.
	ge.pages[geScreenEdit].sel = 2
	ge.update(b, press(platform.DeviceIDJoypadA))
	if ge.kb == nil || ge.kb.field.kb.text() != ge.game.Title {
		t.Fatalf("kb = %v, want prefilled with %q", ge.kb, ge.game.Title)
	}

	// START submits the search.
	ge.update(b, press(platform.DeviceIDJoypadStart))
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return ge.page == geScreenMatches && !ge.searching
	})
	if len(ge.matches) != 2 {
		t.Fatalf("matches = %+v", ge.matches)
	}

	// A on a match previews its art.
	ge.update(b, press(platform.DeviceIDJoypadA))
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return ge.page == geScreenPreview
	})
	if len(ge.previewArt.BG) == 0 || len(ge.previewArt.Wheel) == 0 {
		t.Fatalf("preview art = %+v", ge.previewArt)
	}

	// B walks back to the matches, A forward again.
	ge.update(b, press(platform.DeviceIDJoypadB))
	if ge.page != geScreenMatches {
		t.Fatalf("page = %v, want geScreenMatches after B", ge.page)
	}
	ge.update(b, press(platform.DeviceIDJoypadA))
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return ge.page == geScreenPreview
	})

	// X applies the match: art written, status scraped, back to the editor.
	ge.update(b, press(platform.DeviceIDJoypadX))
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return ge.page == geScreenEdit
	})
	mediaDir := library.SSMediaDir(roms, ge.game.System)
	for _, name := range []string{"Sonic.png", "Sonic_wheel.png"} {
		if !settings.FileExists(filepath.Join(mediaDir, name)) {
			t.Fatalf("%s was not applied", name)
		}
	}
	if got := library.LibraryRecord(roms, ge.game.System, ge.game.Title).ScrapeStatus; got != library.ScrapeStatusScraped {
		t.Fatalf("scrape status = %q, want scraped", got)
	}
}

// TestGameEditRescrapeBackToMenu covers the back walk: matches → editor, and a
// cancelled search keeps the user on the editor.
func TestGameEditRescrapeBackToMenu(t *testing.T) {
	b, ge, roms := gameEditFixture(t)
	scraper := rescrapeStub(t, roms)
	ge.scraper = scraper
	defer func() { _ = scraper.Close() }()

	ge.pages[geScreenEdit].sel = 2 // Rescrape row
	ge.update(b, press(platform.DeviceIDJoypadA))
	ge.kb.field.kb.buf = []rune("Custom query")
	ge.update(b, press(platform.DeviceIDJoypadStart))
	waitFor(t, 5*time.Second, func() bool {
		drainDispatch(b)
		return ge.page == geScreenMatches && !ge.searching
	})

	ge.update(b, press(platform.DeviceIDJoypadB))
	if ge.page != geScreenEdit || ge.kb != nil {
		t.Fatalf("page = %v kb = %v, want the editor", ge.page, ge.kb)
	}
}

// TestGameEditRescrapeRequiresSetup covers the setup prompt the rescrape
// flow raises when ScreenScraper or the network is missing: Ignore keeps the
// editor open, Set up leaves for the matching settings page.
func TestGameEditRescrapeRequiresSetup(t *testing.T) {
	b, ge, roms := gameEditFixture(t)
	var opened menuPage
	b.openMenu = func(p menuPage) { opened = p }

	// A build without developer credentials cannot scrape: Rescrape raises the
	// setup prompt instead of opening the keyboard.
	ge.pages[geScreenEdit].sel = 2
	ge.update(b, press(platform.DeviceIDJoypadA))
	if ge.kb != nil || ge.alert == nil {
		t.Fatalf("expected setup alert, kb=%v alert=%v", ge.kb, ge.alert)
	}
	if ge.alert.title != "Scraping not configured" || len(ge.alert.actions) != 2 ||
		ge.alert.actions[0] != "Set up" || ge.alert.actions[1] != "Ignore" {
		t.Fatalf("alert = %q %v", ge.alert.title, ge.alert.actions)
	}
	// Ignore closes the prompt and stays in the editor.
	ge.alert.sel = 1
	ge.update(b, press(platform.DeviceIDJoypadA))
	if ge.alert != nil || b.edit != ge {
		t.Fatalf("Ignore must close the alert and keep the editor, alert=%v edit=%v", ge.alert, b.edit)
	}
	// Set up leaves the editor for the credentials page.
	ge.update(b, press(platform.DeviceIDJoypadA))
	ge.update(b, press(platform.DeviceIDJoypadA))
	if ge.alert != nil || b.edit != nil || opened != pageScreenScraper {
		t.Fatalf("Set up: alert=%v edit=%v page=%v", ge.alert, b.edit, opened)
	}

	// With developer credentials in the build but no account entered, the
	// prompt still names the credentials page, now for the missing login.
	restore := library.StubScraperEnv("http://127.0.0.1", "http://127.0.0.1")
	defer restore()
	scraper := library.NewScraper(settings.NewSettingsStore(filepath.Join(t.TempDir(), "s.json")),
		platformtest.NewWiFi(), roms, nil, nil, nil)
	defer func() { _ = scraper.Close() }()
	ge.scraper = scraper
	b.edit = ge
	ge.alert = nil
	opened = 0
	ge.pages[geScreenEdit].sel = 2
	ge.update(b, press(platform.DeviceIDJoypadA))
	if ge.alert == nil || ge.alert.title != "Scraping not configured" || !strings.Contains(ge.alert.body, "login") {
		t.Fatalf("alert = %v, want the missing-login prompt", ge.alert)
	}
	ge.alert.sel = 0
	ge.update(b, press(platform.DeviceIDJoypadA))
	if ge.alert != nil || b.edit != nil || opened != pageScreenScraper {
		t.Fatalf("Set up: alert=%v edit=%v page=%v", ge.alert, b.edit, opened)
	}
}

func TestGameEditRescrapeNeedsNetwork(t *testing.T) {
	b, ge, roms := gameEditFixture(t)
	scraper := rescrapeStub(t, roms)
	ge.scraper = scraper
	defer func() { _ = scraper.Close() }()
	wifi := platformtest.NewWiFi()
	if err := wifi.SetPowered(false); err != nil {
		t.Fatalf("SetPowered: %v", err)
	}
	b.wifi = wifi
	var opened menuPage
	b.openMenu = func(p menuPage) { opened = p }

	ge.pages[geScreenEdit].sel = 2
	ge.update(b, press(platform.DeviceIDJoypadA))
	if ge.alert == nil || ge.alert.title != "No network" {
		t.Fatalf("alert = %v, want No network", ge.alert)
	}
	ge.alert.sel = 0
	ge.update(b, press(platform.DeviceIDJoypadA))
	if b.edit != nil || opened != pageWiFi {
		t.Fatalf("Set up: edit=%v page=%v, want the Wi-Fi page", b.edit, opened)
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
	mustWriteFile(t, filepath.Join(library.SSMediaDir(roms, "psx"), "Game.png"), "art")
	mustWriteFile(t, filepath.Join(root, "saves", "Game", "Game.st0"), "state")

	games, err := library.ScanROMs(roms)
	if err != nil {
		t.Fatalf("ScanROMs: %v", err)
	}
	if len(games) != 1 {
		t.Fatalf("games = %+v", games)
	}

	b := NewGameList(GameListConfig{Root: roms})
	t.Cleanup(func() { _ = b.Close() })
	ge := newGameEdit(b, games[0])
	b.edit = ge

	// Enter Delete and answer Cancel: nothing is removed.
	ge.pages[geScreenEdit].sel = len(ge.editItems()) - 1
	ge.update(b, press(platform.DeviceIDJoypadA))
	if ge.page != geScreenDelete {
		t.Fatalf("page = %v, want geScreenDelete", ge.page)
	}
	ge.update(b, 0)                               // release A before the next press
	ge.update(b, press(platform.DeviceIDJoypadA)) // Cancel is selected by default
	if ge.page != geScreenEdit {
		t.Fatalf("page = %v, want geScreenEdit after cancel", ge.page)
	}
	if !settings.FileExists(filepath.Join(psx, "Game (Disc 1).cue")) {
		t.Fatal("cancel deleted the game")
	}

	// Enter Delete and confirm.
	ge.update(b, 0) // release the cancel press
	ge.pages[geScreenEdit].sel = len(ge.editItems()) - 1
	ge.update(b, press(platform.DeviceIDJoypadA))
	ge.update(b, 0)
	ge.confirm.sel = 1
	ge.update(b, press(platform.DeviceIDJoypadA))
	if b.edit != nil {
		t.Fatal("flow still open after delete")
	}
	for _, name := range []string{
		"Game (Disc 1).cue", "Game (Disc 1).bin", "Game (Disc 2).cue", "Game (Disc 2).bin",
		filepath.Join(".info", "media", "Game.png"),
	} {
		if settings.FileExists(filepath.Join(psx, name)) {
			t.Errorf("%s survived deletion", name)
		}
	}
	if !settings.FileExists(filepath.Join(root, "saves", "Game", "Game.st0")) {
		t.Error("savestate was deleted")
	}

	drainDispatch(b)
	b.mu.RLock()
	count := len(b.games)
	b.mu.RUnlock()
	if count != 0 {
		t.Fatalf("list still holds %d games after delete", count)
	}
}

// rescrapeStub builds a scraper pointed at a stub ScreenScraper server whose
// search finds two matches and whose jeuInfos serves png art for the first.
func rescrapeStub(t *testing.T, romsDir string) *library.Scraper {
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
	t.Cleanup(library.StubScraperEnv(srvURL+"/api2/jeuInfos.php", srvURL+"/api2/jeuRecherche.php"))

	store := settings.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = store.Update(func(s *settings.Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})
	return library.NewScraper(store, platformtest.NewWiFi(), romsDir, nil, nil, nil)
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", d)
}

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			img.Set(x, y, color.RGBA{uint8(x * 30), uint8(y * 40), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}
