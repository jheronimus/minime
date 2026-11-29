package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
)

// Settings holds persisted user preferences across reboots.
type Settings struct {
	WiFiEnabled      *bool `json:"wifi_enabled,omitempty"`
	BluetoothEnabled *bool `json:"bluetooth_enabled,omitempty"`
	Volume           *int  `json:"volume,omitempty"`
	Brightness       *int  `json:"brightness,omitempty"`

	// CoreOptions maps core name → option key → value override applied to every
	// game run with that core. Missing keys fall back to the core's default.
	CoreOptions map[string]map[string]string `json:"core_options,omitempty"`

	// ScreenScraper account used by the background art scraper. A nil pointer
	// means the account was never configured.
	ScreenscraperUser     *string `json:"screenscraper_user,omitempty"`
	ScreenscraperPassword *string `json:"screenscraper_password,omitempty"`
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

// NewSettingsStore loads settings from path (ignoring missing files).
func NewSettingsStore(path string) *SettingsStore {
	s := &SettingsStore{path: path}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &s.data); err != nil {
			fmt.Fprintf(os.Stderr, "settings: corrupt %s, using defaults: %v\n", path, err)
		}
	}
	return s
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
// user settings silently vanish.
func (s *SettingsStore) Update(fn func(*Settings)) error {
	s.mu.Lock()
	fn(&s.data)
	data, err := json.MarshalIndent(s.data, "", "  ")
	path := s.path
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}
	if path == "" {
		return nil
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create settings dir: %w", err)
	}
	if err := writeFileAtomic(path, append(data, '\n'), 0644); err != nil {
		return fmt.Errorf("write settings: %w", err)
	}
	return nil
}
