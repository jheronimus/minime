package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"
)

// Settings holds persisted user preferences across reboots.
type Settings struct {
	WiFiEnabled      *bool  `json:"wifi_enabled,omitempty"`
	BluetoothEnabled *bool  `json:"bluetooth_enabled,omitempty"`
	Volume           *int   `json:"volume,omitempty"`
	Brightness       *int   `json:"brightness,omitempty"`
	InterfaceTheme   string `json:"interface_theme,omitempty"` // ui.go interfaceThemes name
	InterfaceSounds  *bool  `json:"interface_sounds,omitempty"`

	// CoreOptions maps core name → option key → value override applied to every
	// game run with that core. Missing keys fall back to the core's default.
	CoreOptions map[string]map[string]string `json:"core_options,omitempty"`

	// ScreenScraper account used by the background art scraper. A nil pointer
	// means the account was never configured.
	ScreenscraperUser     *string `json:"screenscraper_user,omitempty"`
	ScreenscraperPassword *string `json:"screenscraper_password,omitempty"`
}

// SoundsEnabled reports whether interface haptic sounds are enabled (default true).
func (s Settings) SoundsEnabled() bool {
	return s.InterfaceSounds == nil || *s.InterfaceSounds
}

// SettingsStore loads and atomically persists Settings to disk.
type SettingsStore struct {
	mu   sync.Mutex
	path string
	data Settings
}

// DefaultSettingsPath returns the persistent config file path.
func DefaultSettingsPath() string {
	return filepath.Join(appRoot(), ".minime", "config", "settings.json")
}

// NewSettingsStore loads settings from path, recreating the file with
// defaults when it is missing, empty, or corrupt: a dead settings file used
// to silently reset user state on every boot.
func NewSettingsStore(path string) *SettingsStore {
	s := &SettingsStore{path: path}
	raw, err := os.ReadFile(path)
	switch {
	case err != nil:
		if !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "settings: cannot read %s: %v\n", path, err)
		}
		s.recreate()
	case len(bytes.TrimSpace(raw)) == 0:
		fmt.Fprintf(os.Stderr, "settings: %s is empty, recreating\n", path)
		s.recreate()
	default:
		if err := json.Unmarshal(raw, &s.data); err != nil {
			fmt.Fprintf(os.Stderr, "settings: corrupt %s, recreating: %v\n", path, err)
			// Keep the corrupt bytes aside for diagnosis; the rename replaces
			// any previous .bad.
			_ = os.Rename(path, path+".bad")
			s.recreate()
		}
	}
	return s
}

// recreate writes a fresh settings file holding the store's current state.
func (s *SettingsStore) recreate() {
	if err := os.MkdirAll(filepath.Dir(s.path), 0755); err != nil {
		fmt.Fprintf(os.Stderr, "settings: create dir for %s: %v\n", s.path, err)
		return
	}
	data, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "settings: marshal defaults: %v\n", err)
		return
	}
	if err := writeFileAtomic(s.path, append(data, '\n'), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "settings: create %s: %v\n", s.path, err)
	}
}

// Snapshot returns a copy of the current settings that is safe to range over
// without holding the store lock. CoreOptions' nested maps are cloned because
// Update mutates them in place.
func (s *SettingsStore) Snapshot() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.data
	coreOptions := make(map[string]map[string]string, len(s.data.CoreOptions))
	for core, overrides := range s.data.CoreOptions {
		coreOptions[core] = maps.Clone(overrides)
	}
	c.CoreOptions = coreOptions
	return c
}

// Update mutates settings under the lock and persists them atomically.
// The error is returned so callers can surface lost saves; ignoring it means
// user settings silently vanish. The whole update-and-persist operation stays
// serialized: releasing the lock before the write would let a later update
// marshal a newer snapshot while an older one is still being renamed into
// place, losing the newer values.
func (s *SettingsStore) Update(fn func(*Settings)) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	fn(&s.data)
	data, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}
	if s.path == "" {
		return nil
	}

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create settings dir: %w", err)
	}
	if err := writeFileAtomic(s.path, append(data, '\n'), 0644); err != nil {
		return fmt.Errorf("write settings: %w", err)
	}
	return nil
}
