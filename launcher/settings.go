package main

import (
	"encoding/json"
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
}

// SettingsStore loads and atomically persists Settings to disk.
type SettingsStore struct {
	mu   sync.Mutex
	path string
	data Settings
}

// DefaultSettingsPath returns the persistent config file path.
func DefaultSettingsPath() string {
	if _, err := os.Stat("/mnt/sdcard"); err == nil {
		return "/mnt/sdcard/.minime/config/settings.json"
	}
	return filepath.Join(".minime", "config", "settings.json")
}

// NewSettingsStore loads settings from path (ignoring missing files).
func NewSettingsStore(path string) *SettingsStore {
	s := &SettingsStore{path: path}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &s.data)
	}
	return s
}

// Snapshot returns a copy of the current settings.
func (s *SettingsStore) Snapshot() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data
}

// Update mutates settings under the lock and persists them atomically.
func (s *SettingsStore) Update(fn func(*Settings)) {
	s.mu.Lock()
	fn(&s.data)
	data, err := json.MarshalIndent(s.data, "", "  ")
	path := s.path
	s.mu.Unlock()
	if err != nil || path == "" {
		return
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}
