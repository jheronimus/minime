package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Settings holds persisted user preferences across reboots.
type Settings struct {
	WiFiEnabled      *bool `json:"wifi_enabled,omitempty"`
	BluetoothEnabled *bool `json:"bluetooth_enabled,omitempty"`
	Volume           *int  `json:"volume,omitempty"`
	Brightness       *int  `json:"brightness,omitempty"`
	InterfaceSounds  *bool `json:"interface_sounds,omitempty"`

	// Clock and Power are the launcher's Time and Power pages.
	Clock ClockConfig `json:"clock,omitzero"`
	Power PowerConfig `json:"power,omitzero"`

	// CoreOptions maps core name → option key → value override applied to every
	// game run with that core. Missing keys fall back to the core's default.
	CoreOptions map[string]map[string]string `json:"core_options,omitempty"`

	// VideoEffects holds the Effects page preferences.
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

// ClockConfig holds the status-tray clock choices. A nil pointer means the
// default: the clock is shown and reads 24-hour time.
type ClockConfig struct {
	Show   *bool `json:"show,omitempty"`    // nil = shown
	Hour12 *bool `json:"hour_12,omitempty"` // nil = 24-hour

	// ZoneMode picks how the clock derives its offset; Zone and ZoneName are
	// the per-mode values. Mode() resolves the effective mode, including for
	// configs written before ZoneMode existed.
	ZoneMode ZoneMode `json:"zone_mode,omitempty"`
	Zone     int      `json:"zone,omitempty"`      // offset mode: hours east of UTC
	ZoneName string   `json:"zone_name,omitempty"` // named mode and auto's detected IANA zone
}

// ShowTime reports whether the tray carries the clock.
func (c ClockConfig) ShowTime() bool { return c.Show == nil || *c.Show }

// TwelveHour reports whether the clock reads 12-hour time.
func (c ClockConfig) TwelveHour() bool { return c.Hour12 != nil && *c.Hour12 }

// PowerConfig holds the Power page. PowerSaving arms the idle timers, which
// sleep the device after five minutes without input and power it off after
// thirty (default off).
//
// IgnoreHDMI stands both timers down while a TV is attached, because nothing
// over HDMI can wake the handheld again (default on). StrictMode extends the
// shutdown window to a sleep the user started by hand, with the power key or
// the lid (default off). Neither means anything while PowerSaving is off.
type PowerConfig struct {
	PowerSaving *bool `json:"power_saving,omitempty"`
	IgnoreHDMI  *bool `json:"ignore_on_hdmi,omitempty"`
	StrictMode  *bool `json:"strict_mode,omitempty"`
}

// SavesPower reports whether the idle timers run at all (default false).
func (p PowerConfig) SavesPower() bool { return p.PowerSaving != nil && *p.PowerSaving }

// IgnoreOnHDMI reports whether the idle timers stand down while HDMI is active
// (default true).
func (p PowerConfig) IgnoreOnHDMI() bool { return p.IgnoreHDMI == nil || *p.IgnoreHDMI }

// Strict reports whether a sleep the user chose is subject to the shutdown
// window too (default false): the timers exist to save a device the user
// forgot, not to overrule one they put down on purpose.
func (p PowerConfig) Strict() bool { return p.StrictMode != nil && *p.StrictMode }

// ScalingMode selects how a core frame is sized on the panel. The values are
// the persisted strings in EffectsConfig.Scaling; "" is aspect-correct.
type ScalingMode string

const (
	ScalingAspect  ScalingMode = ""
	ScalingNative  ScalingMode = "native"
	ScalingStretch ScalingMode = "stretch"
)

// ScreenEffect overlays a simulated LCD grid or CRT scanlines. The values are
// the persisted strings in EffectsConfig.Effect; "" is off.
type ScreenEffect string

const (
	EffectNone      ScreenEffect = ""
	EffectGrid      ScreenEffect = "grid"
	EffectScanlines ScreenEffect = "scanlines"
)

// EffectsConfig is the persisted Effects page state.
type EffectsConfig struct {
	Scaling ScalingMode  `json:"scaling,omitempty"` // "" aspect, "native", "stretch"
	Scale   int          `json:"scale,omitempty"`   // 0 = auto, else forced integer factor
	Effect  ScreenEffect `json:"effect,omitempty"`  // "", "grid", "scanlines"
	Filter  string       `json:"filter,omitempty"`  // "" sharp, "soft", "smooth", "crisp"
	Bezel   *bool        `json:"bezel,omitempty"`   // nil = off
}

// SettingsStore loads and atomically persists Settings to disk.
type SettingsStore struct {
	mu   sync.Mutex
	path string
	data Settings
	// OnSaved, when set, runs after every successful Update while the store
	// lock is still held; it must not block or call back into the store.
	OnSaved func()
}

// DefaultSettingsPath returns the persistent config file path.
func DefaultSettingsPath() string {
	return filepath.Join(AppRoot(), ".minime", "config", "settings.json")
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
	if err := s.Update(func(*Settings) {}); err != nil {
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
	if s.path != "" {
		dir := filepath.Dir(s.path)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("create settings dir: %w", err)
		}
		if err := WriteFileAtomic(s.path, append(data, '\n'), 0644); err != nil {
			return fmt.Errorf("write settings: %w", err)
		}
	}
	if s.OnSaved != nil {
		s.OnSaved()
	}
	return nil
}

// Reload replaces the in-memory settings with the file's current contents, so
// a config adopted from the TF2 card is not clobbered by a stale store on the
// next save before the reboot that applies it.
func (s *SettingsStore) Reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := os.ReadFile(s.path)
	if err != nil {
		return fmt.Errorf("read settings: %w", err)
	}
	var data Settings
	if err := json.Unmarshal(raw, &data); err != nil {
		return fmt.Errorf("decode settings: %w", err)
	}
	s.data = data
	return nil
}

// AppRoot returns the persistent app directory root: /mnt/sdcard on handhelds, "." elsewhere.
func AppRoot() string {
	if _, err := os.Stat("/mnt/sdcard"); err == nil {
		return "/mnt/sdcard"
	}
	return "."
}

// FileExists reports whether path is a regular file or directory.
func FileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// DescribeAge buckets a duration into words, shared by the age captions and the settings sync wording.
func DescribeAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return plural(max(1, int(d.Seconds())), "second")
	case d < time.Hour:
		return plural(int(d.Minutes()), "minute")
	case d < 24*time.Hour:
		return plural(int(d.Hours()), "hour")
	case d < 7*24*time.Hour:
		return plural(int(d.Hours()/24), "day")
	case d < 30*24*time.Hour:
		return plural(int(d.Hours()/(7*24)), "week")
	case d < 365*24*time.Hour:
		return plural(int(d.Hours()/(30*24)), "month")
	default:
		return plural(int(d.Hours()/(365*24)), "year")
	}
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// CopyFile replaces dst with the contents of src, restoring the source timestamp and mode.
func CopyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chtimes(tmp, info.ModTime(), info.ModTime())
	if err := os.Chmod(tmp, info.Mode().Perm()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// IsMountpoint reports whether a path is a mount point.
func IsMountpoint(path string) bool {
	return MountSource(path) != ""
}

// MountSource returns the device mounted at path, or "" when path is not a
// mount point.
func MountSource(path string) string {
	f, err := os.Open("/proc/mounts")
	if err != nil {
		return ""
	}
	defer func() {
		_ = f.Close()
	}()
	buf := make([]byte, 64*1024)
	n, _ := f.Read(buf)
	for line := range strings.SplitSeq(string(buf[:n]), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == path {
			return fields[0]
		}
	}
	return ""
}

// WriteFileAtomic replaces path with data via a sibling temp file and rename.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
