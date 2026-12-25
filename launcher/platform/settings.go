package platform

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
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
	Zone   int   `json:"zone,omitempty"`    // hours east of UTC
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

// --- Card settings replica ---
//
// The TF1 card's .minime/config is the live copy, and the TF2 card keeps a
// mirror of it, so reflashing TF1 can restore Wi-Fi, Bluetooth, the
// ScreenScraper account and interface preferences from TF2.

const (
	configSyncedMarker = ".synced"
	// replicaMarker marks the TF2 card's config as this device's mirror. A card
	// from another system can also carry a .minime/config, and its settings must
	// never be applied here.
	replicaMarker = ".minime-data"
	// bluetoothStateRel is the live BlueZ state image loop-mounted at
	// bluetoothMount. It is machine-local — a mounted ext2 filesystem cannot
	// be copied while BlueZ runs — so it never travels with the config tree.
	// bluetoothTarRel is its portable snapshot of the same tree, refreshed
	// before every push and imported back into the image at boot.
	bluetoothStateRel  = "bluetooth/state.fs"
	bluetoothTarRel    = "bluetooth/storage.tar"
	bluetoothImportRel = "bluetooth/.state-imported"
)

// bluetoothMount is where the boot card's BlueZ state image is mounted live:
// BlueZ address-named paths cannot be represented in FAT32.
const bluetoothMount = "/var/lib/bluetooth"

// configLocalRel reports whether rel is card-local state that never travels
// with the config tree: the per-card sync markers, the live BlueZ image and
// its import stamp.
func configLocalRel(rel string) bool {
	switch rel {
	case configSyncedMarker, replicaMarker,
		bluetoothStateRel, bluetoothImportRel:
		return true
	}
	return false
}

// settingsSyncMu serializes every SyncSettings run: the mount-time check, the
// format path and the on-save mirror all reconcile the same two trees.
var settingsSyncMu sync.Mutex

// SyncDecision describes the two config trees, carrying the wording for the
// adoption prompt.
type SyncDecision struct {
	// Fresh reports that the TF1 card has never synced with a TF2 card: it
	// was just flashed, and its settings are recreated defaults.
	Fresh bool
	Title string
	Body  string
}

// SyncPrompt asks the user whether to adopt the TF2 card's newer settings.
// It may block until the user has answered, so SyncSettings callers run it off
// the main goroutine. A nil prompt declines adoption.
type SyncPrompt func(SyncDecision) bool

// SyncSettings reconciles the TF1 card's live settings with the TF2 card's mirror: a TF2 card without settings receives the TF1 copy, a stale replica is refreshed from TF1, and a newer replica is offered to the user for adoption. adopted reports that the TF2 copy was applied and the device should reboot for it to take effect; it is false when the cards were merely mirrored or left alone.
func SyncSettings(sys, data Card, prompt SyncPrompt) (adopted bool, err error) {
	settingsSyncMu.Lock()
	defer settingsSyncMu.Unlock()

	dataTime, files, has := newestFileTime(data.ConfigDir())
	if !has || files == 0 {
		// An empty TF2 card receives this card's settings regardless of
		// replica state: there is nothing on it to lose.
		return false, pushConfig(sys, data)
	}
	if !isReplica(data) {
		// A card that already carries another system's settings is left alone:
		// it may be a foreign system card, and overwriting it would be
		// destructive.
		return false, nil
	}

	sysTime, _, hasSys := newestFileTime(sys.ConfigDir())
	var age time.Duration
	if hasSys {
		age = dataTime.Sub(sysTime)
	}
	fresh := !FileExists(filepath.Join(sys.ConfigDir(), configSyncedMarker))
	if !fresh && (!hasSys || age <= time.Minute) {
		return false, pushConfig(sys, data)
	}

	// The TF2 card carries newer settings. Adopting them is not reversible
	// and only takes effect after a reboot.
	if prompt == nil {
		return false, nil
	}
	title := "Newer settings on TF2"
	if fresh {
		title = "Settings found on TF2"
	}
	dir, delta := "newer", age
	if delta < 0 {
		dir, delta = "older", -delta
	}
	d := SyncDecision{
		Fresh: fresh,
		Title: title,
		Body: fmt.Sprintf("The TF2 card's copy is %s %s.\nApply it? This is not reversible.",
			DescribeAge(delta), dir),
	}
	if !prompt(d) {
		// "Keep TF1's": the replica exists to mirror this card, so a declined
		// adoption resolves the divergence by mirroring TF1→TF2 instead of
		// re-asking on every boot.
		return false, pushConfig(sys, data)
	}
	if err := pullConfig(sys, data); err != nil {
		return false, err
	}
	return true, nil
}

// newestFileTime returns the newest modification time and file count of a
// tree's synced files; card-local state (markers, the live BlueZ image) does
// not count, so BlueZ activity can never mask newer settings on the other card.
func newestFileTime(root string) (time.Time, int, bool) {
	var newest time.Time
	count := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil || configLocalRel(rel) {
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

// copyConfigTree mirrors srcDir's config tree into dstDir: card-local files
// never travel, and dst files the source no longer has are pruned so the
// replica cannot accumulate stale settings.
func copyConfigTree(srcDir, dstDir string) error {
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return err
	}
	srcFiles := make(map[string]bool)
	err := filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, relErr := filepath.Rel(srcDir, path)
		if relErr != nil || rel == "." || configLocalRel(rel) {
			return nil
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		srcFiles[rel] = true
		return copyFile(path, target)
	})
	if err != nil {
		return err
	}
	return filepath.WalkDir(dstDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(dstDir, path)
		if relErr != nil {
			return nil
		}
		if !srcFiles[rel] && !configLocalRel(rel) {
			_ = os.Remove(path)
		}
		return nil
	})
}

// pushConfig mirrors the boot card's settings onto the TF2 card.
func pushConfig(sys, data Card) error {
	refreshBluetoothTar(sys.ConfigDir())
	if err := copyConfigTree(sys.ConfigDir(), data.ConfigDir()); err != nil {
		return err
	}
	if err := writeMarker(data, replicaMarker); err != nil {
		return err
	}
	return writeMarker(sys, configSyncedMarker)
}

// pullConfig replaces the boot card's settings with the TF2 card's copy. The
// new tree is staged and swapped in whole, so a failed copy cannot leave a
// half-overwritten config behind.
func pullConfig(sys, data Card) error {
	configDir := sys.ConfigDir()
	stage := configDir + ".incoming"
	old := configDir + ".old"
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if err := copyConfigTree(data.ConfigDir(), stage); err != nil {
		return err
	}
	_ = os.RemoveAll(old)
	if FileExists(configDir) {
		if err := os.Rename(configDir, old); err != nil {
			return err
		}
	}
	if err := os.Rename(stage, configDir); err != nil {
		_ = os.Rename(old, configDir) // best-effort rollback
		return err
	}
	_ = os.RemoveAll(old)
	return writeMarker(sys, configSyncedMarker)
}

// refreshBluetoothTar snapshots the live BlueZ state tree into the config's
// storage.tar so config syncs carry pairings as a plain file. The ext2 state
// image itself is machine-local and never leaves the card. Best-effort: any
// failure leaves the previous snapshot in place, and an unchanged tree skips
// the write entirely.
func refreshBluetoothTar(configDir string) {
	tarPath := filepath.Join(configDir, bluetoothTarRel)
	restore := func() {}
	if !isMountpoint(bluetoothMount) {
		// BlueZ is not running: snapshot the inert image instead, mounted
		// read-only just for the read.
		img := filepath.Join(configDir, bluetoothStateRel)
		if _, err := os.Stat(img); err != nil {
			return
		}
		_ = os.MkdirAll(bluetoothMount, 0755)
		if err := exec.Command("mount", "-o", "loop,ro", img, bluetoothMount).Run(); err != nil {
			return
		}
		restore = func() { _ = exec.Command("umount", bluetoothMount).Run() }
	}
	defer restore()
	if !bluetoothTreeDirty(bluetoothMount, tarPath) {
		return
	}
	tmp := tarPath + ".tmp"
	if err := exec.Command("tar", "-cf", tmp, "-C", bluetoothMount, ".").Run(); err != nil {
		_ = os.Remove(tmp)
		return
	}
	_ = os.Rename(tmp, tarPath)
}

// bluetoothTreeDirty reports whether the BlueZ tree has content newer than
// the snapshot at tarPath. A tree holding only lost+found is an empty image
// and never overwrites a good snapshot.
func bluetoothTreeDirty(tree, tarPath string) bool {
	entries, err := os.ReadDir(tree)
	if err != nil {
		return false
	}
	nonEmpty := false
	var newest time.Time
	for _, e := range entries {
		if e.Name() == "lost+found" {
			continue
		}
		nonEmpty = true
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.IsDir() {
			_ = filepath.WalkDir(filepath.Join(tree, e.Name()), func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}
				if i, err := d.Info(); err == nil && i.ModTime().After(newest) {
					newest = i.ModTime()
				}
				return nil
			})
			continue
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	if !nonEmpty {
		return false
	}
	info, err := os.Stat(tarPath)
	return err != nil || newest.After(info.ModTime())
}

// isReplica reports whether the TF2 card's config is this device's mirror.
func isReplica(card Card) bool {
	return FileExists(filepath.Join(card.ConfigDir(), replicaMarker))
}

// writeMarker stamps a marker file in the card's config directory.
func writeMarker(card Card, name string) error {
	if err := os.MkdirAll(card.ConfigDir(), 0755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(card.ConfigDir(), name),
		[]byte(time.Now().Format(time.RFC3339)+"\n"), 0644)
}

// --- Card settings replica ---
//
// The launcher's config lives on the boot card; a data card keeps a mirror of
// it. SettingsReplica owns every decision around that mirror: when to push a
// changed config, when a data card's copy is new enough to offer for adoption,
// and the coalescing that keeps a burst of saves from stacking up syncs. The
// dialogs it needs are injected, so the domain stays free of UI state.

// SettingsReplica reconciles the boot card's live settings with a data card's
// mirror.
type SettingsReplica struct {
	cards *CardManager
	store *SettingsStore

	// Prompt asks whether to adopt the data card's copy. It blocks until the
	// user answers, so it runs on the sync goroutine, never the frame loop.
	Prompt func(SyncDecision) bool
	// Status reports a sync failure to the launcher's status line.
	Status func(string)
	// Adopted runs after the data card's settings were applied and the store
	// reloaded them.
	Adopted func()

	checked   bool
	mirroring atomic.Bool
	again     atomic.Bool
}

// NewSettingsReplica builds the replica and wires it to push after every
// settings save.
func NewSettingsReplica(cards *CardManager, store *SettingsStore) *SettingsReplica {
	r := &SettingsReplica{cards: cards, store: store}
	store.OnSaved = r.Push
	return r
}

// Push mirrors the live settings to a mounted data card. Saves are coalesced:
// at most one sync runs at a time, and saves landing during it mark one more
// pass. A nil prompt means SyncSettings only mirrors, so it can never clobber
// settings awaiting a decision.
func (r *SettingsReplica) Push() {
	if r == nil || r.cards == nil {
		return
	}
	r.again.Store(true)
	if !r.mirroring.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer r.mirroring.Store(false)
		for r.again.CompareAndSwap(true, false) {
			if data, ok := r.cards.DataCard(); ok {
				if _, err := SyncSettings(r.cards.System(), data, nil); err != nil && r.Status != nil {
					r.Status("Settings sync: " + err.Error())
				}
			}
		}
	}()
}

// OnCardInserted offers to adopt a data card's newer settings, once per
// insertion. It runs the sync on its own goroutine because the prompt blocks.
func (r *SettingsReplica) OnCardInserted() {
	if r == nil || r.cards == nil || r.checked {
		return
	}
	data, ok := r.cards.DataCard()
	if !ok {
		return
	}
	r.checked = true
	go func() {
		adopted, err := SyncSettings(r.cards.System(), data, r.Prompt)
		if err != nil {
			if r.Status != nil {
				r.Status("Settings: " + err.Error())
			}
			return
		}
		if adopted && r.Adopted != nil {
			r.Adopted()
		}
	}()
}

// Rebuild pushes the live config onto a freshly formatted data card and marks
// the insertion as reconciled, so the mount path does not offer adoption for
// defaults it just wrote.
func (r *SettingsReplica) Rebuild() error {
	if r == nil || r.cards == nil {
		return nil
	}
	r.checked = true
	data, ok := r.cards.DataCard()
	if !ok {
		return nil
	}
	_, err := SyncSettings(r.cards.System(), data, nil)
	return err
}

// Reset lets the next insertion reconcile again.
func (r *SettingsReplica) Reset() { r.checked = false }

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

// copyFile replaces dst with the contents of src, restoring the source timestamp and mode.
func copyFile(src, dst string) error {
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
