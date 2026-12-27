package settings

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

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
func SyncSettings(sysDir, dataDir string, prompt SyncPrompt) (adopted bool, err error) {
	settingsSyncMu.Lock()
	defer settingsSyncMu.Unlock()

	dataTime, files, has := newestFileTime(dataDir)
	if !has || files == 0 {
		// An empty TF2 card receives this card's settings regardless of
		// replica state: there is nothing on it to lose.
		return false, pushConfig(sysDir, dataDir)
	}
	if !isReplica(dataDir) {
		// A card that already carries another system's settings is left alone:
		// it may be a foreign system card, and overwriting it would be
		// destructive.
		return false, nil
	}

	sysTime, _, hasSys := newestFileTime(sysDir)
	var age time.Duration
	if hasSys {
		age = dataTime.Sub(sysTime)
	}
	fresh := !FileExists(filepath.Join(sysDir, configSyncedMarker))
	if !fresh && (!hasSys || age <= time.Minute) {
		return false, pushConfig(sysDir, dataDir)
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
		return false, pushConfig(sysDir, dataDir)
	}
	if err := pullConfig(sysDir, dataDir); err != nil {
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
		return CopyFile(path, target)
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

// pushConfig mirrors the boot card's settings onto the data card.
func pushConfig(sysDir, dataDir string) error {
	refreshBluetoothTar(sysDir)
	if err := copyConfigTree(sysDir, dataDir); err != nil {
		return err
	}
	if err := writeMarker(dataDir, replicaMarker); err != nil {
		return err
	}
	return writeMarker(sysDir, configSyncedMarker)
}

// pullConfig replaces the boot card's settings with the TF2 card's copy. The
// new tree is staged and swapped in whole, so a failed copy cannot leave a
// half-overwritten config behind.
func pullConfig(sysDir, dataDir string) error {
	configDir := sysDir
	stage := configDir + ".incoming"
	old := configDir + ".old"
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if err := copyConfigTree(dataDir, stage); err != nil {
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
	return writeMarker(sysDir, configSyncedMarker)
}

// refreshBluetoothTar snapshots the live BlueZ state tree into the config's
// storage.tar so config syncs carry pairings as a plain file. The ext2 state
// image itself is machine-local and never leaves the card. Best-effort: any
// failure leaves the previous snapshot in place, and an unchanged tree skips
// the write entirely.
func refreshBluetoothTar(configDir string) {
	tarPath := filepath.Join(configDir, bluetoothTarRel)
	restore := func() {}
	if !IsMountpoint(bluetoothMount) {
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

// isReplica reports whether the card's config is this device's mirror.
func isReplica(configDir string) bool {
	return FileExists(filepath.Join(configDir, replicaMarker))
}

// writeMarker stamps a marker file in the card's config directory.
func writeMarker(configDir, name string) error {
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(configDir, name),
		[]byte(time.Now().Format(time.RFC3339)+"\n"), 0644)
}

// --- Card settings replica ---
//
// The launcher's config lives on the boot card; a data card keeps a mirror of
// it. SettingsReplica owns every decision around that mirror: when to push a
// changed config, when a data card's copy is new enough to offer for adoption,
// and the coalescing that keeps a burst of saves from stacking up syncs. The
// dialogs it needs are injected, so the domain stays free of UI state.

// CardSource supplies the config trees the replica reconciles: the boot
// card's live settings and the data card's mirror, when one is mounted.
type CardSource interface {
	SystemConfigDir() string
	DataConfigDir() (string, bool)
}

// SettingsReplica reconciles the boot card's live settings with a data card's
// mirror.
type SettingsReplica struct {
	cards CardSource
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
func NewSettingsReplica(cards CardSource, store *SettingsStore) *SettingsReplica {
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
			if dataDir, ok := r.cards.DataConfigDir(); ok {
				if _, err := SyncSettings(r.cards.SystemConfigDir(), dataDir, nil); err != nil && r.Status != nil {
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
	dataDir, ok := r.cards.DataConfigDir()
	if !ok {
		return
	}
	r.checked = true
	go func() {
		adopted, err := SyncSettings(r.cards.SystemConfigDir(), dataDir, r.Prompt)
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
	dataDir, ok := r.cards.DataConfigDir()
	if !ok {
		return nil
	}
	_, err := SyncSettings(r.cards.SystemConfigDir(), dataDir, nil)
	return err
}

// Reset lets the next insertion reconcile again.
func (r *SettingsReplica) Reset() { r.checked = false }
