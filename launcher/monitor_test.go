package main

import "testing"

func TestChooseAudioRoutePriority(t *testing.T) {
	tests := []struct {
		name string
		st   MonitorState
		want AudioRoute
	}{
		{"speakers", MonitorState{}, AudioRouteSpeakers},
		{"hdmi", MonitorState{HDMI: true}, AudioRouteHDMI},
		{"jack beats hdmi", MonitorState{HDMI: true, Headphones: true}, AudioRouteHeadphones},
		{"bluetooth beats hdmi", MonitorState{HDMI: true, BluetoothAudio: true}, AudioRouteBluetooth},
		{"jack beats bluetooth", MonitorState{BluetoothAudio: true, Headphones: true}, AudioRouteHeadphones},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := chooseAudioRoute(tt.st); got != tt.want {
				t.Fatalf("chooseAudioRoute(%+v) = %v, want %v", tt.st, got, tt.want)
			}
		})
	}
}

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
			input := NewInputService()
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
	input := NewInputService()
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

func TestMonitorBluetoothDiff(t *testing.T) {
	s := &MonitorService{events: make(chan MonitorEvent, 8)}
	old := []BluetoothDevice{{Address: "aa", Name: "Pad", Kind: BTKindGamepad}}
	next := []BluetoothDevice{{Address: "bb", Name: "Pods", Kind: BTKindAudio}}

	emitBluetoothDiff(s, old, next)

	first := <-s.events
	if first.Kind != EventBTDeviceConnected || first.Name != "Pods" || first.BTKind != BTKindAudio {
		t.Fatalf("first event = %+v, want connected Pods", first)
	}
	second := <-s.events
	if second.Kind != EventBTDeviceDisconnected || second.Name != "Pad" {
		t.Fatalf("second event = %+v, want disconnected Pad", second)
	}
}

func TestVolumeLevelScale(t *testing.T) {
	ps := NewPlatformService()
	defer func() { _ = ps.Close() }()

	ps.SetVolumeLevel(0)
	if got := ps.Volume(); got != 0 {
		t.Fatalf("level 0 -> %d%%, want 0", got)
	}
	if got := ps.VolumeLevel(); got != 0 {
		t.Fatalf("volume 0%% -> level %d, want 0", got)
	}

	ps.SetVolumeLevel(10)
	if got := ps.Volume(); got != 100 {
		t.Fatalf("level 10 -> %d%%, want 100", got)
	}
	if got := ps.VolumeLevel(); got != 10 {
		t.Fatalf("volume 100%% -> level %d, want 10", got)
	}

	ps.SetVolumeLevel(15)
	if got := ps.VolumeLevel(); got != 10 {
		t.Fatalf("out-of-range level clamped to %d, want 10", got)
	}
}
