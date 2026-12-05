package main

import (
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
