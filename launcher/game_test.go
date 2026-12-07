package main

import (
	"path/filepath"
	"testing"
	"time"
)

// TestSessionTitleUsesDisplayName keeps the in-game menu on the clean game
// name while savestates stay keyed by the ROM-derived storage title.
func TestSessionTitleUsesDisplayName(t *testing.T) {
	s := &GameSession{title: "Final Fantasy VII (USA) (Disc 1)", displayTitle: "Final Fantasy VII"}
	if got := s.Title(); got != "Final Fantasy VII" {
		t.Fatalf("Title() = %q, want the clean display name", got)
	}

	// Sessions built without a display name fall back to the storage title.
	bare := &GameSession{title: "Loop"}
	if got := bare.Title(); got != "Loop" {
		t.Fatalf("Title() = %q, want the storage title fallback", got)
	}
}

// TestSessionCoreLoopStopsOnPause pins the threading contract the menu and the
// savestate backend rely on: while paused, no goroutine is running the core, so
// they may touch core state directly.
func TestSessionCoreLoopStopsOnPause(t *testing.T) {
	core := &stubCore{state: make([]byte, 64)}
	s := &GameSession{title: "Loop", frames: newFrameQueue(), prof: newFrameProfiler(), audioBuf: NewAudioBuffer()}
	s.fps = 60
	s.frame = NewFrameController(FrameConfig{
		Core: core, FPS: 60, Title: "Loop", SaveDir: t.TempDir(),
		Snapshot: s.snapshot, Prof: s.prof,
	})
	defer func() { _ = s.Close() }()

	s.Start()
	time.Sleep(120 * time.Millisecond)
	s.Pause()
	running := core.runs
	if running == 0 {
		t.Fatal("expected the emulation goroutine to run frames")
	}

	time.Sleep(120 * time.Millisecond)
	if core.runs != running {
		t.Fatalf("core ran %d more frames while paused", core.runs-running)
	}

	s.Resume()
	time.Sleep(120 * time.Millisecond)
	s.Pause()
	if core.runs == running {
		t.Fatal("expected the emulation goroutine to resume")
	}
}

func TestGameSessionSetOptionPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store := NewSettingsStore(path)
	s := &GameSession{
		coreName:    "mednafen_pce_fast",
		settings:    store,
		coreOptions: map[string]string{"pce_fast_nospritelimit": "disabled"},
		optionDefs:  []CoreOption{{Key: "pce_fast_nospritelimit", Default: "disabled"}},
	}

	s.SetOption("pce_fast_nospritelimit", "enabled")
	got := NewSettingsStore(path).Snapshot().CoreOptions["mednafen_pce_fast"]["pce_fast_nospritelimit"]
	if got != "enabled" {
		t.Fatalf("persisted core option = %q, want enabled", got)
	}

	s.ResetOption("pce_fast_nospritelimit")
	if _, ok := NewSettingsStore(path).Snapshot().CoreOptions["mednafen_pce_fast"]["pce_fast_nospritelimit"]; ok {
		t.Fatal("reset core option is still persisted")
	}
}

func TestOptionValueUsesPersistedOverride(t *testing.T) {
	s := &GameSession{persistedOptions: map[string]string{"region": "pal"}}
	if got := s.optionValue("region", "ntsc"); got != "pal" {
		t.Fatalf("optionValue(region) = %q, want pal", got)
	}
	if !s.optionsChanged {
		t.Fatal("persisted override did not mark options changed")
	}
	if got := s.optionValue("other", "default"); got != "default" {
		t.Fatalf("optionValue(other) = %q, want default", got)
	}
}

// TestCoreOptionDefinitionCarriesHelpText pins that the v1 option help text
// (Info) survives conversion into the Go-owned snapshot the menu reads.
func TestCoreOptionDefinitionCarriesHelpText(t *testing.T) {
	d := CoreOptionDefinition{
		key:          cString("gambatte_gbc_color_correction"),
		desc:         cString("Color Correction Mode"),
		info:         cString("Set the mode used for color correction."),
		defaultValue: cString("GBC only"),
	}
	d.values[0] = CoreOptionValue{value: cString("GBC only"), label: cString("GBC Only")}
	d.values[1] = CoreOptionValue{value: cString("Always"), label: cString("Always")}

	opt := coreOptionFromDefinition(&d)
	if opt.Description != "Set the mode used for color correction." {
		t.Fatalf("Description = %q, want the core's Info text", opt.Description)
	}
	if opt.Key != "gambatte_gbc_color_correction" || opt.Default != "GBC only" {
		t.Fatalf("unexpected option snapshot: %+v", opt)
	}
	if len(opt.Choices) != 2 || opt.Choices[1].Label != "Always" {
		t.Fatalf("unexpected choices: %+v", opt.Choices)
	}
}

func TestCoreName(t *testing.T) {
	tests := []struct{ path, want string }{
		{"/usr/lib/libretro/genesis_plus_gx_libretro.so", "genesis_plus_gx"},
		{"/usr/lib/libretro/snes9x_libretro.dylib", "snes9x"},
		{"fceumm_libretro.so", "fceumm"},
		{"core.so", "core"},
	}
	for _, tt := range tests {
		if got := coreName(tt.path); got != tt.want {
			t.Errorf("coreName(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}
