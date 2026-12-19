// keyboard_test.go covers the on-screen keyboard: physical-button shortcuts,
// layer switching and cursor rollover at the keycap grid edges.
package shell

import (
	"testing"

	"github.com/jheronimus/minime/launcher/platform"
)

func TestOSKShortcutsAndRollover(t *testing.T) {
	var k osk
	k.open("")

	// Left/right and up/down roll over at the keycap grid edges.
	if got := k.update(1 << platform.DeviceIDJoypadLeft); got != oskNone || k.row != 1 || k.col != len(oskLayers[0][1])-1 {
		t.Fatalf("left rollover = row %d col %d, want row 1 col %d", k.row, k.col, len(oskLayers[0][1])-1)
	}
	k.update(1 << platform.DeviceIDJoypadUp) // row 1 -> row 0
	if got := k.update(1 << platform.DeviceIDJoypadUp); got != oskNone || k.row != len(oskLayers[0])-1 {
		t.Fatalf("up rollover = row %d, want %d", k.row, len(oskLayers[0])-1)
	}

	// Advertised physical shortcuts: R2 shift, L2 symbols, Y space, X backspace.
	k.update(1 << platform.DeviceIDJoypadR2)
	if k.layer != 1 {
		t.Fatalf("R2 shift layer = %d, want 1", k.layer)
	}
	k.update(1 << platform.DeviceIDJoypadR2)
	if k.layer != 0 {
		t.Fatalf("R2 unshift layer = %d, want 0", k.layer)
	}
	k.update(1 << platform.DeviceIDJoypadL2)
	if k.layer != 2 {
		t.Fatalf("L2 symbols layer = %d, want 2", k.layer)
	}
	k.update(1 << platform.DeviceIDJoypadL2)
	if k.layer != 0 {
		t.Fatalf("L2 letters layer = %d, want 0", k.layer)
	}
	k.update(1 << platform.DeviceIDJoypadY)
	if k.text() != " " {
		t.Fatalf("Y space buffer = %q", k.text())
	}
	k.update(1 << platform.DeviceIDJoypadX)
	if k.text() != "" {
		t.Fatalf("X backspace buffer = %q", k.text())
	}

	// SELECT reveals a masked password; Start submits and B cancels.
	k.update(1 << platform.DeviceIDJoypadSelect)
	if !k.reveal {
		t.Fatal("SELECT did not toggle reveal")
	}
	if got := k.update(1 << platform.DeviceIDJoypadStart); got != oskSubmit {
		t.Fatalf("Start event = %v, want oskSubmit", got)
	}
	if got := k.update(1 << platform.DeviceIDJoypadB); got != oskCancel {
		t.Fatalf("B event = %v, want oskCancel", got)
	}
}
