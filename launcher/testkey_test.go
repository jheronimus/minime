package main

import "testing"

func TestMenuKeyTesterLauncherOnly(t *testing.T) {
	m := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())
	m.Open(false, "")
	m.cur().cursor = 4 // Key Tester
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuResultNone || m.page != menuPageKeyTest {
		t.Fatalf("expected key tester page, page=%v act=%v", m.page, act)
	}
	// B is swallowed so the tester can report it; Start+Select quits.
	if act := m.updateKeyTest(1 << DeviceIDJoypadB); act != MenuResultNone || m.page != menuPageKeyTest {
		t.Fatalf("B must not leave the tester, page=%v act=%v", m.page, act)
	}
	if !m.CapturesInput() {
		t.Fatal("key tester must capture global input")
	}
	if act := m.updateKeyTest(1<<DeviceIDJoypadStart | 1<<DeviceIDJoypadSelect); act != MenuResultNone || m.page != menuPageMain {
		t.Fatalf("expected Start+Select back on main, page=%v act=%v", m.page, act)
	}

	// The tester is launcher-only: the in-game menu has no entry for it.
	m.Open(true, "Test")
	for _, it := range m.mainItems() {
		if it.id == menuItemKeyTest {
			t.Fatal("key tester must not appear in the in-game menu")
		}
	}
}
