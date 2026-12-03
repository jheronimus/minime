package main

import (
	"os"
	"path/filepath"
	"runtime"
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

// TestGambatteCoreOptions exercises the options lifecycle against a real core:
// definitions are captured at load, persisted overrides apply through
// NewGameSession, unknown keys are ignored, and edits persist.
func TestGambatteCoreOptions(t *testing.T) {
	coreFile := "gambatte_libretro.so"
	if runtime.GOOS == "darwin" {
		coreFile = "gambatte_libretro.dylib"
	}
	corePath := filepath.Join("/usr/lib/libretro", coreFile)
	if _, err := os.Stat(corePath); err != nil {
		t.Skipf("core not available (%v)", err)
	}
	romPath := filepath.Join("..", "roms", "gb", "compo", "Tobu Tobu Girl (World) (Unl).zip")
	newSession := func(settings *SettingsStore) *GameSession {
		t.Helper()
		session, err := NewGameSession(SessionConfig{
			CorePath:  corePath,
			ROMPath:   romPath,
			SystemDir: filepath.Join("..", ".cache", "system"),
			SaveDir:   filepath.Join("..", ".cache", "saves"),
			Settings:  settings,
		})
		if err != nil {
			t.Skipf("NewGameSession failed: %v", err)
		}
		return session
	}

	// First load discovers what the core actually declares.
	first := newSession(nil)
	opts := first.Options()
	if len(opts) == 0 {
		_ = first.Close()
		t.Fatalf("expected gambatte to declare core options, got none")
	}
	probe := opts[0]
	override := "minime-test-override"
	if len(probe.Choices) > 0 {
		override = probe.Choices[0].Value
	}
	_ = first.Close()

	// Second load applies a persisted override (plus an unknown key that must
	// be ignored) on top of the captured defaults.
	settingsPath := filepath.Join(t.TempDir(), "settings.json")
	settings := NewSettingsStore(settingsPath)
	_ = settings.Update(func(cfg *Settings) {
		cfg.CoreOptions = map[string]map[string]string{
			coreName(corePath): {probe.Key: override, "minime_nonexistent": "x"},
		}
	})
	session := newSession(settings)
	defer func() {
		_ = session.Close()
	}()

	snap := session.Options()
	var applied *CoreOption
	for i := range snap {
		if snap[i].Key == probe.Key {
			applied = &snap[i]
			break
		}
	}
	if applied == nil || applied.Value != override {
		t.Fatalf("expected persisted override %s=%s on load", probe.Key, override)
	}

	// SetOption applies live and persists; ResetOption restores the default
	// and clears the stored override.
	next := override
	if len(applied.Choices) > 1 {
		for _, c := range applied.Choices {
			if c.Value != applied.Value {
				next = c.Value
				break
			}
		}
	}
	session.SetOption(probe.Key, next)
	live := findOption(session.Options(), probe.Key)
	if live == nil || live.Value != next {
		t.Fatalf("expected live value %q on %s", next, probe.Key)
	}
	stored := NewSettingsStore(settingsPath).Snapshot().CoreOptions[coreName(corePath)][probe.Key]
	if stored != next {
		t.Fatalf("expected persisted value %q, got %q", next, stored)
	}

	session.ResetOption(probe.Key)
	after := findOption(session.Options(), probe.Key)
	if after == nil {
		t.Fatalf("expected %s present after reset", probe.Key)
	}
	if after.Value != after.Default {
		t.Fatalf("expected default %q restored, got %q", after.Default, after.Value)
	}
	if _, ok := NewSettingsStore(settingsPath).Snapshot().CoreOptions[coreName(corePath)][probe.Key]; ok {
		t.Fatalf("expected override cleared after reset")
	}
}

// findOption returns the snapshot entry with the given key, or nil.
func findOption(opts []CoreOption, key string) *CoreOption {
	for i := range opts {
		if opts[i].Key == key {
			return &opts[i]
		}
	}
	return nil
}

func TestGambatteCore(t *testing.T) {
	coreName := "gambatte_libretro.so"
	if runtime.GOOS == "darwin" {
		coreName = "gambatte_libretro.dylib"
	}
	corePath := filepath.Join("/usr/lib/libretro", coreName)
	if _, err := os.Stat(corePath); err != nil {
		t.Skipf("core not available (%v)", err)
	}
	systemDirectory := filepath.Join("..", ".cache", "system")
	saveDirectory := filepath.Join("..", ".cache", "saves")

	testROMs := []string{
		filepath.Join("..", "roms", "gb", "compo", "Tobu Tobu Girl (World) (Unl).zip"),
		filepath.Join("..", "roms", "gb", "compo", "Retroid (World) (Unl).zip"),
		filepath.Join("..", "roms", "gb", "Deadeus (World) (Unl).zip"),
	}

	for _, romPath := range testROMs {
		romName := filepath.Base(romPath)
		t.Run(romName, func(t *testing.T) {
			session, err := NewGameSession(SessionConfig{
				CorePath:  corePath,
				ROMPath:   romPath,
				SystemDir: systemDirectory,
				SaveDir:   saveDirectory,
			})
			if err != nil {
				t.Fatalf("NewGameSession failed: %v", err)
			}
			defer func() {
				_ = session.Close()
			}()

			av := session.core.GetSystemAVInfo()
			if av.Geometry.BaseWidth != 160 || av.Geometry.BaseHeight != 144 {
				t.Errorf("unexpected AV geometry: %dx%d (expected 160x144)", av.Geometry.BaseWidth, av.Geometry.BaseHeight)
			}

			framesRendered := 0
			for range 60 {
				session.core.Run()
				if session.latestFrame.Width > 0 {
					if session.latestFrame.Width != 160 || session.latestFrame.Height != 144 {
						t.Fatalf("unexpected frame size: %dx%d", session.latestFrame.Width, session.latestFrame.Height)
					}
					framesRendered++
				}
			}

			if framesRendered == 0 {
				t.Fatalf("expected rendered frames, got 0")
			}

			audioData := make([]byte, 1024)
			bytesRead, err := session.audioBuf.Read(audioData)
			if err != nil {
				t.Fatalf("audioBuf.Read failed: %v", err)
			}
			if bytesRead != 1024 {
				t.Fatalf("expected 1024 bytes read from audio buffer, got %d", bytesRead)
			}
		})
	}
}
