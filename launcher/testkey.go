// testkey.go is the key tester: the launcher-only page that reports every
// physical button's pressed state, grouped MinUI-minput style. It renders
// through ui.go's primitives and swallows global shortcut input while open.

package main

import (
	"image"

	"github.com/hajimehoshi/ebiten/v2"
)

// testKey is one keycap on the Key Tester page.
type testKey struct {
	label string
	bit   uint32
}

// testGroups mirrors MinUI's minput layout: every physical button grouped by
// where it sits on the handheld. Pressed state comes from the same raw mask
// the input service dispatches shortcuts from. L3/R3 only appear when the
// board actually has clickable sticks.
func (m *Menu) testGroups() []struct {
	label string
	keys  []testKey
} {
	groups := []struct {
		label string
		keys  []testKey
	}{
		{"Left", []testKey{{"L1", 1 << DeviceIDJoypadL}, {"L2", 1 << DeviceIDJoypadL2}}},
		{"Right", []testKey{{"R1", 1 << DeviceIDJoypadR}, {"R2", 1 << DeviceIDJoypadR2}}},
		// The font has no arrow glyphs, so drawKeyCap renders these as icons.
		{"D-pad", []testKey{{"▲", 1 << DeviceIDJoypadUp}, {"▼", 1 << DeviceIDJoypadDown}, {"◀", 1 << DeviceIDJoypadLeft}, {"▶", 1 << DeviceIDJoypadRight}}},
		{"Face", []testKey{{"X", 1 << DeviceIDJoypadX}, {"B", 1 << DeviceIDJoypadB}, {"Y", 1 << DeviceIDJoypadY}, {"A", 1 << DeviceIDJoypadA}}},
		{"Volume", []testKey{{"VOL-", 1 << ActionVolumeDown}, {"VOL+", 1 << ActionVolumeUp}}},
		{"System", []testKey{{"MENU", 1 << ActionMenu}}},
		{"Meta", []testKey{{"SELECT", 1 << DeviceIDJoypadSelect}, {"START", 1 << DeviceIDJoypadStart}}},
	}
	if m.input != nil && m.input.HasSticks() {
		groups = append(groups, struct {
			label string
			keys  []testKey
		}{"Sticks", []testKey{{"L3", 1 << DeviceIDJoypadL3}, {"R3", 1 << DeviceIDJoypadR3}}})
	}
	return groups
}

const testRowH = 34

// enterKeyTest opens the button tester, which exists only in launcher mode.
// While it is open the app stops dispatching global shortcuts, so system keys
// such as B or MENU cannot leave the launcher behind the tester's back.
func (m *Menu) enterKeyTest() {
	m.enterPage(menuPageKeyTest)
}

// CapturesInput reports whether the open page swallows global shortcut input.
func (m *Menu) CapturesInput() bool {
	return m.open && m.page == menuPageKeyTest
}

func (m *Menu) updateKeyTest(pressed uint32) MenuAction {
	// Start+Select is the only way out; B and every other system chord are
	// deliberately ignored so the tester can report them.
	if pressed&(1<<DeviceIDJoypadStart) != 0 && pressed&(1<<DeviceIDJoypadSelect) != 0 {
		m.backToParent()
	}
	return MenuActionNone
}

func (m *Menu) drawKeyTest(screen *ebiten.Image, w, h int) {
	content := m.drawScreen(screen, w, h)
	raw := m.currentMask()
	for i, g := range m.testGroups() {
		r := image.Rect(content.Min.X, content.Min.Y+i*testRowH, content.Max.X, content.Min.Y+(i+1)*testRowH)
		drawText(screen, g.label, float64(r.Min.X+16), float64(vcenterY(r.Min.Y, r.Dy(), textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: theme.menuTextMuted})
		x := r.Min.X + 150
		y := r.Min.Y + (r.Dy()-30)/2
		for _, k := range g.keys {
			kw := keyCapWidth(k.label)
			drawKeyCap(screen, image.Rect(x, y, x+kw, y+30), k.label, raw&k.bit != 0)
			x += kw + 8
		}
	}
}
