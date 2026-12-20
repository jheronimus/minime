package shell

import (
	"image"
	"testing"
	"time"

	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/platform/platformtest"
)

// TestKeyTesterHoldsLit pins the latch: a keycap stays lit while its button is
// held and for a short while after release, so it cannot flicker on a pad that
// repeats or drops frames.
func TestKeyTesterHoldsLit(t *testing.T) {
	m := newTestMenu()
	m.Open(false, "")
	m.enterKeyTest()

	m.stampKeys(press(platform.DeviceIDJoypadA))
	if !m.keyLit(1 << platform.DeviceIDJoypadA) {
		t.Fatal("held key must be lit")
	}
	// A released key stays lit through the hold window, then goes dark.
	m.stampKeys(0)
	if !m.keyLit(1 << platform.DeviceIDJoypadA) {
		t.Fatal("released key must stay lit for testKeyHold")
	}
	m.lit[1<<platform.DeviceIDJoypadA] = time.Now().Add(-testKeyHold - time.Millisecond)
	if m.keyLit(1 << platform.DeviceIDJoypadA) {
		t.Fatal("key still lit after the hold window")
	}

	// The layout puts the shoulders on top and the face diamond on the right.
	pos := map[string]testKeyPos{}
	for _, k := range m.testKeys() {
		pos[k.label] = k
	}
	if pos["L1"].row != pos["R1"].row || pos["L1"].half >= pos["R1"].half {
		t.Fatalf("shoulders not on one top row: L1=%+v R1=%+v", pos["L1"], pos["R1"])
	}
	if !(pos["X"].row < pos["Y"].row && pos["Y"].row < pos["B"].row) || pos["X"].half <= pos["Y"].half {
		t.Fatalf("face buttons not in a diamond: %+v", pos)
	}

	// Select and Start share the centered bottom row, below the volume keys.
	selectPos, startPos := pos["SELECT"], pos["START"]
	if selectPos.row != startPos.row || selectPos.row <= pos["VOL-"].row {
		t.Fatalf("Select/Start must be on the bottom row below volume: %+v", pos)
	}

	// The labels are wider than the slots, so adjacent keycaps on one line must
	// not overlap, and the whole pad must stay on the page.
	content := image.Rect(28, 64, 612, 416)
	rects := map[string]image.Rectangle{}
	for _, k := range m.testKeys() {
		r := testKeyRect(content, k)
		if !r.In(content) {
			t.Fatalf("%s keycap %v leaves the page %v", k.label, r, content)
		}
		for label, prev := range rects {
			if r.Overlaps(prev) {
				t.Fatalf("%s overlaps %s: %v / %v", k.label, label, r, prev)
			}
		}
		rects[k.label] = r
	}
}

func TestMenuKeyTesterLauncherOnly(t *testing.T) {
	m := NewMenu(nil, platformtest.NewWiFi(), platformtest.NewBluetooth(), nil, nil, nil, nil)
	m.Open(false, "")
	m.Cur().sel = idxOf(m.mainItems(), "Interface")
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != signalNone || m.page != int(pageInterface) {
		t.Fatalf("expected interface page, page=%v act=%v", m.page, act)
	}
	m.Cur().sel = idxOf(m.interfaceItems(), "Key tester")
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != signalNone || m.page != int(pageKeyTest) {
		t.Fatalf("expected key tester page, page=%v act=%v", m.page, act)
	}
	// B is swallowed so the tester can report it; Start+Select quits. Two
	// thumbs never land on one frame, so the chord is held across two polls.
	if act := m.Update(press(platform.DeviceIDJoypadB)); act != signalNone || m.page != int(pageKeyTest) {
		t.Fatalf("B must not leave the tester, page=%v act=%v", m.page, act)
	}
	if !m.CapturesInput() {
		t.Fatal("key tester must capture global input")
	}
	if act := m.Update(press(platform.DeviceIDJoypadStart) | press(platform.DeviceIDJoypadSelect)); act != signalNone || m.page != int(pageInterface) {
		t.Fatalf("expected Start+Select back on Interface, page=%v act=%v", m.page, act)
	}

	// Two thumbs never land on one frame, so either key held on its own frame
	// must still complete the chord.
	m.Cur().sel = idxOf(m.interfaceItems(), "Key tester")
	m.Update(press(platform.DeviceIDJoypadA))
	m.held = press(platform.DeviceIDJoypadStart)
	if act := m.Update(press(platform.DeviceIDJoypadSelect)); act != signalNone || m.page != int(pageInterface) {
		t.Fatalf("Start then Select must quit, page=%v act=%v", m.page, act)
	}
	m.Cur().sel = idxOf(m.interfaceItems(), "Key tester")
	m.Update(press(platform.DeviceIDJoypadA))
	m.held = press(platform.DeviceIDJoypadSelect)
	if act := m.Update(press(platform.DeviceIDJoypadStart)); act != signalNone || m.page != int(pageInterface) {
		t.Fatalf("Select then Start must quit, page=%v act=%v", m.page, act)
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
