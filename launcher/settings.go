package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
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

	// VideoEffects holds the Effects page preferences (effects.go).
	VideoEffects EffectsConfig `json:"video_effects,omitzero"`

	// ScreenScraper account used by the background art scraper. A nil pointer
	// means the account was never configured.
	ScreenscraperUser     *string `json:"screenscraper_user,omitempty"`
	ScreenscraperPassword *string `json:"screenscraper_password,omitempty"`

	// LastGame is the most recently played game: the browser focuses it on
	// boot, and the library cleanup clears it when the game is removed.
	LastGame *LastGame `json:"last_game,omitempty"`
}

// LastGame identifies one game across cards for the launcher's boot focus.
type LastGame struct {
	Root   string `json:"root"`   // card the ROM lives on
	System string `json:"system"` // roms/ folder name
	Title  string `json:"title"`  // clean display title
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

// NewSettingsStore loads settings from path, recreating the file with defaults when it is missing, empty, or corrupt: a dead settings file used to silently reset user state on every boot.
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

// Snapshot returns a copy of the current settings that is safe to range over without holding the store lock. CoreOptions' nested maps are cloned because Update mutates them in place.
func (s *SettingsStore) Snapshot() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.data
	coreOptions := make(map[string]map[string]string, len(s.data.CoreOptions))
	for core, overrides := range s.data.CoreOptions {
		coreOptions[core] = maps.Clone(overrides)
	}
	c.CoreOptions = coreOptions
	if s.data.LastGame != nil {
		g := *s.data.LastGame
		c.LastGame = &g
	}
	return c
}

// Update mutates settings under the lock and persists them atomically. The error is returned so callers can surface lost saves; ignoring it means user settings silently vanish. The whole update-and-persist operation stays serialized: releasing the lock before the write would let a later update marshal a newer snapshot while an older one is still being renamed into place, losing the newer values.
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

// --- Card settings replica ---
//
// The boot card's .minime/config is the live copy, and the data card keeps a
// mirror of it, so reflashing the boot card can restore Wi-Fi, Bluetooth, the
// ScreenScraper account and interface preferences from the data card.

const (
	configSyncedMarker = ".synced"
	// replicaMarker marks the data card's config as this device's mirror. A card
	// from another system can also carry a .minime/config, and its settings must
	// never be applied here.
	replicaMarker     = ".minime-data"
	bluetoothStateRel = "bluetooth/state.fs"
)

// bluetoothMount is where the boot card's BlueZ state image is mounted live:
// BlueZ address-named paths cannot be represented in FAT32.
const bluetoothMount = "/var/lib/bluetooth"

// mountBluetoothState mounts the boot card's BlueZ state image at its live system path.
func mountBluetoothState(configDir string) error {
	img := filepath.Join(configDir, "bluetooth", "state.fs")
	if _, err := os.Stat(img); err != nil {
		return nil
	}
	_ = os.MkdirAll(bluetoothMount, 0755)
	return exec.Command("mount", "-o", "loop,noatime", img, bluetoothMount).Run()
}

// SyncDecision describes the two config trees, carrying the wording for the
// adoption prompt.
type SyncDecision struct {
	// Fresh reports that the boot card has never synced with a data card: it
	// was just flashed, and its settings are recreated defaults.
	Fresh bool
	// Age is the data card's copy relative to the boot card's copy.
	Age   time.Duration
	Title string
	Body  string
}

// SyncPrompt asks the user whether to adopt the data card's newer settings.
// It may block until the user has answered, so SyncSettings callers run it off
// the main goroutine. A nil prompt declines adoption.
type SyncPrompt func(SyncDecision) bool

// SyncSettings reconciles the boot card's live settings with the data card's mirror: a data card without settings receives the boot card's copy, a stale replica is refreshed from the boot card, and a newer replica is offered to the user for adoption. adopted reports that the data card's copy was applied and the device should reboot for it to take effect; it is false when the cards were merely mirrored or left alone.
func SyncSettings(sys, data Card, prompt SyncPrompt) (adopted bool, err error) {
	if _, files, has := newestFileTime(data.ConfigDir()); !has || files == 0 {
		// An empty data card receives this card's settings regardless of
		// replica state: there is nothing on it to lose.
		return false, pushConfig(sys, data)
	}
	if !isReplica(data) {
		// A card that already carries another system's settings is left alone:
		// it may be a foreign system card, and overwriting it would be
		// destructive.
		return false, nil
	}

	dataTime, _, _ := newestFileTime(data.ConfigDir())
	sysTime, _, hasSys := newestFileTime(sys.ConfigDir())
	var age time.Duration
	if hasSys {
		age = dataTime.Sub(sysTime)
	}
	fresh := !fileExists(filepath.Join(sys.ConfigDir(), configSyncedMarker))
	if !fresh && (!hasSys || age <= time.Minute) {
		return false, pushConfig(sys, data)
	}

	// The data card carries newer settings. Adopting them is not reversible
	// and only takes effect after a reboot.
	if prompt == nil {
		return false, nil
	}
	title := "Newer Settings on Data Card"
	if fresh {
		title = "Settings Found on Data Card"
	}
	dir, delta := "newer", age
	if delta < 0 {
		dir, delta = "older", -delta
	}
	d := SyncDecision{
		Fresh: fresh,
		Age:   age,
		Title: title,
		Body: fmt.Sprintf("The data card's copy is %s %s.\nApply it? This is not reversible.",
			describeAge(delta), dir),
	}
	if !prompt(d) {
		return false, nil
	}
	if err := pullConfig(sys, data); err != nil {
		return false, err
	}
	return true, nil
}

// newestFileTime returns the newest modification time and file count of a tree.
func newestFileTime(root string) (time.Time, int, bool) {
	var newest time.Time
	count := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		count++
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	if count == 0 {
		return time.Time{}, 0, false
	}
	return newest, count, true
}

// unmountBluetoothState detaches the live bluetooth state mount so a config tree copy can replace it on disk. restore remounts it; live reports whether the state file was detached (and may therefore be copied).
func unmountBluetoothState(sys Card) (restore func(), live bool) {
	if !isMountpoint(bluetoothMount) {
		return func() {}, false
	}
	_ = exec.Command("umount", bluetoothMount).Run()
	if isMountpoint(bluetoothMount) {
		return func() {}, false
	}
	return func() { _ = mountBluetoothState(sys.ConfigDir()) }, true
}

// copyConfigTree mirrors src's config tree into dst. While the bluetooth state filesystem is still mounted, its live state file is skipped.
func copyConfigTree(src, dst Card, skipBluetooth bool) error {
	if err := os.MkdirAll(dst.ConfigDir(), 0755); err != nil {
		return err
	}
	return filepath.WalkDir(src.ConfigDir(), func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, relErr := filepath.Rel(src.ConfigDir(), path)
		if relErr != nil || rel == "." {
			return nil
		}
		if skipBluetooth && rel == filepath.FromSlash(bluetoothStateRel) {
			return nil
		}
		target := filepath.Join(dst.ConfigDir(), rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		return copyFile(path, target)
	})
}

// pushConfig mirrors the boot card's settings onto the data card.
func pushConfig(sys, data Card) error {
	restore, live := unmountBluetoothState(sys)
	defer restore()
	if err := copyConfigTree(sys, data, !live); err != nil {
		return err
	}
	if err := writeMarker(data, replicaMarker); err != nil {
		return err
	}
	return writeMarker(sys, configSyncedMarker)
}

// pullConfig replaces the boot card's settings with the data card's copy.
func pullConfig(sys, data Card) error {
	restore, live := unmountBluetoothState(sys)
	defer restore()
	if err := copyConfigTree(data, sys, !live); err != nil {
		return err
	}
	return writeMarker(sys, configSyncedMarker)
}

// isReplica reports whether the data card's config is this device's mirror.
func isReplica(card Card) bool {
	return fileExists(filepath.Join(card.ConfigDir(), replicaMarker))
}

// writeMarker stamps a marker file in the card's config directory.
func writeMarker(card Card, name string) error {
	if err := os.MkdirAll(card.ConfigDir(), 0755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(card.ConfigDir(), name),
		[]byte(time.Now().Format(time.RFC3339)+"\n"), 0644)
}
