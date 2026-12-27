package settings

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSettingsSnapshotIsDeepCopy(t *testing.T) {
	store := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = store.Update(func(s *Settings) {
		s.CoreOptions = map[string]map[string]string{
			"gambatte": {"mode": "ON"},
		}
	})

	// Mutating a snapshot must not touch the store.
	snap := store.Snapshot()
	snap.CoreOptions["gambatte"]["mode"] = "mutated"
	if got := store.Snapshot().CoreOptions["gambatte"]["mode"]; got != "ON" {
		t.Fatalf("snapshot mutation leaked into the store: mode=%s", got)
	}

	// Store writes mutate the inner map in place (SetOption-style), so a
	// snapshot taken beforehand must stay untouched.
	snap = store.Snapshot()
	_ = store.Update(func(s *Settings) {
		s.CoreOptions["gambatte"]["mode"] = "changed"
	})
	if got := snap.CoreOptions["gambatte"]["mode"]; got != "ON" {
		t.Fatalf("store write leaked into a taken snapshot: mode=%s", got)
	}
}

// TestSettingsSnapshotConcurrentUpdate runs readers that range over snapshot maps while writers mutate the store's maps in place; go test -race flags the shared-map hazard if Snapshot ever stops cloning.
func TestSettingsSnapshotConcurrentUpdate(t *testing.T) {
	store := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = store.Update(func(s *Settings) {
		s.CoreOptions = map[string]map[string]string{"core": {}}
	})

	var readers, writers sync.WaitGroup
	stop := make(chan struct{})
	readers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			for range store.Snapshot().CoreOptions["core"] {
			}
		}
	})
	for i := range 4 {
		writers.Go(func() {
			key := string(rune('a' + i))
			for range 200 {
				_ = store.Update(func(s *Settings) {
					s.CoreOptions["core"][key] = "v"
				})
			}
		})
	}
	writers.Wait()
	close(stop)
	readers.Wait()
}

func TestSettingsRecreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")

	// Missing file: recreated with valid JSON on construction.
	NewSettingsStore(path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("missing settings file not recreated: %v", err)
	}
	if !json.Valid(raw) {
		t.Fatalf("recreated settings not valid JSON: %q", raw)
	}

	// Empty file: recreated.
	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}
	NewSettingsStore(path)
	if raw, _ = os.ReadFile(path); len(bytes.TrimSpace(raw)) == 0 {
		t.Fatal("empty settings file not recreated")
	}

	// Corrupt file: recreated, with the bad bytes kept aside for diagnosis.
	if err := os.WriteFile(path, []byte("{oops"), 0644); err != nil {
		t.Fatal(err)
	}
	NewSettingsStore(path)
	bad, err := os.ReadFile(path + ".bad")
	if err != nil || !bytes.Equal(bad, []byte("{oops")) {
		t.Fatalf("corrupt settings not quarantined: %q err=%v", bad, err)
	}
	if raw, _ = os.ReadFile(path); !json.Valid(raw) {
		t.Fatalf("corrupt settings not recreated: %q", raw)
	}

	// A valid file is left untouched: no rewrite, no quarantine.
	valid := []byte("{\n  \"volume\": 33\n}")
	if err := os.WriteFile(path, valid, 0644); err != nil {
		t.Fatal(err)
	}
	NewSettingsStore(path)
	if raw, _ = os.ReadFile(path); !bytes.Equal(raw, valid) {
		t.Fatalf("valid settings file rewritten: %q", raw)
	}
}

// TestSyncSettingsCardReplica covers the data-card settings replica: pushing onto an empty card, leaving a foreign card alone, offering a newer replica and silently refreshing a stale one.
func TestSyncSettingsCardReplica(t *testing.T) {
	boot := t.TempDir()
	data := t.TempDir()
	bootConfig := filepath.Join(boot, ".minime", "config")
	dataConfig := filepath.Join(data, ".minime", "config")
	bootSettings := filepath.Join(bootConfig, "settings.json")
	dataSettings := filepath.Join(dataConfig, "settings.json")
	noPrompt := func(SyncDecision) bool {
		t.Error("sync prompted when it must not")
		return false
	}
	// backdate stamps every file in a config tree, so a scenario controls
	// which copy is newer.
	backdate := func(dir string, age time.Duration) {
		stamp := time.Now().Add(-age)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir %s: %v", dir, err)
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if err := os.Chtimes(p, stamp, stamp); err != nil {
				t.Fatalf("Chtimes %s: %v", p, err)
			}
		}
	}

	// An empty data card receives the boot card's settings without prompting.
	mustWriteFile(t, bootSettings, "{}\n")
	if adopted, err := SyncSettings(bootConfig, dataConfig, noPrompt); adopted || err != nil {
		t.Fatalf("empty card sync = adopted=%v err=%v, want a silent push", adopted, err)
	}
	if _, err := os.Stat(dataSettings); err != nil || !isReplica(dataConfig) {
		t.Fatalf("empty card not mirrored: replica=%v err=%v", isReplica(dataConfig), err)
	}

	// A card from another system also carries a .minime/config; without the
	// replica marker it must be left alone.
	for _, p := range []string{dataSettings, filepath.Join(dataConfig, replicaMarker)} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	mustWriteFile(t, dataSettings, "{\"wifi_enabled\":false}\n")
	if adopted, err := SyncSettings(bootConfig, dataConfig, noPrompt); adopted || err != nil {
		t.Fatalf("foreign card sync = adopted=%v err=%v, want a no-op", adopted, err)
	}
	if raw, _ := os.ReadFile(bootSettings); string(raw) != "{}\n" {
		t.Fatalf("foreign card overwrote the boot card: %q", raw)
	}

	// A newer replica on a marked card is offered. Declining mirrors the boot
	// card onto the replica: "Keep TF1's" resolves the divergence instead of
	// re-asking on every boot.
	if err := writeMarker(dataConfig, replicaMarker); err != nil {
		t.Fatalf("writeMarker replica: %v", err)
	}
	backdate(dataConfig, 72*time.Hour)
	backdate(bootConfig, 73*time.Hour)
	declined := false
	adopted, err := SyncSettings(bootConfig, dataConfig, func(d SyncDecision) bool {
		if d.Fresh {
			t.Errorf("synced boot card reported Fresh=true: %+v", d)
		}
		declined = true
		return false
	})
	if err != nil || adopted || !declined {
		t.Fatalf("declined replica = adopted=%v err=%v prompted=%v", adopted, err, declined)
	}
	if raw, _ := os.ReadFile(bootSettings); string(raw) != "{}\n" {
		t.Fatalf("declined replica changed the boot card: %q", raw)
	}
	bootRaw, _ := os.ReadFile(bootSettings)
	if dataRaw, _ := os.ReadFile(dataSettings); string(dataRaw) != string(bootRaw) {
		t.Fatalf("declined replica not mirrored from the boot card: data %q != boot %q", dataRaw, bootRaw)
	}

	// With the replica mirrored, a nil prompt stays a silent push.
	if adopted, err := SyncSettings(bootConfig, dataConfig, nil); adopted || err != nil {
		t.Fatalf("nil prompt = adopted=%v err=%v, want no adoption", adopted, err)
	}

	// Accepting applies the data card's newer copy and stamps the boot card synced.
	mustWriteFile(t, dataSettings, "{\"volume\":40}\n")
	backdate(dataConfig, time.Hour)
	backdate(bootConfig, 2*time.Hour)
	if adopted, err := SyncSettings(bootConfig, dataConfig, func(SyncDecision) bool { return true }); !adopted || err != nil {
		t.Fatalf("accepted replica = adopted=%v err=%v, want adoption", adopted, err)
	}
	if raw, _ := os.ReadFile(bootSettings); string(raw) != "{\"volume\":40}\n" {
		t.Fatalf("accepted replica not applied: %q", raw)
	}

	// A freshly flashed boot card has no .synced marker: its replica is
	// offered even though its own defaults were just written. Declining
	// mirrors the boot card over the replica, resolving the fresh state too.
	if err := os.Remove(filepath.Join(bootConfig, configSyncedMarker)); err != nil {
		t.Fatalf("remove synced marker: %v", err)
	}
	mustWriteFile(t, dataSettings, "{\"volume\":20}\n")
	backdate(dataConfig, time.Hour)
	sawFresh := false
	if adopted, err := SyncSettings(bootConfig, dataConfig, func(d SyncDecision) bool {
		sawFresh = d.Fresh
		return false
	}); adopted || err != nil || !sawFresh {
		t.Fatalf("fresh boot card offer = adopted=%v err=%v fresh=%v, want a declined fresh offer", adopted, err, sawFresh)
	}
	if raw, _ := os.ReadFile(bootSettings); string(raw) != "{\"volume\":40}\n" {
		t.Fatalf("declined fresh offer changed the boot card: %q", raw)
	}
	if _, err := os.Stat(filepath.Join(bootConfig, configSyncedMarker)); err != nil {
		t.Fatalf("declined fresh offer left the boot card unsynced: %v", err)
	}
}

// TestSyncSettingsTreeHygiene pins what travels with the config tree: markers
// and the live BlueZ image stay card-local, stale replica files are pruned,
// and pullConfig swaps the whole tree instead of overwriting in place.
func TestSyncSettingsTreeHygiene(t *testing.T) {
	boot := t.TempDir()
	data := t.TempDir()
	bootConfig := filepath.Join(boot, ".minime", "config")
	dataConfig := filepath.Join(data, ".minime", "config")

	mustWriteFile(t, filepath.Join(bootConfig, "settings.json"), "{}\n")
	mustWriteFile(t, filepath.Join(bootConfig, configSyncedMarker), "synced\n")
	mustWriteFile(t, filepath.Join(bootConfig, bluetoothStateRel), "image")
	mustWriteFile(t, filepath.Join(bootConfig, bluetoothImportRel), "stamp\n")
	mustWriteFile(t, filepath.Join(bootConfig, bluetoothTarRel), "tar")
	mustWriteFile(t, filepath.Join(dataConfig, "settings.json"), "{\"old\":true}\n")
	mustWriteFile(t, filepath.Join(dataConfig, "stale.txt"), "gone")
	if err := writeMarker(dataConfig, replicaMarker); err != nil {
		t.Fatalf("writeMarker replica: %v", err)
	}

	if _, err := SyncSettings(bootConfig, dataConfig, nil); err != nil {
		t.Fatalf("sync: %v", err)
	}

	// The replica got the synced files and lost the stale one.
	if raw, _ := os.ReadFile(filepath.Join(dataConfig, "settings.json")); string(raw) != "{}\n" {
		t.Fatalf("replica settings = %q, want boot copy", raw)
	}
	if FileExists(filepath.Join(dataConfig, "stale.txt")) {
		t.Fatal("stale replica file survived the mirror")
	}
	for _, local := range []string{configSyncedMarker, bluetoothStateRel, bluetoothImportRel} {
		if FileExists(filepath.Join(dataConfig, local)) {
			t.Fatalf("card-local %s traveled to the replica", local)
		}
	}
	if !FileExists(filepath.Join(dataConfig, bluetoothTarRel)) {
		t.Fatal("storage.tar did not reach the replica")
	}
	if !isReplica(dataConfig) {
		t.Fatal("replica marker missing after push")
	}

	// Adopting swaps the whole tree: a file only on TF1 disappears, and the
	// live BlueZ image is not copied over the adopted config.
	mustWriteFile(t, filepath.Join(dataConfig, "settings.json"), "{\"volume\":40}\n")
	mustWriteFile(t, filepath.Join(bootConfig, "local-only.txt"), "keep?")
	// Make the TF2 copy decisively newer so the sync offers adoption.
	future := time.Now().Add(time.Hour)
	_ = os.Chtimes(filepath.Join(dataConfig, "settings.json"), future, future)
	if adopted, err := SyncSettings(bootConfig, dataConfig, func(SyncDecision) bool { return true }); !adopted || err != nil {
		t.Fatalf("adopt = %v err=%v, want adoption", adopted, err)
	}
	if raw, _ := os.ReadFile(filepath.Join(bootConfig, "settings.json")); string(raw) != "{\"volume\":40}\n" {
		t.Fatalf("adopted settings = %q, want TF2 copy", raw)
	}
	if FileExists(filepath.Join(bootConfig, "local-only.txt")) {
		t.Fatal("TF1-only file survived the pull")
	}
	if FileExists(filepath.Join(bootConfig, bluetoothStateRel)) {
		t.Fatal("live BlueZ image was copied by the pull")
	}
	for _, stage := range []string{".incoming", ".old"} {
		if FileExists(filepath.Join(boot, ".minime", "config"+stage)) {
			t.Fatalf("staging dir %s left behind", stage)
		}
	}
}

// TestNewestFileTimeIgnoresLocalState pins that BlueZ image churn cannot mask
// newer settings on the other card: a fresh state.fs mtime on TF1 must not
// make the TF2 copy look stale.
func TestNewestFileTimeIgnoresLocalState(t *testing.T) {
	boot := t.TempDir()
	data := t.TempDir()
	bootConfig := filepath.Join(boot, ".minime", "config")
	dataConfig := filepath.Join(data, ".minime", "config")

	mustWriteFile(t, filepath.Join(bootConfig, "settings.json"), "{}\n")
	mustWriteFile(t, filepath.Join(bootConfig, configSyncedMarker), "synced\n")
	mustWriteFile(t, filepath.Join(bootConfig, bluetoothStateRel), "image")
	mustWriteFile(t, filepath.Join(dataConfig, "settings.json"), "{\"newer\":true}\n")
	if err := writeMarker(dataConfig, replicaMarker); err != nil {
		t.Fatalf("writeMarker replica: %v", err)
	}
	// Age the TF1 synced files well past the TF2 copy, then make only the
	// local BlueZ image fresh: it must not pull TF1's timestamp forward.
	old := time.Now().Add(-3 * time.Hour)
	for _, dir := range []string{bootConfig} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() == bluetoothStateRel {
				continue
			}
			_ = os.Chtimes(filepath.Join(dir, e.Name()), old, old)
		}
	}
	dataOld := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(filepath.Join(dataConfig, "settings.json"), dataOld, dataOld)
	_ = os.Chtimes(filepath.Join(dataConfig, replicaMarker), dataOld, dataOld)
	if err := os.Chtimes(filepath.Join(bootConfig, bluetoothStateRel), time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}

	prompted := false
	if adopted, err := SyncSettings(bootConfig, dataConfig, func(SyncDecision) bool {
		prompted = true
		return false
	}); adopted || err != nil || !prompted {
		t.Fatalf("adopted=%v err=%v prompted=%v, want the TF2 copy offered despite fresh state.fs", adopted, err, prompted)
	}
}

// TestBluetoothTreeDirty covers the snapshot gate: only a non-empty tree newer
// than the last tar justifies a rewrite.
func TestBluetoothTreeDirty(t *testing.T) {
	tree := t.TempDir()
	tarPath := filepath.Join(t.TempDir(), "storage.tar")

	// An empty image (lost+found only) never snapshots.
	mustWriteFile(t, filepath.Join(tree, "lost+found", "keep"), "")
	if bluetoothTreeDirty(tree, tarPath) {
		t.Fatal("empty tree reported dirty")
	}

	adapter := filepath.Join(tree, "AA:BB:CC:DD:EE:FF")
	mustWriteFile(t, filepath.Join(adapter, "settings"), "{}")
	if !bluetoothTreeDirty(tree, tarPath) {
		t.Fatal("populated tree without snapshot not dirty")
	}

	// A snapshot newer than every tree file settles the gate.
	if err := os.WriteFile(tarPath, []byte("tar"), 0644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	_ = os.Chtimes(tarPath, future, future)
	if bluetoothTreeDirty(tree, tarPath) {
		t.Fatal("fresh snapshot still reported dirty")
	}
}

// fakeCards is a CardSource over two config directories for the replica tests.
type fakeCards struct {
	sys, data string
}

func (f fakeCards) SystemConfigDir() string { return f.sys }

func (f fakeCards) DataConfigDir() (string, bool) { return f.data, f.data != "" }

// replicaFor builds a SettingsReplica over a boot card and an optional data
// card, with the store pointed at the boot card's config.
func replicaFor(t *testing.T, dataRoot string) (*SettingsReplica, *[]string) {
	t.Helper()
	boot := t.TempDir()
	sysConfig := filepath.Join(boot, ".minime", "config")
	data := ""
	if dataRoot != "" {
		data = filepath.Join(dataRoot, ".minime", "config")
	}
	store := NewSettingsStore(filepath.Join(sysConfig, "settings.json"))

	var statuses []string
	var mu sync.Mutex
	r := NewSettingsReplica(fakeCards{sys: sysConfig, data: data}, store)
	r.Status = func(msg string) { mu.Lock(); statuses = append(statuses, msg); mu.Unlock() }
	return r, &statuses
}

// waitReplica blocks until the background sync has marked the data card as a
// replica, which it does once it has finished writing the mirror.
func waitReplica(t *testing.T, root string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if isReplica(filepath.Join(root, ".minime", "config")) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("background settings sync never completed")
}

// TestSettingsReplicaGates checks the once-per-insertion gate: a card that
// stays mounted is reconciled once, and Reset lets the next insertion through.
func TestSettingsReplicaGates(t *testing.T) {
	data := t.TempDir()
	r, _ := replicaFor(t, data)

	if r.checked {
		t.Fatal("a fresh replica should not be marked reconciled")
	}
	// No data card: nothing to check and the gate stays open.
	absent, _ := replicaFor(t, "")
	absent.OnCardInserted()
	if absent.checked {
		t.Fatal("an absent data card must not close the gate")
	}

	r.OnCardInserted()
	if !r.checked {
		t.Fatal("a present data card should close the gate")
	}
	// The sync runs on its own goroutine; wait for it to land before the
	// temporary card directories are torn down.
	waitReplica(t, data)
	r.Reset()
	if r.checked {
		t.Fatal("Reset should reopen the gate")
	}
}

// TestSettingsReplicaRebuildMarksChecked pins that formatting a card writes the
// live config and marks the insertion reconciled: the defaults just written
// must not then be offered back for adoption.
func TestSettingsReplicaRebuildMarksChecked(t *testing.T) {
	data := t.TempDir()
	r, _ := replicaFor(t, data)

	if err := r.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if !r.checked {
		t.Fatal("Rebuild should mark the insertion reconciled")
	}
	if !isReplica(filepath.Join(data, ".minime", "config")) {
		t.Fatal("Rebuild should write the replica marker onto the data card")
	}
}

// TestSettingsReplicaNilSafe covers the paths where the domain exists but the
// launcher never mounted a data card.
func TestSettingsReplicaNilSafe(t *testing.T) {
	var nilReplica *SettingsReplica
	nilReplica.Push()
	nilReplica.OnCardInserted()
	if err := nilReplica.Rebuild(); err != nil {
		t.Fatalf("Rebuild on nil replica: %v", err)
	}

	empty, _ := replicaFor(t, "")
	empty.Push() // no data card: must not panic or block
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestRestoreAppliesOnlySetValues(t *testing.T) {
	store := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	on, off := true, false
	if err := store.Update(func(s *Settings) {
		s.Volume = new(42)
		s.WiFiEnabled = &on
		s.BluetoothEnabled = &off
		s.LastGame = &LastGame{Root: "/mnt/sdcard", System: "gb", Title: "Beta"}
	}); err != nil {
		t.Fatal(err)
	}

	var gotVolume, gotBrightness int
	var gotWiFi, gotBT *bool
	var gotLast *LastGame
	bright := func(level int) error { gotBrightness = level; return nil }
	store.Restore(BootSinks{
		Volume:     func(level int) { gotVolume = level },
		Brightness: bright,
		WiFi:       radioFunc(func(on bool) error { gotWiFi = &on; return nil }),
		Bluetooth:  radioFunc(func(on bool) error { gotBT = &on; return nil }),
		LastGame:   func(g LastGame) { gotLast = &g },
	})

	if gotVolume != 42 || gotBrightness != 0 {
		t.Fatalf("volume=%d brightness=%d, want 42/0 (brightness unset)", gotVolume, gotBrightness)
	}
	if gotWiFi == nil || !*gotWiFi || gotBT == nil || *gotBT {
		t.Fatalf("radios = %v/%v, want wifi on / bt off", gotWiFi, gotBT)
	}
	if gotLast == nil || gotLast.Title != "Beta" {
		t.Fatalf("last game = %+v, want Beta", gotLast)
	}
}

type radioFunc func(on bool) error

func (f radioFunc) SetPowered(on bool) error { return f(on) }

func TestSettingsPersistReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	on, off := true, false
	if err := NewSettingsStore(path).Update(func(s *Settings) {
		s.WiFiEnabled = &on
		s.BluetoothEnabled = &off
		s.Volume = new(65)
		s.Brightness = new(7)
		s.LastGame = &LastGame{Root: "/card", System: "gb", Title: "Beta"}
	}); err != nil {
		t.Fatal(err)
	}

	snap := NewSettingsStore(path).Snapshot()
	if snap.WiFiEnabled == nil || !*snap.WiFiEnabled {
		t.Fatalf("WiFiEnabled = %v, want true", snap.WiFiEnabled)
	}
	if snap.BluetoothEnabled == nil || *snap.BluetoothEnabled {
		t.Fatalf("BluetoothEnabled = %v, want false", snap.BluetoothEnabled)
	}
	if snap.Volume == nil || *snap.Volume != 65 {
		t.Fatalf("Volume = %v, want 65", snap.Volume)
	}
	if snap.Brightness == nil || *snap.Brightness != 7 {
		t.Fatalf("Brightness = %v, want 7", snap.Brightness)
	}
	if snap.LastGame == nil || snap.LastGame.Title != "Beta" {
		t.Fatalf("LastGame = %+v, want Beta", snap.LastGame)
	}
}
