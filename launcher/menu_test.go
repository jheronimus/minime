package main

import (
	"context"
	"encoding/json"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSettingsPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".minime", "config", "settings.json")
	s1 := NewSettingsStore(path)

	on := true
	off := false
	_ = s1.Update(func(cfg *Settings) {
		cfg.WiFiEnabled = &on
		cfg.BluetoothEnabled = &off
	})

	ps := NewPlatformService()
	defer func() { _ = ps.Close() }()
	ps.BindSettings(s1)
	ps.SetVolume(65)

	power := NewPower(PowerDeps{Settings: s1})
	defer power.Close()
	_ = power.SetBrightness(7)

	s2 := NewSettingsStore(path)
	snap := s2.Snapshot()
	if snap.WiFiEnabled == nil || !*snap.WiFiEnabled {
		t.Fatalf("expected WiFiEnabled=true, got %v", snap.WiFiEnabled)
	}
	if snap.BluetoothEnabled == nil || *snap.BluetoothEnabled {
		t.Fatalf("expected BluetoothEnabled=false, got %v", snap.BluetoothEnabled)
	}
	if snap.Volume == nil || *snap.Volume != 65 {
		t.Fatalf("expected Volume=65, got %v", snap.Volume)
	}
	if snap.Brightness == nil || *snap.Brightness != 7 {
		t.Fatalf("expected Brightness=7, got %v", snap.Brightness)
	}

	ps2 := NewPlatformService()
	defer func() { _ = ps2.Close() }()
	ps2.BindSettings(s2)
	power2 := NewPower(PowerDeps{Settings: s2})
	defer power2.Close()
	if ps2.Volume() != 65 || power2.Brightness() != 7 {
		t.Fatalf("expected restored vol=65 bright=7, got %d/%d", ps2.Volume(), power2.Brightness())
	}
}

func TestClassifyBTDevice(t *testing.T) {
	if got := classifyBTDevice(0x240404, "", nil); got != BTKindAudio {
		t.Errorf("expected BTKindAudio for audio class, got %v", got)
	}
	if got := classifyBTDevice(0x002508, "", nil); got != BTKindGamepad {
		t.Errorf("expected BTKindGamepad for gamepad class, got %v", got)
	}
	if got := classifyBTDevice(0, "audio-headset", nil); got != BTKindAudio {
		t.Errorf("expected BTKindAudio for icon, got %v", got)
	}
	if got := classifyBTDevice(0, "input-gaming", nil); got != BTKindGamepad {
		t.Errorf("expected BTKindGamepad for icon, got %v", got)
	}
	if got := classifyBTDevice(0, "", []string{"0000110b-0000-1000-8000-00805f9b34fb"}); got != BTKindAudio {
		t.Errorf("expected BTKindAudio for A2DP UUID, got %v", got)
	}
	if got := classifyBTDevice(0, "", []string{"00001812-0000-1000-8000-00805f9b34fb"}); got != BTKindGamepad {
		t.Errorf("expected BTKindGamepad for HOGP UUID, got %v", got)
	}
	if got := classifyBTDevice(0x5A020C, "phone", nil); got != BTKindUnknown {
		t.Errorf("expected BTKindUnknown for phone, got %v", got)
	}
}

func TestOSKCoversAllPrintableASCII(t *testing.T) {
	seen := make(map[rune]bool)
	for _, layer := range oskLayers {
		for _, row := range layer {
			for _, label := range row {
				switch label {
				case "BS", "SHF", "shf", "abc", "123", "OK":
					continue
				case "SPC":
					seen[' '] = true
				default:
					for _, r := range label {
						seen[r] = true
					}
				}
			}
		}
	}
	for r := rune(0x20); r <= 0x7E; r++ {
		if !seen[r] {
			t.Errorf("OSK missing printable ASCII char %q (%#x)", r, r)
		}
	}
}

func TestMenuContextSwitching(t *testing.T) {
	m := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())

	m.Open(false, "")
	sysItems := m.mainItems()
	if len(sysItems) != 7 || sysItems[0].id != mainItemWiFi || sysItems[2].id != mainItemAccounts || sysItems[3].id != mainItemInterface || sysItems[4].id != mainItemKeyTest || sysItems[5].id != mainItemUpdate || sysItems[6].id != mainItemPoweroff {
		t.Fatalf("unexpected in-system items: %+v", sysItems)
	}

	m.Open(true, "Super Mario")
	gameItems := m.mainItems()
	if len(gameItems) != 5 || gameItems[0].id != mainItemContinue || gameItems[1].id != mainItemSave || gameItems[2].id != mainItemLoad || gameItems[3].id != mainItemOptions || gameItems[4].id != mainItemQuitGame {
		t.Fatalf("unexpected in-game items: %+v", gameItems)
	}

	// Continue closes the menu so the game resumes.
	m.cursor = 0
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuActionClose || m.IsOpen() {
		t.Fatalf("expected MenuActionClose on Continue, act=%v open=%v", act, m.IsOpen())
	}

	m.Open(true, "Super Mario")
	m.cursor = 4
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuActionQuitGame {
		t.Fatalf("expected MenuActionQuitGame, got %v", act)
	}
	if m.IsOpen() {
		t.Fatalf("expected menu to close on Quit Game")
	}

	// Power Off is a launcher entry: the in-game menu only leaves the game.
	m.Open(false, "")
	m.cursor = 6
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuActionPoweroff {
		t.Fatalf("expected MenuActionPoweroff, got %v", act)
	}
}

// stubCoreOptions records backend calls for menu page tests.
type stubCoreOptions struct {
	options []CoreOption
	set     []string
	resets  []string
}

func (s *stubCoreOptions) Options() []CoreOption { return s.options }

func (s *stubCoreOptions) SetOption(key, value string) {
	s.set = append(s.set, key+"="+value)
}

func (s *stubCoreOptions) ResetOption(key string) {
	s.resets = append(s.resets, key)
}

func TestMenuGameSettingsPage(t *testing.T) {
	backend := &stubCoreOptions{options: []CoreOption{
		{
			Key: "region", Label: "Region", Default: "auto", Value: "auto",
			Choices: []CoreOptionChoice{
				{Value: "auto", Label: "Auto"},
				{Value: "ntsc-u", Label: "NTSC-U"},
				{Value: "pal", Label: "PAL"},
			},
		},
		{Key: "locked", Label: "Locked", Default: "on", Value: "on"},
	}}
	m := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())
	m.SetCoreOptions(backend)
	m.Open(true, "Test")

	// Without a backend bound, selecting Core Options must not enter the page.
	plain := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())
	plain.Open(true, "Test")
	plain.cursor = 3 // Options
	if act := plain.updateMain(1 << DeviceIDJoypadA); act != MenuActionNone || plain.page != menuPageOptions {
		t.Fatalf("expected the Options page, page=%v act=%v", plain.page, act)
	}
	plain.cursor = 2 // Core Options
	if act := plain.updateOptions(1 << DeviceIDJoypadA); act != MenuActionNone || plain.page != menuPageOptions {
		t.Fatalf("expected to stay on Options without core options, page=%v act=%v", plain.page, act)
	}

	m.cursor = 3 // Options
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuActionNone || m.page != menuPageOptions {
		t.Fatalf("expected options page, page=%v act=%v", m.page, act)
	}
	m.cursor = 2 // Core Options
	if act := m.updateOptions(1 << DeviceIDJoypadA); act != MenuActionNone || m.page != menuPageGameSettings {
		t.Fatalf("expected core options page, page=%v act=%v", m.page, act)
	}
	if len(m.gsItems) != 2 {
		t.Fatalf("expected 2 options, got %d", len(m.gsItems))
	}

	// Right cycles region forward: auto -> ntsc-u.
	m.updateGameSettings(1 << DeviceIDJoypadRight)
	if len(backend.set) != 1 || backend.set[0] != "region=ntsc-u" {
		t.Fatalf("expected region=ntsc-u set, got %v", backend.set)
	}

	// Left cycles backward (stub snapshot refreshed to the applied value): ntsc-u -> auto.
	m.gsItems[0].Value = "ntsc-u"
	m.updateGameSettings(1 << DeviceIDJoypadLeft)
	if len(backend.set) != 2 || backend.set[1] != "region=auto" {
		t.Fatalf("expected region=auto set, got %v", backend.set)
	}

	// Down to the choice-less option; Left/Right must not change anything.
	m.updateGameSettings(1 << DeviceIDJoypadDown)
	if m.cursor != 1 {
		t.Fatalf("expected cursor 1, got %d", m.cursor)
	}
	m.updateGameSettings(1<<DeviceIDJoypadLeft | 1<<DeviceIDJoypadRight)
	if len(backend.set) != 2 {
		t.Fatalf("expected no sets for choice-less option, got %v", backend.set)
	}

	// X resets the current option.
	m.updateGameSettings(1 << DeviceIDJoypadX)
	if len(backend.resets) != 1 || backend.resets[0] != "locked" {
		t.Fatalf("expected locked reset, got %v", backend.resets)
	}

	// B returns to Options, and B again to the main page.
	if act := m.updateGameSettings(1 << DeviceIDJoypadB); act != MenuActionNone || m.page != menuPageOptions {
		t.Fatalf("expected back on options page, page=%v act=%v", m.page, act)
	}
	if act := m.updateOptions(1 << DeviceIDJoypadB); act != MenuActionNone || m.page != menuPageMain {
		t.Fatalf("expected back on main page, page=%v act=%v", m.page, act)
	}
}

// stubDiscs records tray changes for the multi-disc menu tests.
type stubDiscs struct {
	count   int
	current int
	swapped []int
}

func (s *stubDiscs) DiskCount() int   { return s.count }
func (s *stubDiscs) CurrentDisk() int { return s.current }

func (s *stubDiscs) SwapDisk(index int) error {
	s.current = index
	s.swapped = append(s.swapped, index)
	return nil
}

func TestMenuDiskPage(t *testing.T) {
	m := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())

	// Single-disc games never get a tray entry.
	m.SetDiscs(&stubDiscs{count: 1})
	m.Open(true, "Test")
	for _, it := range m.mainItems() {
		if it.id == mainItemDisks {
			t.Fatal("single-disc game must not offer a swap entry")
		}
	}

	discs := &stubDiscs{count: 3}
	m.SetDiscs(discs)
	m.Open(true, "Test")
	items := m.mainItems()
	diskRow := -1
	for i, it := range items {
		if it.id == mainItemDisks {
			diskRow = i
			if it.value != "1/3" {
				t.Fatalf("expected tray value 1/3, got %q", it.value)
			}
		}
	}
	if diskRow < 0 {
		t.Fatal("expected a swap entry for a multi-disc game")
	}

	m.cursor = diskRow
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuActionNone || m.page != menuPageDisks {
		t.Fatalf("expected disc page, page=%v act=%v", m.page, act)
	}
	if m.cursor != 0 {
		t.Fatalf("expected cursor on the inserted disc, got %d", m.cursor)
	}

	// A inserts the focused disc, closes the menu and raises the swap notice.
	m.updateDisks(1 << DeviceIDJoypadDown)
	if act := m.updateDisks(1 << DeviceIDJoypadA); act != MenuActionDiscSwapped {
		t.Fatalf("expected MenuActionDiscSwapped after inserting a disc, got %v", act)
	}
	if got := m.SwappedDisc(); got != 2 {
		t.Fatalf("expected swapped disc 2, got %d", got)
	}
	if len(discs.swapped) != 1 || discs.swapped[0] != 1 {
		t.Fatalf("expected disc 1 swapped, got %v", discs.swapped)
	}
	if m.IsOpen() {
		t.Fatal("expected the menu to close so the game resumes")
	}

	// B backs out of the tray without changing discs.
	m.Open(true, "Test")
	items = m.mainItems()
	for i, it := range items {
		if it.id == mainItemDisks {
			if it.value != "2/3" {
				t.Fatalf("expected tray value 2/3 after the swap, got %q", it.value)
			}
			m.cursor = i
		}
	}
	m.updateMain(1 << DeviceIDJoypadA)
	if act := m.updateDisks(1 << DeviceIDJoypadB); act != MenuActionNone || m.page != menuPageMain {
		t.Fatalf("expected back on main page, page=%v act=%v", m.page, act)
	}
	if len(discs.swapped) != 1 {
		t.Fatalf("expected no further swaps, got %v", discs.swapped)
	}
}

func TestMenuKeyTesterLauncherOnly(t *testing.T) {
	m := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())
	m.Open(false, "")
	m.cursor = 4 // Key Tester
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuActionNone || m.page != menuPageKeyTest {
		t.Fatalf("expected key tester page, page=%v act=%v", m.page, act)
	}
	// B is swallowed so the tester can report it; Start+Select quits.
	if act := m.updateKeyTest(1 << DeviceIDJoypadB); act != MenuActionNone || m.page != menuPageKeyTest {
		t.Fatalf("B must not leave the tester, page=%v act=%v", m.page, act)
	}
	if !m.CapturesInput() {
		t.Fatal("key tester must capture global input")
	}
	if act := m.updateKeyTest(1<<DeviceIDJoypadStart | 1<<DeviceIDJoypadSelect); act != MenuActionNone || m.page != menuPageMain {
		t.Fatalf("expected Start+Select back on main, page=%v act=%v", m.page, act)
	}

	// The tester is launcher-only: the in-game menu has no entry for it.
	m.Open(true, "Test")
	for _, it := range m.mainItems() {
		if it.id == mainItemKeyTest {
			t.Fatal("key tester must not appear in the in-game menu")
		}
	}
}

func TestCycleChoice(t *testing.T) {
	choices := []CoreOptionChoice{
		{Value: "a", Label: "A"},
		{Value: "b", Label: "B"},
		{Value: "c", Label: "C"},
	}
	tests := []struct {
		name string
		cur  string
		dir  int
		want string
	}{
		{"forward", "a", 1, "b"},
		{"backward", "b", -1, "a"},
		{"wrap forward", "c", 1, "a"},
		{"wrap backward", "a", -1, "c"},
		{"unmapped forward", "zzz", 1, "a"},
		{"unmapped backward", "zzz", -1, "c"},
	}
	for _, tt := range tests {
		if got := cycleChoice(choices, tt.cur, tt.dir); got != tt.want {
			t.Errorf("%s: cycleChoice(%q, %d) = %q, want %q", tt.name, tt.cur, tt.dir, got, tt.want)
		}
	}
	if got := cycleChoice(nil, "x", 1); got != "x" {
		t.Errorf("cycleChoice(nil) = %q, want x", got)
	}
}

func TestCoreOptionsPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	s1 := NewSettingsStore(path)
	_ = s1.Update(func(cfg *Settings) {
		cfg.CoreOptions = map[string]map[string]string{
			"genesis_plus_gx": {"region": "pal"},
		}
	})

	s2 := NewSettingsStore(path)
	got := s2.Snapshot().CoreOptions["genesis_plus_gx"]["region"]
	if got != "pal" {
		t.Fatalf("expected persisted region=pal, got %q", got)
	}
}

func TestCheckUpdateWithMockServer(t *testing.T) {
	root := t.TempDir()
	minimeDir := filepath.Join(root, ".minime")
	if err := os.MkdirAll(minimeDir, 0755); err != nil {
		t.Fatal(err)
	}

	localTime := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	manifest, _ := json.Marshal(Update{
		Board:        "h700",
		Release:      "testing",
		MinimeCommit: "abc123",
		Timestamp:    localTime.Format(time.RFC3339),
	})
	if err := os.WriteFile(filepath.Join(minimeDir, "manifest.json"), manifest, 0644); err != nil {
		t.Fatal(err)
	}

	var assetUpdated time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"assets": []map[string]any{
				{
					"name":                 "minime-alpine-h700.tar.zst",
					"size":                 1024,
					"updated_at":           assetUpdated.Format(time.RFC3339),
					"browser_download_url": "http://example.invalid/minime-alpine-h700.tar.zst",
				},
			},
		})
	}))
	defer srv.Close()
	oldBase := updateAPIBase
	updateAPIBase = srv.URL
	defer func() { updateAPIBase = oldBase }()

	assetUpdated = localTime.Add(5 * time.Minute)
	info, err := CheckUpdates(context.Background(), root)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !info.Available {
		t.Fatalf("expected update to be available")
	}

	assetUpdated = localTime
	info, err = CheckUpdates(context.Background(), root)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.Available {
		t.Fatalf("expected update not to be available")
	}
}

func TestMenuAccountsPage(t *testing.T) {
	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	scraper := &Scraper{queued: make(chan struct{}, 1)}
	m := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())
	m.BindAccounts(settings, scraper)
	m.Open(false, "")

	// The third system-menu entry opens the accounts page.
	m.cursor = 2
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuActionNone || m.page != menuPageAccounts {
		t.Fatalf("expected accounts page, got page=%v act=%v", m.page, act)
	}

	// Login row opens an unmasked OSK; submitting stores the value.
	if m.page != menuPageAccounts || m.updateAccounts(1<<DeviceIDJoypadA) != MenuActionNone || m.page != menuPageOSK {
		t.Fatalf("expected OSK from login row, page=%v", m.page)
	}
	if m.oskReq.masked {
		t.Errorf("login prompt must not be masked")
	}
	m.kb.buf = []rune("myuser")
	m.submitOSK()
	if m.page != menuPageAccounts {
		t.Fatalf("expected return to accounts page, got %v", m.page)
	}
	if got := settings.Snapshot().ScreenscraperUser; got == nil || *got != "myuser" {
		t.Errorf("ScreenscraperUser = %v, want myuser", got)
	}

	// Password row opens a masked OSK.
	m.cursor = 1
	if m.updateAccounts(1<<DeviceIDJoypadA) != MenuActionNone || m.page != menuPageOSK {
		t.Fatalf("expected OSK from password row, page=%v", m.page)
	}
	if !m.oskReq.masked {
		t.Errorf("password prompt must be masked")
	}
	m.kb.buf = []rune("secret")
	m.submitOSK()
	if got := settings.Snapshot().ScreenscraperPassword; got == nil || *got != "secret" {
		t.Errorf("ScreenscraperPassword = %v, want secret", got)
	}

	// Reopening the login prefills the stored value; OK keeps it.
	m.cursor = 0
	if m.updateAccounts(1<<DeviceIDJoypadA) != MenuActionNone || m.page != menuPageOSK {
		t.Fatalf("expected OSK from login row, page=%v", m.page)
	}
	if m.kb.text() != "myuser" {
		t.Errorf("login prefill = %q, want myuser", m.kb.text())
	}
	m.submitOSK()
	if got := settings.Snapshot().ScreenscraperUser; got == nil || *got != "myuser" {
		t.Errorf("OK without edits must keep stored login, got %v", got)
	}

	// B cancels back to the accounts page without saving.
	if m.updateAccounts(1<<DeviceIDJoypadA) != MenuActionNone || m.page != menuPageOSK {
		t.Fatalf("expected OSK, page=%v", m.page)
	}
	m.kb.buf = []rune("changed")
	if m.updateOSK(1<<DeviceIDJoypadB) != MenuActionNone || m.page != menuPageAccounts {
		t.Errorf("B must cancel back to accounts page, page=%v", m.page)
	}
	if got := settings.Snapshot().ScreenscraperUser; got == nil || *got != "myuser" {
		t.Errorf("cancel must not save, got %v", got)
	}
}

func TestMenuUpdateProgressScreen(t *testing.T) {
	m := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())
	m.Open(false, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	m.mu.Lock()
	m.update = &Update{Available: true, Board: "h700", DownloadURL: srv.URL, AssetSize: 1}
	m.mu.Unlock()
	m.page = menuPageUpdateConfirm
	m.cursor = 0

	// A on "Install & Reboot" switches to the dedicated progress screen.
	if act := m.updateConfirm(1 << DeviceIDJoypadA); act != MenuActionNone {
		t.Fatalf("expected MenuActionNone, got %v", act)
	}
	if m.page != menuPageUpdateProgress || !m.isBusy() {
		t.Fatalf("expected progress page with install in flight, page=%v busy=%v", m.page, m.isBusy())
	}

	// Input is locked on the progress screen: nothing navigates or cancels.
	if act := m.Update(); act != MenuActionNone {
		t.Fatalf("progress screen must swallow input, got %v", act)
	}
	if m.page != menuPageUpdateProgress {
		t.Fatalf("progress page changed by input, page=%v", m.page)
	}

	// The failed install returns to the dialog with the error surfaced.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.Update() // applies the result the install worker posts
		if m.page == menuPageUpdateConfirm && !m.isBusy() && m.getStatus() != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if m.page != menuPageUpdateConfirm || m.isBusy() {
		t.Fatalf("expected return to confirm dialog after failure, page=%v busy=%v", m.page, m.isBusy())
	}
	if st := m.getStatus(); !strings.Contains(st, "Update failed") {
		t.Fatalf("expected failure status, got %q", st)
	}

	// Cancel returns to main and clears the flow.
	if act := m.updateConfirm(1 << DeviceIDJoypadB); act != MenuActionNone || m.page != menuPageMain {
		t.Fatalf("expected back on main, page=%v act=%v", m.page, act)
	}
}

func TestMenuOSKEmptySubmitRejected(t *testing.T) {
	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	m := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())
	m.BindAccounts(settings, nil)
	m.Open(false, "")
	m.page = menuPageAccounts
	m.cursor = 0
	if m.updateAccounts(1<<DeviceIDJoypadA) != MenuActionNone || m.page != menuPageOSK {
		t.Fatalf("expected OSK, page=%v", m.page)
	}
	m.kb.buf = nil
	m.submitOSK()
	if m.page != menuPageOSK {
		t.Errorf("empty submit must stay on OSK page, got %v", m.page)
	}
	if m.getStatus() == "" {
		t.Errorf("empty submit must surface an error message")
	}
}

func TestMenuOSKCancelReturnsToWiFi(t *testing.T) {
	m := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())
	m.Open(false, "")
	m.page = menuPageWiFi
	m.openOSK(m.wifiOSK(WiFiNetwork{SSID: "CoffeeShop"}, ""))
	if m.page != menuPageOSK || m.oskReq.heading != "Password: CoffeeShop" {
		t.Fatalf("unexpected OSK state: page=%v heading=%q", m.page, m.oskReq.heading)
	}
	if !m.oskReq.masked {
		t.Errorf("wifi passphrase prompt must be masked")
	}
	m.kb.buf = []rune("hunter2")
	if m.updateOSK(1<<DeviceIDJoypadB) != MenuActionNone || m.page != menuPageWiFi {
		t.Errorf("B must return to the wifi page, got %v", m.page)
	}
}

// stubSavestates records savestate backend calls for menu page tests.
type stubSavestates struct {
	slots   []SavestateSlot
	active  int
	saved   []int
	loaded  []int
	deleted []int
}

func (s *stubSavestates) SaveStateSlot(slot int) error {
	s.saved = append(s.saved, slot)
	s.slots[slot].Exists = true
	s.active = (slot + 1) % len(s.slots)
	return nil
}

func (s *stubSavestates) ActiveStateSlot() int { return s.active }

func (s *stubSavestates) Slots() []SavestateSlot { return s.slots }

func (s *stubSavestates) LoadState(slot int) error {
	s.loaded = append(s.loaded, slot)
	return nil
}

func (s *stubSavestates) DeleteState(slot int) error {
	s.deleted = append(s.deleted, slot)
	return nil
}

func (s *stubSavestates) Thumbnail(int) (image.Image, bool) { return nil, false }

func TestMenuSaveLoadEntries(t *testing.T) {
	slots := make([]SavestateSlot, 8)
	for i := range slots {
		slots[i].Slot = i
	}
	slots[0] = SavestateSlot{Slot: 0, Exists: true, ModTime: time.Now()}
	backend := &stubSavestates{slots: slots, active: 1}
	m := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())
	m.SetSavestates(backend)

	// Save without a backend is inert instead of panicking.
	plain := NewMenu(nil, nil, newStubWiFi(), newStubBluetooth())
	plain.Open(true, "Test")
	plain.cursor = 1 // Save
	if act := plain.updateMain(1 << DeviceIDJoypadA); act != MenuActionNone || !plain.IsOpen() {
		t.Fatalf("expected an inert save without a backend, act=%v open=%v", act, plain.IsOpen())
	}

	m.Open(true, "Test")
	if len(m.ssSlots) != len(backend.slots) {
		t.Fatalf("expected %d slots, got %d", len(backend.slots), len(m.ssSlots))
	}
	if m.ssSlot != 1 {
		t.Fatalf("expected the preview to open on the active empty slot 1, got %d", m.ssSlot)
	}

	items := m.mainItems()
	saveRow, loadRow := -1, -1
	for i, it := range items {
		switch it.id {
		case mainItemSave:
			saveRow = i
		case mainItemLoad:
			loadRow = i
		}
	}
	if saveRow != 1 || loadRow != 2 {
		t.Fatalf("unexpected Save/Load rows: %d/%d", saveRow, loadRow)
	}

	// Focusing Save seeds the preview from the shortcut's active slot.
	m.ssSlot = 0
	m.updateMain(1 << DeviceIDJoypadDown)
	if m.cursor != saveRow || m.ssSlot != backend.active {
		t.Fatalf("expected Save on slot %d, cursor=%d slot=%d", backend.active, m.cursor, m.ssSlot)
	}

	// Left/right walk the slots while Save is focused.
	m.updateMain(1 << DeviceIDJoypadRight)
	if m.ssSlot != 2 {
		t.Fatalf("expected slot 2 after Right, got %d", m.ssSlot)
	}

	// A saves into the previewed empty slot and keeps the preview there.
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuActionNone {
		t.Fatalf("expected the save to stay in the menu, act=%v", act)
	}
	if len(backend.saved) != 1 || backend.saved[0] != 2 {
		t.Fatalf("expected SaveStateSlot(2), got %v", backend.saved)
	}
	if m.ssSlot != 2 {
		t.Fatalf("expected the preview to stay on the saved slot 2, got %d", m.ssSlot)
	}

	// Load opens on the newest state and A restores it.
	m.updateMain(1 << DeviceIDJoypadDown)
	if m.cursor != loadRow || m.ssSlot != 0 {
		t.Fatalf("expected Load on newest slot 0, cursor=%d slot=%d", m.cursor, m.ssSlot)
	}
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuActionClose || m.IsOpen() {
		t.Fatalf("expected MenuActionClose on load, act=%v open=%v", act, m.IsOpen())
	}
	if len(backend.loaded) != 1 || backend.loaded[0] != 0 {
		t.Fatalf("expected LoadState(0), got %v", backend.loaded)
	}

	// Saving over an occupied slot asks first; B keeps the state.
	m.Open(true, "Test")
	m.cursor = saveRow
	m.ssSlot = 0
	m.updateMain(1 << DeviceIDJoypadA)
	if m.ssConfirmSlot != 0 {
		t.Fatalf("expected an overwrite prompt for slot 0, got %d", m.ssConfirmSlot)
	}
	if len(backend.saved) != 1 {
		t.Fatalf("A must not save before confirmation, got %v", backend.saved)
	}
	m.updateMain(1 << DeviceIDJoypadB)
	if m.ssConfirmSlot != -1 {
		t.Fatalf("expected the prompt dismissed, got %d", m.ssConfirmSlot)
	}

	// Confirming the prompt overwrites the previewed slot.
	m.updateMain(1 << DeviceIDJoypadA)
	m.updateMain(1 << DeviceIDJoypadA)
	if len(backend.saved) != 2 || backend.saved[1] != 0 {
		t.Fatalf("expected overwrite of slot 0, got %v", backend.saved)
	}

	// X deletes the previewed slot.
	m.cursor = loadRow
	m.ssSlot = 0
	m.updateMain(1 << DeviceIDJoypadX)
	if len(backend.deleted) != 1 || backend.deleted[0] != 0 {
		t.Fatalf("expected DeleteState(0), got %v", backend.deleted)
	}
}
