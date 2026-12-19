// testkey.go is the key tester: the launcher-only page that reports every
// physical button's pressed state.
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

// testGroups lists every physical button grouped by where it sits on the
// handheld. Pressed state comes from the same raw mask the input service
// dispatches shortcuts from.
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

// enterKeyTest opens the button tester, which exists only in launcher mode.
func (m *Menu) enterKeyTest() { m.enterPage(pageKeyTest) }

// CapturesInput reports whether the open page swallows global shortcut input.
func (m *Menu) CapturesInput() bool {
	return m.open && m.page == int(pageKeyTest)
}

// drawKeyTest paints the key matrix in place of the page's rows.
func (m *Menu) drawKeyTest(dst *ebiten.Image, content image.Rectangle) {
	for i, g := range m.testGroups() {
		r := image.Rect(content.Min.X, content.Min.Y+i*testRowH, content.Max.X, content.Min.Y+(i+1)*testRowH)
		DrawText(dst, g.label, float64(r.Min.X+16), float64(vcenterY(r.Min.Y, r.Dy(), textSmall, weightRegular)),
			TextOptions{Size: textSmall, Color: theme.textMuted})
		x := r.Min.X + 150
		y := r.Min.Y + (r.Dy()-30)/2
		for _, k := range g.keys {
			kw := keyCapWidthOf(k.label)
			drawKeyCap(dst, image.Rect(x, y, x+kw, y+30), k.label, m.mask&k.bit != 0)
			x += kw + 8
		}
	}
}

// keyCapWidthOf sizes one keycap for its label.
func keyCapWidthOf(label string) int {
	if _, ok := keyCapArrows[label]; ok {
		return 38
	}
	return max(38, int(TextWidth(label, textTiny, weightSemiBold))+18)
}
