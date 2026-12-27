package game

import (
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/jheronimus/minime/launcher/library"
	"github.com/jheronimus/minime/launcher/settings"
)

// TestSessionTitleUsesDisplayName keeps the in-game menu on the clean game name while savestates stay keyed by the ROM-derived storage title.
func TestSessionTitleUsesDisplayName(t *testing.T) {
	s := &GameSession{title: "Final Fantasy VII (USA) (Disc 1)", game: library.Game{Title: "Final Fantasy VII"}}
	if got := s.Title(); got != "Final Fantasy VII" {
		t.Fatalf("Title() = %q, want the clean display name", got)
	}

	// Sessions built without a display name fall back to the storage title.
	bare := &GameSession{title: "Loop"}
	if got := bare.Title(); got != "Loop" {
		t.Fatalf("Title() = %q, want the storage title fallback", got)
	}
}

// TestSessionCoreLoopStopsOnPause pins the threading contract the menu and the savestate backend rely on: while paused, no goroutine is running the core, so they may touch core state directly.
func TestSessionCoreLoopStopsOnPause(t *testing.T) {
	core := &stubCore{state: make([]byte, 64)}
	s := &GameSession{title: "Loop", sound: NewSound()}
	s.fps = 60
	s.FrameController = NewFrameController(FrameConfig{
		Core: core, FPS: 60, Title: "Loop", SaveDir: t.TempDir(),
		Snapshot: s.snapshot,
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

func TestApplyOptionsForGameWritesLibraryOnly(t *testing.T) {
	roms := filepath.Join(t.TempDir(), "roms")
	settingsPath := filepath.Join(t.TempDir(), "settings.json")
	s := &GameSession{
		coreName:    "mgba",
		settings:    settings.NewSettingsStore(settingsPath),
		game:        library.Game{Root: filepath.Dir(roms), System: "gba", Title: "Metroid Fusion"},
		coreOptions: map[string]string{"color": "off"},
		optionDefs:  []CoreOption{{Key: "color", Default: "off"}},
	}

	if err := s.ApplyOptions(map[string]string{"color": "on", "bogus": "x"}, CoreOptionsForGame); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if s.coreOptions["color"] != "on" || !s.optionsChanged {
		t.Fatalf("live options = %v changed=%v", s.coreOptions, s.optionsChanged)
	}

	record := library.LibraryRecord(roms, "gba", "Metroid Fusion")
	if got := record.CoreOptions["mgba"]["color"]; got != "on" {
		t.Fatalf("game override = %q, want on", got)
	}
	if _, ok := record.CoreOptions["mgba"]["bogus"]; ok {
		t.Fatal("unknown option was persisted")
	}
	if _, ok := settings.NewSettingsStore(settingsPath).Snapshot().CoreOptions["mgba"]["color"]; ok {
		t.Fatal("game-scoped option leaked into settings.json")
	}
}

func TestApplyOptionsForCorePromotesGameOverrides(t *testing.T) {
	roms := filepath.Join(t.TempDir(), "roms")
	if err := library.LibraryUpdate(roms, "gba", "Metroid Fusion", func(record *library.Game) {
		record.CoreOptions = map[string]map[string]string{"mgba": {"color": "off", "region": "pal"}}
	}); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	settingsPath := filepath.Join(t.TempDir(), "settings.json")
	s := &GameSession{
		coreName:    "mgba",
		settings:    settings.NewSettingsStore(settingsPath),
		game:        library.Game{Root: filepath.Dir(roms), System: "gba", Title: "Metroid Fusion"},
		coreOptions: map[string]string{"color": "off", "region": "pal"},
		optionDefs:  []CoreOption{{Key: "color", Default: "off"}, {Key: "region", Default: "ntsc"}},
	}

	if err := s.ApplyOptions(map[string]string{"color": "on"}, CoreOptionsForCore); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := settings.NewSettingsStore(settingsPath).Snapshot().CoreOptions["mgba"]["color"]; got != "on" {
		t.Fatalf("core override = %q, want on", got)
	}
	if s.coreOptions["color"] != "on" {
		t.Fatalf("live color = %q, want on", s.coreOptions["color"])
	}

	record := library.LibraryRecord(roms, "gba", "Metroid Fusion")
	if _, ok := record.CoreOptions["mgba"]["color"]; ok {
		t.Fatal("promoted option still shadowed by the game override")
	}
	if got := record.CoreOptions["mgba"]["region"]; got != "pal" {
		t.Fatalf("untouched game override = %q, want pal", got)
	}
}

func TestApplyOptionsForGameWithoutLibraryFails(t *testing.T) {
	s := &GameSession{coreOptions: map[string]string{"color": "off"}}
	if err := s.ApplyOptions(map[string]string{"color": "on"}, CoreOptionsForGame); err == nil {
		t.Fatal("expected an error without a library")
	}
	if s.coreOptions["color"] != "off" || s.optionsChanged {
		t.Fatalf("failed save reached the core: %v changed=%v", s.coreOptions, s.optionsChanged)
	}
}

func TestPersistedCoreOptionsMergesScopes(t *testing.T) {
	roms := filepath.Join(t.TempDir(), "roms")
	settingsPath := filepath.Join(t.TempDir(), "settings.json")
	store := settings.NewSettingsStore(settingsPath)
	if err := store.Update(func(cfg *settings.Settings) {
		cfg.CoreOptions = map[string]map[string]string{"mgba": {"region": "pal", "color": "off"}}
	}); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	if err := library.LibraryUpdate(roms, "gba", "Metroid Fusion", func(record *library.Game) {
		record.CoreOptions = map[string]map[string]string{"mgba": {"region": "ntsc", "extra": "x"}}
	}); err != nil {
		t.Fatalf("seed library: %v", err)
	}

	got := persistedCoreOptions(store, roms, "gba", "Metroid Fusion", "mgba")
	want := map[string]string{"region": "ntsc", "color": "off", "extra": "x"}
	if !maps.Equal(got, want) {
		t.Fatalf("merged overrides = %v, want %v", got, want)
	}
	// The key is the clean title, so another version resolves to the same set.
	if again := persistedCoreOptions(store, roms, "gba", "Metroid Fusion", "mgba"); !maps.Equal(again, want) {
		t.Fatalf("second resolution = %v, want %v", again, want)
	}
	// Without a library only the core scope applies.
	coreOnly := persistedCoreOptions(store, "", "", "", "mgba")
	if !maps.Equal(coreOnly, map[string]string{"region": "pal", "color": "off"}) {
		t.Fatalf("core-only overrides = %v", coreOnly)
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

// TestCoreOptionDefinitionCarriesHelpText pins that the v1 option help text (Info) survives conversion into the Go-owned snapshot the menu reads.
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
		{"/usr/lib/libretro/snes9x_libretro.so", "snes9x"},
		{"fceumm_libretro.so", "fceumm"},
		{"core.so", "core"},
	}
	for _, tt := range tests {
		if got := coreName(tt.path); got != tt.want {
			t.Errorf("coreName(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}
