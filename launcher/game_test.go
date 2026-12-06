package main

import (
	"path/filepath"
	"testing"
	"time"
)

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
