package main

import "testing"

func TestMenuKeyTesterLauncherOnly(t *testing.T) {
	m := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})
	m.Open(false, "")
	m.cur().cursor = 2 // Interface
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuResultNone || m.page != menuPageInterface {
		t.Fatalf("expected interface page, page=%v act=%v", m.page, act)
	}
	m.cur().cursor = 3 // Key Tester, below Theme, Interface Sounds and Scraper account
	if act := m.updateInterface(1 << DeviceIDJoypadA); act != MenuResultNone || m.page != menuPageKeyTest {
		t.Fatalf("expected key tester page, page=%v act=%v", m.page, act)
	}
	// B is swallowed so the tester can report it; Start+Select quits.
	if act := m.updateKeyTest(1 << DeviceIDJoypadB); act != MenuResultNone || m.page != menuPageKeyTest {
		t.Fatalf("B must not leave the tester, page=%v act=%v", m.page, act)
	}
	if !m.CapturesInput() {
		t.Fatal("key tester must capture global input")
	}
	if act := m.updateKeyTest(1<<DeviceIDJoypadStart | 1<<DeviceIDJoypadSelect); act != MenuResultNone || m.page != menuPageInterface {
		t.Fatalf("expected Start+Select back on Interface, page=%v act=%v", m.page, act)
	}

	// The tester is launcher-only: the in-game menu has no entry for it, and
	// the Interface page it now lives on is not reachable from a game.
	m.Open(true, "Test")
	for _, it := range m.mainItems() {
		if it.id == menuItemInterface || it.id == menuItemKeyTest {
			t.Fatal("key tester must not appear in the in-game menu")
		}
	}
}
