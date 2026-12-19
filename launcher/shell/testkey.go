// testkey.go is the key tester: the launcher-only page that reports every physical button's pressed state
package shell

import (
	"image"

	"github.com/jheronimus/minime/launcher/platform"

	"github.com/hajimehoshi/ebiten/v2"
)

// testKey is one keycap on the Key Tester page.
type testKey struct {
	label string
	bit   uint32
}

// every physical button grouped by where it sits on the handheld. Pressed state comes from the same raw mask the input service dispatches shortcuts from. L3/R3 only appear when the board actually has clickable sticks.
func (m *Menu) testGroups() []struct {
	label string
	keys  []testKey
} {
	groups := []struct {
		label string
		keys  []testKey
	}{
		{"Left", []testKey{{"L1", 1 << platform.DeviceIDJoypadL}, {"L2", 1 << platform.DeviceIDJoypadL2}}},
		{"Right", []testKey{{"R1", 1 << platform.DeviceIDJoypadR}, {"R2", 1 << platform.DeviceIDJoypadR2}}},
		// The font has no arrow glyphs, so drawKeyCap renders these as icons.
		{"D-pad", []testKey{{"▲", 1 << platform.DeviceIDJoypadUp}, {"▼", 1 << platform.DeviceIDJoypadDown}, {"◀", 1 << platform.DeviceIDJoypadLeft}, {"▶", 1 << platform.DeviceIDJoypadRight}}},
		{"Face", []testKey{{"X", 1 << platform.DeviceIDJoypadX}, {"B", 1 << platform.DeviceIDJoypadB}, {"Y", 1 << platform.DeviceIDJoypadY}, {"A", 1 << platform.DeviceIDJoypadA}}},
		{"Volume", []testKey{{"VOL-", 1 << platform.ActionVolumeDown}, {"VOL+", 1 << platform.ActionVolumeUp}}},
		{"System", []testKey{{"MENU", 1 << platform.ActionMenu}}},
		{"Meta", []testKey{{"SELECT", 1 << platform.DeviceIDJoypadSelect}, {"START", 1 << platform.DeviceIDJoypadStart}}},
	}
	if m.input != nil && m.input.HasSticks() {
		groups = append(groups, struct {
			label string
			keys  []testKey
		}{"Sticks", []testKey{{"L3", 1 << platform.DeviceIDJoypadL3}, {"R3", 1 << platform.DeviceIDJoypadR3}}})
	}
	return groups
}

const testRowH = 34

// enterKeyTest opens the button tester, which exists only in launcher mode. While it is open the app stops dispatching global shortcuts, so system keys such as B or MENU cannot leave the launcher behind the tester's back.
func (m *Menu) enterKeyTest() {
	m.enterPage(menuPageKeyTest)
}

// CapturesInput reports whether the open page swallows global shortcut input.
func (m *Menu) CapturesInput() bool {
	return m.open && m.page == menuPageKeyTest
}

func (m *Menu) updateKeyTest(pressed uint32) Signal {
	// Start+Select is the only way out; B and every other system chord are
	// deliberately ignored so the tester can report them.
	if pressed&(1<<platform.DeviceIDJoypadStart) != 0 && pressed&(1<<platform.DeviceIDJoypadSelect) != 0 {
		m.backToParent()
	}
	return signalNone
}

// keyTestExtra paints the key matrix in place of the page's rows.
func (m *Menu) keyTestExtra(screen *ebiten.Image, content image.Rectangle) {
	raw := m.currentMask()
	for i, g := range m.testGroups() {
		r := image.Rect(content.Min.X, content.Min.Y+i*testRowH, content.Max.X, content.Min.Y+(i+1)*testRowH)
		DrawText(screen, g.label, float64(r.Min.X+16), float64(vcenterY(r.Min.Y, r.Dy(), textSmall, weightRegular)),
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
