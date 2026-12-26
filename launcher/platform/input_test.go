package platform

import (
	"testing"
	"time"
)

// TestExternalSchemeChords covers the external-pad scheme: Select replaces the missing Menu button, so Select+X opens the menu and every Menu combo becomes a Select combo.
func TestExternalSchemeChords(t *testing.T) {
	const (
		keySelect = 314 // BTN_SELECT
		keyX      = 307 // BTN_NORTH, top face (label X)
		keyA      = 305 // BTN_EAST, right face (label A)
		keyUp     = 544 // BTN_DPAD_UP
	)
	tests := []struct {
		name string
		seq  []inputEvent
		want []ShortcutAction
	}{
		{
			name: "select+x opens menu",
			seq:  []inputEvent{evKeyPress(keySelect), evKeyPress(keyX), evKeyRelease(keyX), evKeyRelease(keySelect)},
			want: []ShortcutAction{ShortcutMenu},
		},
		{
			name: "select+a pauses",
			seq:  []inputEvent{evKeyPress(keySelect), evKeyPress(keyA), evKeyRelease(keyA), evKeyRelease(keySelect)},
			want: []ShortcutAction{ShortcutPause},
		},
		{
			name: "select+up previous slot",
			seq:  []inputEvent{evKeyPress(keySelect), evKeyPress(keyUp), evKeyRelease(keyUp), evKeyRelease(keySelect)},
			want: []ShortcutAction{ShortcutPrevSaveSlot},
		},
		{
			name: "select alone does not open menu",
			seq:  []inputEvent{evKeyPress(keySelect), evKeyRelease(keySelect)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := NewInputService(nil)
			defer func() { _ = input.Close() }()
			n := &inputNode{external: true, scheme: SchemeExternal, port: 1, stop: make(chan struct{})}
			for _, ev := range tt.seq {
				input.processNodeEvent(n, ev)
			}
			got := drainShortcuts(input)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
			if n.mask.Load() != 0 {
				t.Fatalf("controller mask left stuck at %#x", n.mask.Load())
			}
		})
	}
}

// TestExternalLayout pins the whole external-pad mapping: faces, shoulders,
// Select/Start and the stick clicks. Bluetooth pads in XInput mode report their
// own DirectInput block, one group up from the layout a real external pad sends.
func TestExternalLayout(t *testing.T) {
	input := NewInputService(nil)
	defer func() { _ = input.Close() }()
	n := &inputNode{external: true, scheme: SchemeExternal, port: 1, stop: make(chan struct{})}
	want := map[uint16]uint32{
		305: DeviceIDJoypadA,      // BTN_EAST
		304: DeviceIDJoypadB,      // BTN_SOUTH
		307: DeviceIDJoypadX,      // BTN_NORTH
		306: DeviceIDJoypadY,      // BTN_C
		308: DeviceIDJoypadL,      // BTN_WEST
		309: DeviceIDJoypadR,      // BTN_Z
		310: DeviceIDJoypadSelect, // BTN_TL
		311: DeviceIDJoypadStart,  // BTN_TR
		312: DeviceIDJoypadL3,     // BTN_TL2
		313: DeviceIDJoypadR3,     // BTN_TR2
	}
	for code, btn := range want {
		input.processNodeEvent(n, evKeyPress(code))
		if n.mask.Load()&(1<<btn) == 0 {
			t.Errorf("code %d did not set bit %d (mask %#x)", code, btn, n.mask.Load())
		}
		input.processNodeEvent(n, evKeyRelease(code))
		if n.mask.Load() != 0 {
			t.Errorf("code %d left mask stuck at %#x", code, n.mask.Load())
		}
	}
}

// TestExternalAnalogTriggers covers pads whose L2/R2 are ABS_Z/ABS_RZ axes with
// no key event at all: they must set the L2/R2 bits past half travel.
func TestExternalAnalogTriggers(t *testing.T) {
	input := NewInputService(nil)
	defer func() { _ = input.Close() }()
	n := &inputNode{external: true, scheme: SchemeExternal, port: 1, stop: make(chan struct{})}
	axis := func(code uint16, v int32) inputEvent { return inputEvent{Type: evAbs, Code: code, Value: v} }

	input.processNodeEvent(n, axis(absZ, 200))
	if n.mask.Load()|n.trig.Load() != 0 {
		t.Fatalf("below threshold set %#x", n.buttons())
	}
	input.processNodeEvent(n, axis(absZ, 1023))
	if n.trig.Load()&(1<<DeviceIDJoypadL2) == 0 {
		t.Fatalf("ABS_Z full travel did not set L2: %#x", n.trig.Load())
	}
	input.processNodeEvent(n, axis(absRZ, 700))
	if n.trig.Load()&(1<<DeviceIDJoypadR2) == 0 {
		t.Fatalf("ABS_RZ half travel did not set R2: %#x", n.trig.Load())
	}
	input.processNodeEvent(n, axis(absZ, 0))
	input.processNodeEvent(n, axis(absRZ, 0))
	if n.buttons() != 0 {
		t.Fatalf("triggers left stuck at %#x", n.buttons())
	}
}

// TestExternalHatDpad covers pads that report the d-pad as an ABS_HAT0 axis pair
// instead of BTN_DPAD keys, which is how Bluetooth HID pads describe it. The
// axis events used to be dropped, leaving the pad unable to move the cursor at
// all while its buttons still worked.
func TestExternalHatDpad(t *testing.T) {
	hat := func(code uint16, value int32) inputEvent {
		return inputEvent{Type: evAbs, Code: code, Value: value}
	}
	const (
		up, down = uint32(DeviceIDJoypadUp), uint32(DeviceIDJoypadDown)
		left     = uint32(DeviceIDJoypadLeft)
		right    = uint32(DeviceIDJoypadRight)
	)
	tests := []struct {
		name string
		ev   inputEvent
		want uint32
	}{
		{"hat left", hat(absHat0X, -1), 1 << left},
		{"hat right", hat(absHat0X, 1), 1 << right},
		{"hat up", hat(absHat0Y, -1), 1 << up},
		{"hat down", hat(absHat0Y, 1), 1 << down},
		{"centre clears", hat(absHat0X, 0), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := NewInputService(nil)
			defer func() { _ = input.Close() }()
			n := registerTestNode(input, &inputNode{external: true, scheme: SchemeExternal, port: 1})
			if tt.name != "centre clears" {
				// Start from the opposite side so centring has something to clear.
				input.processNodeEvent(n, hat(tt.ev.Code, -tt.ev.Value))
			}
			input.processNodeEvent(n, tt.ev)
			if got := n.dpad.Load(); got != tt.want {
				t.Fatalf("dpad = %#x, want %#x", got, tt.want)
			}
			// The directions must reach the launcher's raw state and the player
			// port the core reads, not just the node.
			if got := input.RawState(); got != tt.want {
				t.Fatalf("RawState = %#x, want %#x", got, tt.want)
			}
			input.Publish()
			// The pad claims port 1, so the handheld's port 0 stays empty and
			// the pad's own port is where its directions must land.
			if got := input.StateForPort(1); got != uint16(tt.want) {
				t.Fatalf("StateForPort(1) = %#x, want %#x", got, uint16(tt.want))
			}
		})
	}
}

// TestExternalHatDpadDiagonals keeps both directions of a diagonal press, and a
// full release clears them.
func TestExternalHatDpadDiagonals(t *testing.T) {
	hat := func(code uint16, value int32) inputEvent {
		return inputEvent{Type: evAbs, Code: code, Value: value}
	}
	input := NewInputService(nil)
	defer func() { _ = input.Close() }()
	n := registerTestNode(input, &inputNode{external: true, scheme: SchemeExternal, port: 1})
	input.processNodeEvent(n, hat(absHat0X, 1))
	input.processNodeEvent(n, hat(absHat0Y, 1))
	want := uint32(1)<<DeviceIDJoypadRight | 1<<DeviceIDJoypadDown
	if got := input.RawState(); got != want {
		t.Fatalf("diagonal RawState = %#x, want %#x", got, want)
	}
	input.processNodeEvent(n, hat(absHat0X, 0))
	input.processNodeEvent(n, hat(absHat0Y, 0))
	if got := input.RawState(); got != 0 {
		t.Fatalf("released RawState = %#x, want 0", got)
	}
}

// TestExternalHatDpadChords keeps hat directions in the chord matcher: with the
// menu key held they step save slots instead of moving the cursor, matching the
// built-in controls' BTN_DPAD keys.
func TestExternalHatDpadChords(t *testing.T) {
	input := NewInputService(nil)
	defer func() { _ = input.Close() }()
	n := registerTestNode(input, &inputNode{external: true, scheme: SchemeExternal, port: 1})
	input.processNodeEvent(n, evKeyPress(keyMenuAlt))
	input.processNodeEvent(n, inputEvent{Type: evAbs, Code: absHat0Y, Value: 1})
	input.processNodeEvent(n, inputEvent{Type: evAbs, Code: absHat0Y, Value: 0})
	input.processNodeEvent(n, evKeyRelease(keyMenuAlt))
	got := drainShortcuts(input)
	if len(got) != 1 || got[0] != ShortcutNextSaveSlot {
		t.Fatalf("got %v, want [%v]", got, ShortcutNextSaveSlot)
	}
}

// TestExternalMenuKey covers pads that expose a menu key instead of BTN_SELECT, as
// the 8BitDo family does. KEY_MENU used to be deleted from the external-pad
// table, so the menu chord never fired.
func TestExternalMenuKey(t *testing.T) {
	input := NewInputService(nil)
	defer func() { _ = input.Close() }()
	n := registerTestNode(input, &inputNode{external: true, scheme: SchemeExternal, port: 1})
	input.processNodeEvent(n, evKeyPress(keyMenuAlt))
	input.processNodeEvent(n, evKeyRelease(keyMenuAlt))
	if got := drainShortcuts(input); len(got) != 1 || got[0] != ShortcutMenu {
		t.Fatalf("got %v, want [%v]", got, ShortcutMenu)
	}
}

// TestDefaultShortcutTable pins the documented default chords. The table is the single source of truth for shortcuts, so any accidental rebind shows up here.
func TestDefaultShortcutTable(t *testing.T) {
	want := map[ShortcutAction]uint32{
		ShortcutMenu:           1 << ActionMenu,
		ShortcutFastForward:    1<<ActionMenu | 1<<DeviceIDJoypadR,
		ShortcutSaveState:      1<<ActionMenu | 1<<DeviceIDJoypadR2,
		ShortcutLoadState:      1<<ActionMenu | 1<<DeviceIDJoypadL2,
		ShortcutRewind:         1<<ActionMenu | 1<<DeviceIDJoypadL,
		ShortcutNextSaveSlot:   1<<ActionMenu | 1<<DeviceIDJoypadDown,
		ShortcutPrevSaveSlot:   1<<ActionMenu | 1<<DeviceIDJoypadUp,
		ShortcutToggleFPS:      1<<ActionMenu | 1<<DeviceIDJoypadY,
		ShortcutPause:          1<<ActionMenu | 1<<DeviceIDJoypadA,
		ShortcutScreenshot:     1<<ActionMenu | 1<<DeviceIDJoypadB,
		ShortcutVolumeUp:       1 << ActionVolumeUp,
		ShortcutVolumeDown:     1 << ActionVolumeDown,
		ShortcutBrightnessUp:   1<<ActionMenu | 1<<ActionVolumeUp,
		ShortcutBrightnessDown: 1<<ActionMenu | 1<<ActionVolumeDown,
	}
	if len(defaultShortcuts) != len(want) {
		t.Fatalf("expected %d shortcuts, got %d", len(want), len(defaultShortcuts))
	}
	for _, s := range defaultShortcuts {
		if got, ok := want[s.Action]; !ok {
			t.Errorf("unexpected shortcut %q", s.Label)
		} else if s.Chord != got {
			t.Errorf("%s chord = %#x, want %#x", s.Label, s.Chord, got)
		}
	}
}

// TestSynDroppedReleasesLostKeys covers the stuck-button bug: when the kernel
// drops a batch of events, a key-up can be in it. The node mask used to keep
// that button held, so the UI's auto-repeat never stopped until the button was
// pressed again. SYN_DROPPED now re-reads the device state.
func TestSynDroppedReleasesLostKeys(t *testing.T) {
	input := NewInputService(nil)
	defer func() { _ = input.Close() }()

	n := &inputNode{path: "/dev/input/event9", scheme: SchemeOnboard, stop: make(chan struct{})}
	input.processNodeEvent(n, evKeyPress(544)) // BTN_DPAD_UP
	input.processNodeEvent(n, inputEvent{Type: evSyn, Code: synDropped})
	if got := n.mask.Load(); got != 0 {
		t.Fatalf("lost release left a button held: mask = %#x", got)
	}

	// The resync rebuilds the whole mask, so no button kind stays stale.
	keys := make([]byte, 96)      // EVIOCGKEY bitset for KEY_MAX
	keys[544/8] |= 1 << (544 % 8) // BTN_DPAD_UP
	keys[45/8] |= 1 << (45 % 8)   // KEY_X -> A
	if got := maskFromKeyState(n, keys); got != 1<<DeviceIDJoypadUp|1<<DeviceIDJoypadA {
		t.Fatalf("maskFromKeyState(held up+A) = %#x", got)
	}

	// The handheld's volume rocker maps to its virtual action bits.
	vol := make([]byte, 96)
	vol[keyVolumeUp/8] |= 1 << (keyVolumeUp % 8)
	if got := maskFromKeyState(n, vol); got != 1<<ActionVolumeUp {
		t.Fatalf("maskFromKeyState(volume up) = %#x", got)
	}

	// An external pad maps Select through its own table.
	pad := &inputNode{external: true, scheme: SchemeExternal, port: 1, stop: make(chan struct{})}
	sel := make([]byte, 96)
	sel[314/8] |= 1 << (314 % 8) // BTN_SELECT
	if got := maskFromKeyState(pad, sel); got != 1<<DeviceIDJoypadSelect {
		t.Fatalf("maskFromKeyState(xbox select) = %#x", got)
	}
}

func drainShortcuts(input *InputService) []ShortcutAction {
	var got []ShortcutAction
	for {
		select {
		case ev := <-input.Events():
			got = append(got, ev)
		default:
			return got
		}
	}
}

// registerTestNode adds the node to the service so RawState and Publish see it,
// the way addNode would.
func registerTestNode(input *InputService, n *inputNode) *inputNode {
	n.stop = make(chan struct{})
	input.mu.Lock()
	input.nodes[n.path] = n
	input.mu.Unlock()
	return n
}

func evKeyPress(code uint16) inputEvent { return inputEvent{Type: evKey, Code: code, Value: 1} }
func evKeyRelease(code uint16) inputEvent {
	return inputEvent{Type: evKey, Code: code, Value: 0}
}

// TestInputServiceHotkeys follows the volume and Menu chord paths end to end.
func TestInputServiceHotkeys(t *testing.T) {
	input := NewInputService(nil)
	defer func() {
		_ = input.Close()
	}()

	// Standalone volume press -> ShortcutVolumeUp
	input.processNodeEvent(input.fallback, evKeyPress(keyVolumeUp))
	input.processNodeEvent(input.fallback, evKeyRelease(keyVolumeUp))
	// Menu held + volume press -> ShortcutBrightnessUp (no ShortcutMenu on release)
	input.processNodeEvent(input.fallback, evKeyPress(keyMenu))
	input.processNodeEvent(input.fallback, evKeyPress(keyVolumeUp))
	input.processNodeEvent(input.fallback, evKeyRelease(keyMenu))
	input.processNodeEvent(input.fallback, evKeyRelease(keyVolumeUp))

	// While Menu is held, RetroPad buttons are suppressed from State().
	input.processNodeEvent(input.fallback, evKeyPress(keyMenu))
	input.processNodeEvent(input.fallback, evKeyPress(45)) // KEY_X -> A, the pause shortcut
	input.Publish()
	if got := input.State(); got != 0 {
		t.Errorf("expected State() == 0 while ActionMenu held, got %#x", got)
	}
	if raw := input.RawState(); raw&(1<<ActionMenu) == 0 || raw&(1<<DeviceIDJoypadA) == 0 {
		t.Errorf("expected RawState() to have ActionMenu and A set, got %#x", raw)
	}

	// Releasing Menu after chord restores RetroPad State() and does NOT emit ShortcutMenu.
	input.processNodeEvent(input.fallback, evKeyRelease(keyMenu))
	input.processNodeEvent(input.fallback, evKeyRelease(45))
	input.Publish()
	if got := input.State(); got != 0 {
		t.Errorf("expected State() == 0 after all releases, got %#x", got)
	}

	// Standalone Menu press + release -> ShortcutMenu on release.
	input.processNodeEvent(input.fallback, evKeyPress(keyMenu))
	input.processNodeEvent(input.fallback, evKeyRelease(keyMenu))

	want := []ShortcutAction{ShortcutVolumeUp, ShortcutBrightnessUp, ShortcutPause, ShortcutMenu}
	for _, w := range want {
		select {
		case ev := <-input.Events():
			if ev != w {
				t.Errorf("got %v, want %v", ev, w)
			}
		default:
			t.Fatalf("expected %v on channel", w)
		}
	}

	select {
	case extra := <-input.Events():
		t.Fatalf("unexpected extra event: %v", extra)
	default:
	}
}

func TestInputServicePublishPortOwnership(t *testing.T) {
	input := &InputService{
		nodes:    make(map[string]*inputNode),
		ports:    make(map[string]int),
		events:   make(chan ShortcutAction, 16),
		stopCh:   make(chan struct{}),
		fallback: &inputNode{scheme: SchemeOnboard},
	}

	internal := &inputNode{path: "/dev/input/event0", scheme: SchemeOnboard, port: 0}
	internal.mask.Store(1 << DeviceIDJoypadA)
	input.mu.Lock()
	input.nodes[internal.path] = internal
	input.mu.Unlock()

	// With no external pad, internal evdev nodes feed player 1 (port 0).
	input.Publish()
	if got := input.StateForPort(0); got != 1<<DeviceIDJoypadA {
		t.Fatalf("no external pad: port 0 = %#x, want %#x", got, uint16(1<<DeviceIDJoypadA))
	}

	// Connecting an external pad on port 0 disables on-device controls for port 0.
	ext := &inputNode{
		path:     "/dev/input/event1",
		uniq:     "aa:bb:cc:dd:ee:ff",
		external: true,
		scheme:   SchemeExternal,
		port:     0,
	}
	ext.mask.Store(1 << DeviceIDJoypadB)
	input.mu.Lock()
	input.nodes[ext.path] = ext
	input.mu.Unlock()

	input.Publish()
	if got := input.StateForPort(0); got != 1<<DeviceIDJoypadB {
		t.Fatalf("with external pad: port 0 = %#x, want %#x", got, uint16(1<<DeviceIDJoypadB))
	}
	// UI navigation via RawState still sees both controllers.
	if raw := input.RawState(); raw&(1<<DeviceIDJoypadA) == 0 || raw&(1<<DeviceIDJoypadB) == 0 {
		t.Fatalf("RawState() = %#x, want both A and B set", raw)
	}

	// Disconnecting the external pad returns port 0 to the built-in controls.
	input.dropNode(ext)
	input.Publish()
	if got := input.StateForPort(0); got != 1<<DeviceIDJoypadA {
		t.Fatalf("after external drop: port 0 = %#x, want %#x", got, uint16(1<<DeviceIDJoypadA))
	}
}

// TestExternalPadMenuKeyKeepsPort0 covers the regression where a pad's menu key
// (BTN_MODE, the 8BitDo star) silenced the whole player port: the published
// mask carries ActionMenu for hold-shortcuts, and StateForPort tested that bit
// directly, so the core received nothing while the menu kept working.
func TestExternalPadMenuKeyKeepsPort0(t *testing.T) {
	input := &InputService{
		nodes:    make(map[string]*inputNode),
		ports:    make(map[string]int),
		events:   make(chan ShortcutAction, 16),
		stopCh:   make(chan struct{}),
		fallback: &inputNode{scheme: SchemeOnboard},
	}
	ext := &inputNode{
		path:     "/dev/input/event5",
		uniq:     "e4:17:d8:82:e1:70",
		external: true,
		scheme:   SchemeExternal,
		port:     0,
	}
	// A held face button alongside the pad's menu key, as when the star is down.
	ext.mask.Store(1<<DeviceIDJoypadA | 1<<ActionMenu)
	input.nodes[ext.path] = ext

	input.Publish()
	if got, want := input.StateForPort(0), uint16(1<<DeviceIDJoypadA); got != want {
		t.Fatalf("StateForPort(0) = %#x, want %#x: a pad's menu key must not silence its port", got, want)
	}
	// The hold-shortcut detector still needs the menu bit in the snapshot.
	if got := input.Snapshot(); got&(1<<ActionMenu) == 0 {
		t.Fatalf("Snapshot() = %#x, want ActionMenu kept for hold shortcuts", got)
	}
}

// TestMenuChordsNeverOpenMenu covers the regression where releasing Menu after a shortcut used to open it, including when Menu was pressed last.
func TestMenuChordsNeverOpenMenu(t *testing.T) {
	const (
		keyR1     = 18  // KEY_E -> R1 (BTN_TR is 311)
		keyL1     = 16  // KEY_Q -> L1 (BTN_TL is 310)
		keyR2     = 313 // BTN_TR2
		keyL2     = 312 // BTN_TL2
		keyDPadUp = 103 // KEY_UP
		keyDPadDn = 108 // KEY_DOWN
		keyFaceX  = 45  // KEY_X -> A
		keyFaceZ  = 44  // KEY_Z -> B
		keyFaceA  = 30  // KEY_A -> Y
	)
	tests := []struct {
		name string
		seq  []inputEvent
		want []ShortcutAction
	}{
		{
			name: "menu alone opens",
			seq:  []inputEvent{evKeyPress(keyMenu), evKeyRelease(keyMenu)},
			want: []ShortcutAction{ShortcutMenu},
		},
		{
			name: "menu held then R1 is a fast-forward hold",
			seq:  []inputEvent{evKeyPress(keyMenu), evKeyPress(keyR1), evKeyRelease(keyMenu), evKeyRelease(keyR1)},
		},
		{
			name: "R1 held then menu is a fast-forward chord",
			seq:  []inputEvent{evKeyPress(keyR1), evKeyPress(keyMenu), evKeyRelease(keyMenu), evKeyRelease(keyR1)},
		},
		{
			name: "menu then L1 rewind",
			seq:  []inputEvent{evKeyPress(keyMenu), evKeyPress(keyL1), evKeyRelease(keyL1), evKeyRelease(keyMenu)},
		},
		{
			name: "menu+R2 saves",
			seq:  []inputEvent{evKeyPress(keyMenu), evKeyPress(keyR2), evKeyRelease(keyR2), evKeyRelease(keyMenu)},
			want: []ShortcutAction{ShortcutSaveState},
		},
		{
			name: "menu+L2 loads",
			seq:  []inputEvent{evKeyPress(keyMenu), evKeyPress(keyL2), evKeyRelease(keyL2), evKeyRelease(keyMenu)},
			want: []ShortcutAction{ShortcutLoadState},
		},
		{
			name: "menu+down next slot",
			seq:  []inputEvent{evKeyPress(keyMenu), evKeyPress(keyDPadDn), evKeyRelease(keyDPadDn), evKeyRelease(keyMenu)},
			want: []ShortcutAction{ShortcutNextSaveSlot},
		},
		{
			name: "menu+up previous slot",
			seq:  []inputEvent{evKeyPress(keyMenu), evKeyPress(keyDPadUp), evKeyRelease(keyDPadUp), evKeyRelease(keyMenu)},
			want: []ShortcutAction{ShortcutPrevSaveSlot},
		},
		{
			name: "menu+Y toggles fps",
			seq:  []inputEvent{evKeyPress(keyMenu), evKeyPress(keyFaceA), evKeyRelease(keyFaceA), evKeyRelease(keyMenu)},
			want: []ShortcutAction{ShortcutToggleFPS},
		},
		{
			name: "menu+A pauses",
			seq:  []inputEvent{evKeyPress(keyMenu), evKeyPress(keyFaceX), evKeyRelease(keyFaceX), evKeyRelease(keyMenu)},
			want: []ShortcutAction{ShortcutPause},
		},
		{
			name: "menu+B screenshots",
			seq:  []inputEvent{evKeyPress(keyMenu), evKeyPress(keyFaceZ), evKeyRelease(keyFaceZ), evKeyRelease(keyMenu)},
			want: []ShortcutAction{ShortcutScreenshot},
		},
		{
			name: "menu+unbound button still suppresses menu",
			seq:  []inputEvent{evKeyPress(keyMenu), evKeyPress(315), evKeyRelease(315), evKeyRelease(keyMenu)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := NewInputService(nil)
			defer func() { _ = input.Close() }()
			for _, ev := range tt.seq {
				input.processNodeEvent(input.fallback, ev)
			}
			got := drainShortcuts(input)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestVolumeRepeat(t *testing.T) {
	input := NewInputService(nil)
	defer func() { _ = input.Close() }()

	input.processNodeEvent(input.fallback, evKeyPress(keyVolumeDown))
	// A held volume key repeats its action through the evdev repeat events.
	input.processNodeEvent(input.fallback, inputEvent{Type: evKey, Code: keyVolumeDown, Value: 2})
	input.processNodeEvent(input.fallback, evKeyRelease(keyVolumeDown))

	want := []ShortcutAction{ShortcutVolumeDown, ShortcutVolumeDown}
	got := drainShortcuts(input)
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestVolumeChordAcrossNodes covers the handheld's split evdev topology: the volume rocker is its own node, so Menu+Volume must still form the brightness chord and Menu's release must not open the menu afterwards.
func TestVolumeChordAcrossNodes(t *testing.T) {
	input := NewInputService(nil)
	defer func() { _ = input.Close() }()

	gamepad := &inputNode{path: "/dev/input/event2", scheme: SchemeOnboard, stop: make(chan struct{})}
	volume := &inputNode{path: "/dev/input/event3", scheme: SchemeOnboard, stop: make(chan struct{})}
	input.mu.Lock()
	input.nodes[gamepad.path] = gamepad
	input.nodes[volume.path] = volume
	input.mu.Unlock()

	// Menu held on the gamepad node, volume pressed on the rocker node.
	input.processNodeEvent(gamepad, evKeyPress(keyMenu))
	input.processNodeEvent(volume, evKeyPress(keyVolumeUp))
	// Holding Menu+Volume repeats the brightness chord at evdev's repeat rate.
	input.processNodeEvent(volume, inputEvent{Type: evKey, Code: keyVolumeUp, Value: 2})
	input.processNodeEvent(volume, evKeyRelease(keyVolumeUp))
	input.processNodeEvent(gamepad, evKeyRelease(keyMenu))

	got := drainShortcuts(input)
	if len(got) != 2 || got[0] != ShortcutBrightnessUp || got[1] != ShortcutBrightnessUp {
		t.Fatalf("Menu+Volume across nodes = %v, want repeated ShortcutBrightnessUp and no ShortcutMenu", got)
	}

	// A brightness hold keeps stepping brightness even if Menu is released
	// mid-hold, instead of flipping to standalone volume.
	input.processNodeEvent(gamepad, evKeyPress(keyMenu))
	input.processNodeEvent(volume, evKeyPress(keyVolumeUp))
	input.processNodeEvent(gamepad, evKeyRelease(keyMenu))
	input.processNodeEvent(volume, inputEvent{Type: evKey, Code: keyVolumeUp, Value: 2})
	input.processNodeEvent(volume, evKeyRelease(keyVolumeUp))

	got = drainShortcuts(input)
	if len(got) != 2 || got[0] != ShortcutBrightnessUp || got[1] != ShortcutBrightnessUp {
		t.Fatalf("brightness hold across Menu release = %v, want repeated ShortcutBrightnessUp", got)
	}

	// Standalone volume on the rocker node still reports volume, repeats included.
	input.processNodeEvent(volume, evKeyPress(keyVolumeDown))
	input.processNodeEvent(volume, inputEvent{Type: evKey, Code: keyVolumeDown, Value: 2})
	input.processNodeEvent(volume, evKeyRelease(keyVolumeDown))
	got = drainShortcuts(input)
	if len(got) != 2 || got[0] != ShortcutVolumeDown || got[1] != ShortcutVolumeDown {
		t.Fatalf("standalone volume = %v, want repeated ShortcutVolumeDown", got)
	}
}

// TestPadStateHeldButtons pins the arbiter guarantee that replaced the old
// per-screen repeaters: a button held across consumer changes (gameplay → menu
// → dialog → browser) never re-fires as a fresh press, while a genuine
// release-and-press still registers and reports its release edge exactly once.
func TestPadStateHeldButtons(t *testing.T) {
	var p PadState
	const a = 1 << DeviceIDJoypadA

	// First sight of A is an edge regardless of who consumes it.
	if pressed, _ := p.Poll(a, 0); pressed != a {
		t.Fatalf("first poll = %x, want the press", pressed)
	}
	// Held through every handoff: never an edge again, and no release.
	for _, dirs := range []uint32{UIRepeatDirs, 0, UIRepeatDirs, 0} {
		if pressed, released := p.Poll(a, dirs); pressed != 0 || released != 0 {
			t.Fatalf("held A with dirs %x = (%x, %x), want (0, 0)", dirs, pressed, released)
		}
	}
	// The release is reported once, then the tracker is quiet.
	if pressed, released := p.Poll(0, UIRepeatDirs); pressed != 0 || released != a {
		t.Fatalf("release = (%x, %x), want (0, %x)", pressed, released, a)
	}
	if pressed, released := p.Poll(0, UIRepeatDirs); pressed != 0 || released != 0 {
		t.Fatalf("repeat release = (%x, %x), want (0, 0)", pressed, released)
	}
	// Release, then press again: the new press registers.
	if pressed, _ := p.Poll(a, UIRepeatDirs); pressed != a {
		t.Fatalf("re-press = %x, want the press", pressed)
	}
}

// TestPadStateRepeat checks that only a direction in the repeat set auto-repeats,
// starting after the delay and then at the interval.
func TestPadStateRepeat(t *testing.T) {
	var p PadState
	now := time.Now()
	p.now = func() time.Time { return now }
	const down = 1 << DeviceIDJoypadDown

	if pressed, _ := p.Poll(down, UIRepeatDirs); pressed != down {
		t.Fatalf("first poll = %x, want the press", pressed)
	}
	// Held but not yet past the delay: no repeat.
	now = now.Add(200 * time.Millisecond)
	if pressed, _ := p.Poll(down, UIRepeatDirs); pressed != 0 {
		t.Fatalf("repeat before the delay = %x, want 0", pressed)
	}
	now = now.Add(100 * time.Millisecond)
	if pressed, _ := p.Poll(down, UIRepeatDirs); pressed != down {
		t.Fatalf("repeat after the delay = %x, want the direction", pressed)
	}
	now = now.Add(60 * time.Millisecond)
	if pressed, _ := p.Poll(down, UIRepeatDirs); pressed != down {
		t.Fatalf("repeat at the interval = %x, want the direction", pressed)
	}

	// With no repeat set the same hold never repeats, so dialogs stay edge-only.
	var dialog PadState
	dialog.now = func() time.Time { return now }
	if pressed, _ := dialog.Poll(down, 0); pressed != down {
		t.Fatalf("dialog first poll = %x, want the press", pressed)
	}
	now = now.Add(time.Second)
	if pressed, _ := dialog.Poll(down, 0); pressed != 0 {
		t.Fatalf("dialog repeated = %x, want 0", pressed)
	}
}

// TestPadStatePressesDropsPendingEdges covers suppressed input: once a surface
// is dropped, the button it acted on must not resurface as an edge for the next
// surface, and its later release must not be reported as a phantom.
func TestPadStatePressesDropsPendingEdges(t *testing.T) {
	var p PadState
	const b = 1 << DeviceIDJoypadB

	if pressed, _ := p.Poll(b, 0); pressed != b {
		t.Fatalf("first poll = %x, want the press", pressed)
	}
	// The surface that consumed B closed; B is still held.
	if pressed := p.Presses(b); pressed != 0 {
		t.Fatalf("Presses = %x, want 0 while B is still held", pressed)
	}
	if pressed, released := p.Poll(0, 0); pressed != 0 || released != b {
		t.Fatalf("release = (%x, %x), want (0, %x)", pressed, released, b)
	}
}
