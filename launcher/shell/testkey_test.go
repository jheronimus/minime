package shell

import (
	"testing"

	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/platformtest"
)

func TestMenuKeyTesterLauncherOnly(t *testing.T) {
	m := NewMenu(nil, nil, platformtest.NewWiFi(), platformtest.NewBluetooth(), nil, nil, nil, nil)
	m.Open(false, "")
	m.cur().sel = 2 // Interface
	if act := m.updateMain(1 << platform.DeviceIDJoypadA); act != signalNone || m.page != menuPageInterface {
		t.Fatalf("expected interface page, page=%v act=%v", m.page, act)
	}
	m.cur().sel = 3 // Key tester, below Theme, Interface sounds and game.Scraper account
	if act := m.updateInterface(1 << platform.DeviceIDJoypadA); act != signalNone || m.page != menuPageKeyTest {
		t.Fatalf("expected key tester page, page=%v act=%v", m.page, act)
	}
	// B is swallowed so the tester can report it; Start+Select quits.
	if act := m.updateKeyTest(1 << platform.DeviceIDJoypadB); act != signalNone || m.page != menuPageKeyTest {
		t.Fatalf("B must not leave the tester, page=%v act=%v", m.page, act)
	}
	if !m.CapturesInput() {
		t.Fatal("key tester must capture global input")
	}
	if act := m.updateKeyTest(1<<platform.DeviceIDJoypadStart | 1<<platform.DeviceIDJoypadSelect); act != signalNone || m.page != menuPageInterface {
		t.Fatalf("expected Start+Select back on Interface, page=%v act=%v", m.page, act)
	}

	// The tester is launcher-only: the in-game menu has no entry for it, and
	// the Interface page it now lives on is not reachable from a game.
	m.Open(true, "Test")
	for _, it := range m.mainItems() {
		if it.name == "Interface" || it.name == "Key tester" {
			t.Fatal("key tester must not appear in the in-game menu")
		}
	}
}
