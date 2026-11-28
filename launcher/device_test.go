package main

import (
	"testing"
)

func TestInputServiceHotkeys(t *testing.T) {
	input := NewInputService()
	defer func() {
		_ = input.Close()
	}()

	// Standalone volume press -> HotkeyVolumeUp
	input.processEvent(inputEvent{Type: evKey, Code: keyVolumeUp, Value: 1})
	// Menu held + volume press -> HotkeyMenu, then HotkeyBrightnessUp
	input.processEvent(inputEvent{Type: evKey, Code: keyMenu, Value: 1})
	input.processEvent(inputEvent{Type: evKey, Code: keyVolumeUp, Value: 1})

	want := []HotkeyEvent{HotkeyVolumeUp, HotkeyMenu, HotkeyBrightnessUp}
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

	// While Menu is held, RetroPad buttons are suppressed from State().
	input.processEvent(inputEvent{Type: evKey, Code: 45, Value: 1}) // KEY_X -> A
	if got := input.State(); got != 0 {
		t.Errorf("expected State() == 0 while ActionMenu held, got %#x", got)
	}
	if raw := input.RawState(); raw&(1<<ActionMenu) == 0 || raw&(1<<DeviceIDJoypadA) == 0 {
		t.Errorf("expected RawState() to have ActionMenu and A set, got %#x", raw)
	}

	// Releasing Menu restores RetroPad State().
	input.processEvent(inputEvent{Type: evKey, Code: keyMenu, Value: 0})
	if got := input.State(); got != (1 << DeviceIDJoypadA) {
		t.Errorf("expected State() == %#x after ActionMenu release, got %#x", 1<<DeviceIDJoypadA, got)
	}
}
