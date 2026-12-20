// testkey.go is the key tester: the launcher-only page that draws the
// handheld's physical controls in their real positions and lights each one
// while it is held.
package shell

import (
	"image"
	"time"

	"github.com/jheronimus/minime/launcher/platform"

	"github.com/hajimehoshi/ebiten/v2"
)

// testKey is one keycap on the Key Tester page.
type testKey struct {
	label string
	bit   uint32
}

// testKeyPos places one keycap in the drawing: half is its column in
// half-keycap steps from the pad's left edge, row its line. Rounding to a half
// keeps a single key centered between two others, the way the hardware sits.
type testKeyPos struct {
	testKey
	half, row int
}

// testKeyHold is how long a keycap stays lit after its button is released. It
// only covers a tap that lands between two frames: the page follows the
// hardware, so this is a few frames rather than a visible pause.
const testKeyHold = 50 * time.Millisecond

// testKeys lays the pad out as the handheld holds it: shoulders on top, Menu
// centered above the d-pad, d-pad left and face buttons right, volume and the
// stick clicks below them, and Select and Start centered on the bottom row.
func (m *Menu) testKeys() []testKeyPos {
	keys := []testKeyPos{
		{testKey{"L1", 1 << platform.DeviceIDJoypadL}, 2, 0},
		{testKey{"L2", 1 << platform.DeviceIDJoypadL2}, 4, 0},
		{testKey{"R2", 1 << platform.DeviceIDJoypadR2}, 18, 0},
		{testKey{"R1", 1 << platform.DeviceIDJoypadR}, 20, 0},

		{testKey{"MENU", 1 << platform.ActionMenu}, 11, 1},

		// The font has no arrow glyphs, so drawKeyCap renders these as icons.
		{testKey{"▲", 1 << platform.DeviceIDJoypadUp}, 2, 2},
		{testKey{"X", 1 << platform.DeviceIDJoypadX}, 20, 2},

		{testKey{"◀", 1 << platform.DeviceIDJoypadLeft}, 0, 3},
		{testKey{"▶", 1 << platform.DeviceIDJoypadRight}, 4, 3},
		{testKey{"Y", 1 << platform.DeviceIDJoypadY}, 18, 3},
		{testKey{"A", 1 << platform.DeviceIDJoypadA}, 22, 3},

		{testKey{"▼", 1 << platform.DeviceIDJoypadDown}, 2, 4},
		{testKey{"B", 1 << platform.DeviceIDJoypadB}, 20, 4},

		{testKey{"VOL-", 1 << platform.ActionVolumeDown}, 0, 5},
		{testKey{"VOL+", 1 << platform.ActionVolumeUp}, 3, 5},

		// half orders the two keys inside the centered bottom group.
		{testKey{"SELECT", 1 << platform.DeviceIDJoypadSelect}, 0, testMetaRow},
		{testKey{"START", 1 << platform.DeviceIDJoypadStart}, 1, testMetaRow},
	}
	// Stick click buttons only exist on handhelds whose sticks click.
	if m.input != nil && m.input.HasSticks() {
		keys = append(keys,
			testKeyPos{testKey{"L3", 1 << platform.DeviceIDJoypadL3}, 18, 5},
			testKeyPos{testKey{"R3", 1 << platform.DeviceIDJoypadR3}, 20, 5},
		)
	}
	return keys
}

// Layout metrics: a keycap is 38 wide and 30 tall, one row from the next by
// testRowH, and a half column is half a keycap plus half the gap.
const (
	testKeyW    = 38
	testKeyH    = 30
	testRowH    = 44
	testKeyGap  = 8
	testHalfCol = (testKeyW + testKeyGap) / 2

	// testMetaRow is the bottom row, where Select and Start sit centered as one
	// group because their labels are wider than a keycap.
	testMetaRow = 6
)

// enterKeyTest opens the button tester, which exists only in launcher mode.
func (m *Menu) enterKeyTest() {
	m.lit = make(map[uint32]time.Time)
	m.enterPage(pageKeyTest)
}

// CapturesInput reports whether the open page swallows global shortcut input.
func (m *Menu) CapturesInput() bool {
	return m.open && m.page == int(pageKeyTest)
}

// trackKeys reads the physical button state for the tester. The page reports
// hardware, not navigation edges, so it reads the raw mask each frame and
// stamps every held button; a released one stays lit for testKeyHold.
func (m *Menu) trackKeys() {
	if m.input == nil {
		return
	}
	m.held = m.input.RawState()
	m.stampKeys(m.held)
}

// quitChordHeld reports whether Start and Select are down together, in either
// order. The chord is tested against the held state rather than one frame's
// presses: the menu is handed only edges, and two thumbs never land on the
// same frame.
func (m *Menu) quitChordHeld(pressed uint32) bool {
	mask := m.held | pressed
	return mask&(1<<platform.DeviceIDJoypadStart) != 0 && mask&(1<<platform.DeviceIDJoypadSelect) != 0
}

// stampKeys latches the buttons in held as lit as of now.
func (m *Menu) stampKeys(held uint32) {
	now := time.Now()
	for _, k := range m.testKeys() {
		if held&k.bit != 0 {
			m.lit[k.bit] = now
		}
	}
}

// keyLit reports whether a keycap is lit: held now, or released within the
// last testKeyHold.
func (m *Menu) keyLit(bit uint32) bool {
	at, ok := m.lit[bit]
	return ok && time.Since(at) < testKeyHold
}

// testKeyRect places one keycap inside content. The pad is centered as a
// whole: 22 half-columns of pitch plus the last keycap, which is where the
// right-hand column lands.
func testKeyRect(content image.Rectangle, k testKeyPos) image.Rectangle {
	const (
		padW = 22*testHalfCol + testKeyW
		padH = testMetaRow*testRowH + testKeyH
	)
	left := content.Min.X + (content.Dx()-padW)/2
	top := content.Min.Y + (content.Dy()-padH)/2
	y := top + k.row*testRowH
	w, x := testKeyW, left+k.half*testHalfCol

	if k.row == testMetaRow {
		// Select and Start are centered as one group, half picking the member.
		selectW, startW := keyCapWidth("SELECT"), keyCapWidth("START")
		x = left + (padW-selectW-testKeyGap-startW)/2
		if k.half == 1 {
			x += selectW + testKeyGap
		}
		w = keyCapWidth(k.label)
	}
	return image.Rect(x, y, x+w, y+testKeyH)
}

// drawKeyTest paints the pad in place of the page's rows.
func (m *Menu) drawKeyTest(dst *ebiten.Image, content image.Rectangle) {
	for _, k := range m.testKeys() {
		drawKeyCap(dst, testKeyRect(content, k), k.label, m.keyLit(k.bit))
	}
}
