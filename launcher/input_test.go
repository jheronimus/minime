package main

import "testing"

// TestXboxSchemeChords covers the external-pad scheme: Select replaces the
// missing Menu button, so Select+X opens the menu and every Menu combo becomes
// a Select combo.
func TestXboxSchemeChords(t *testing.T) {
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
			n := &inputNode{external: true, scheme: SchemeXbox, port: 1, stop: make(chan struct{})}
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

// TestXboxFaceLayout pins the SNES-labelled face mapping for external pads.
func TestXboxFaceLayout(t *testing.T) {
	input := NewInputService(nil)
	defer func() { _ = input.Close() }()
	n := &inputNode{external: true, scheme: SchemeXbox, port: 1, stop: make(chan struct{})}
	want := map[uint16]uint32{
		305: DeviceIDJoypadA, // right
		304: DeviceIDJoypadB, // bottom
		307: DeviceIDJoypadX, // top
		308: DeviceIDJoypadY, // left
	}
	for code, btn := range want {
		input.processNodeEvent(n, evKeyPress(code))
		if n.mask.Load()&(1<<btn) == 0 {
			t.Errorf("code %d did not set bit %d (mask %#x)", code, btn, n.mask.Load())
		}
		input.processNodeEvent(n, evKeyRelease(code))
	}
}
