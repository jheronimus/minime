package shell

import (
	"testing"

	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/platform/platformtest"
)

func TestMenuKeyTesterLauncherOnly(t *testing.T) {
	m := NewMenu(nil, nil, nil, platformtest.NewWiFi(), platformtest.NewBluetooth(), nil, nil, nil, nil)
	m.Open(false, "")
	m.Cur().sel = idxOf(m.mainItems(), "Interface")
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != signalNone || m.page != int(pageInterface) {
		t.Fatalf("expected interface page, page=%v act=%v", m.page, act)
	}
	m.Cur().sel = idxOf(m.interfaceItems(), "Key tester")
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != signalNone || m.page != int(pageKeyTest) {
		t.Fatalf("expected key tester page, page=%v act=%v", m.page, act)
	}
	// B is swallowed so the tester can report it; Start+Select quits.
	if act := m.Update(press(platform.DeviceIDJoypadB)); act != signalNone || m.page != int(pageKeyTest) {
		t.Fatalf("B must not leave the tester, page=%v act=%v", m.page, act)
	}
	if !m.CapturesInput() {
		t.Fatal("key tester must capture global input")
	}
	if act := m.Update(press(platform.DeviceIDJoypadStart) | press(platform.DeviceIDJoypadSelect)); act != signalNone || m.page != int(pageInterface) {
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
