// shell_test.go covers the launcher's frame-present decision and the one
// invariant every page shares: each page of the menus map draws without a
// panic, whatever its state.
package shell

import (
	"testing"

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/platform/platformtest"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/jheronimus/minime/launcher/library"
)

// TestChromeDrivesPresentOnChange pins the rule that replaced the domains'
// publish counters: the tray is compared against what is on screen, so only a
// real change asks for a presented frame.
func TestChromeDrivesPresentOnChange(t *testing.T) {
	wifi := platformtest.NewWiFi()
	s := &Shell{wifi: wifi}

	s.chrome = s.chromeStatus()
	// Nothing is on screen yet, so the first painted tray differs.
	if s.chrome == s.chromeShown {
		t.Fatal("a fresh shell should report the tray as changed")
	}

	s.chromeShown = s.chrome
	s.chrome = s.chromeStatus()
	if s.chrome != s.chromeShown {
		t.Fatal("an unchanged tray must not ask for a frame")
	}

	// A Wi-Fi state change reaches the tray without any domain publishing a
	// counter: the shell reads what the domain already exposes. The stub seeds
	// a connection, so dropping it is the change.
	if !s.chrome.WiFi {
		t.Fatal("tray should start with the stub's seeded connection")
	}
	wifi.DropConnection()

	s.chrome = s.chromeStatus()
	if s.chrome == s.chromeShown {
		t.Fatal("a dropped connection should change the tray")
	}
	if s.chrome.WiFi {
		t.Fatal("tray should show Wi-Fi as disconnected")
	}
}

// TestMenuDrawsEveryPage walks the menus map and draws each page in the state a
// player reaches it in: the launcher pages, the in-game pages with a session
// bound, the key tester, and the option pages with a core exposing options.
// Every page must paint its rows and its own chrome without panicking.
func TestMenuDrawsEveryPage(t *testing.T) {
	backend := &stubRun{
		options: []game.CoreOption{
			{Key: "region", Label: "Region", Default: "auto", Value: "auto", Description: "The console region.",
				Choices: []game.CoreOptionChoice{{Value: "auto", Label: "Auto"}, {Value: "pal", Label: "PAL"}}},
		},
		effects: game.NewScreen(nil, "gba", 640, 480, true),
		slots:   []library.Save{{Slot: 0}},
		discs:   2,
	}
	m := NewMenu(nil, platformtest.NewWiFi(), platformtest.NewBluetooth(), nil, nil, nil, nil)
	m.BindRun(backend)
	dst := ebiten.NewImage(640, 480)

	for p := range menus {
		for _, inGame := range []bool{false, true} {
			m.Open(inGame, "Super Mario")
			m.page = p
			m.Draw(dst)
		}
	}

	// The option pages paint the focused option's help band.
	m.Open(true, "Test")
	m.enterGameSettings()
	m.Draw(dst)
	if m.Cur().footer.Text != "The console region." {
		t.Fatalf("option help = %q, want the focused option's description", m.Cur().footer.Text)
	}

	// A dialog over a page paints after it.
	m.Open(false, "")
	m.dlg = NewDialog("Switch disc", "", "Disc 1 · Inserted", "Disc 2")
	m.Draw(dst)

	// The game list paints an empty library and a populated one.
	list := NewGameList(GameListConfig{Root: t.TempDir()})
	defer func() { _ = list.Close() }()
	list.Draw(dst, true)
	list.games = []library.Game{{Title: "Sonic", System: "gba"}}
	if !list.Draw(dst, true) {
		t.Fatal("a populated list must paint")
	}
}
