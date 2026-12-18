package main

import (
	"errors"
	"image"
	"maps"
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

	ps := &Audio{settings: s1}
	ps.setVolume(65, false)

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

	ps2 := &Audio{settings: s2}
	ps2.restoreVolume()
	power2 := NewPower(PowerDeps{Settings: s2})
	defer power2.Close()
	if ps2.volume() != 65 || power2.Brightness() != 7 {
		t.Fatalf("expected restored vol=65 bright=7, got %d/%d", ps2.volume(), power2.Brightness())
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
	m := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})

	m.Open(false, "")
	sysItems := m.mainItems()
	wantSystem := []string{"Wi-Fi", "Bluetooth", "Interface", "Check for updates", "Power off"}
	if len(sysItems) != len(wantSystem) {
		t.Fatalf("expected %d system rows, got %+v", len(wantSystem), sysItems)
	}
	for i, want := range wantSystem {
		if sysItems[i].name != want {
			t.Fatalf("system row %d = %q, want %q", i, sysItems[i].name, want)
		}
		if sysItems[i].open == nil {
			t.Fatalf("system row %q has no action", want)
		}
	}

	m.Open(true, "Super Mario")
	gameItems := m.mainItems()
	wantGame := []string{"Continue", "Save", "Load", "Options", "Quit"}
	if len(gameItems) != len(wantGame) {
		t.Fatalf("expected %d in-game rows, got %+v", len(wantGame), gameItems)
	}
	for i, want := range wantGame {
		if gameItems[i].name != want {
			t.Fatalf("in-game row %d = %q, want %q", i, gameItems[i].name, want)
		}
		if gameItems[i].open == nil {
			t.Fatalf("in-game row %q has no action", want)
		}
	}

	// Continue closes the menu so the game resumes.
	m.cur().sel = 0
	if act := m.updateMain(1 << DeviceIDJoypadA); act != signalClose || m.IsOpen() {
		t.Fatalf("expected signalClose on Continue, act=%v open=%v", act, m.IsOpen())
	}

	m.Open(true, "Super Mario")
	m.cur().sel = 4
	if act := m.updateMain(1 << DeviceIDJoypadA); act != signalQuitGame {
		t.Fatalf("expected signalQuitGame, got %v", act)
	}
	if m.IsOpen() {
		t.Fatalf("expected menu to close on Quit Game")
	}

	// Power off is a launcher entry: the in-game menu only leaves the game.
	m.Open(false, "")
	m.cur().sel = 4
	if act := m.updateMain(1 << DeviceIDJoypadA); act != signalPoweroff {
		t.Fatalf("expected signalPoweroff, got %v", act)
	}
}

// stubCoreOptions records ApplyOptions calls for menu page tests.
type stubCoreOptions struct {
	options []CoreOption
	applied []appliedCoreOptions
	err     error
}

type appliedCoreOptions struct {
	values map[string]string
	scope  CoreOptionScope
}

func (s *stubCoreOptions) Options() []CoreOption { return s.options }

func (s *stubCoreOptions) ApplyOptions(values map[string]string, scope CoreOptionScope) error {
	if s.err != nil {
		return s.err
	}
	s.applied = append(s.applied, appliedCoreOptions{values: maps.Clone(values), scope: scope})
	return nil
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
	m := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})
	m.SetCoreOptions(backend)
	m.Open(true, "Test")

	// Without a backend bound, selecting Core Options must not enter the page.
	plain := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})
	plain.Open(true, "Test")
	plain.cur().sel = 3 // Options
	if act := plain.updateMain(1 << DeviceIDJoypadA); act != signalNone || plain.page != menuPageOptions {
		t.Fatalf("expected the Options page, page=%v act=%v", plain.page, act)
	}
	plain.cur().sel = 2 // Core Options
	if act := plain.updateOptions(1 << DeviceIDJoypadA); act != signalNone || plain.page != menuPageOptions {
		t.Fatalf("expected to stay on Options without core options, page=%v act=%v", plain.page, act)
	}

	m.cur().sel = 3 // Options
	if act := m.updateMain(1 << DeviceIDJoypadA); act != signalNone || m.page != menuPageOptions {
		t.Fatalf("expected options page, page=%v act=%v", m.page, act)
	}
	m.cur().sel = 2 // Core Options
	if act := m.updateOptions(1 << DeviceIDJoypadA); act != signalNone || m.page != menuPageGameSettings {
		t.Fatalf("expected core options page, page=%v act=%v", m.page, act)
	}
	if len(m.gs.items) != 2 {
		t.Fatalf("expected 2 options, got %d", len(m.gs.items))
	}

	// Right stages a change; the backend is untouched until a save.
	m.updateGameSettings(1 << DeviceIDJoypadRight)
	if len(backend.applied) != 0 {
		t.Fatalf("editing reached the core: %+v", backend.applied)
	}
	if m.gs.draft["region"] != "ntsc-u" || m.gs.items[0].Value != "ntsc-u" {
		t.Fatalf("draft = %v value = %q", m.gs.draft, m.gs.items[0].Value)
	}

	// Left stages the previous choice.
	m.updateGameSettings(1 << DeviceIDJoypadLeft)
	if m.gs.draft["region"] != "auto" || m.gs.items[0].Value != "auto" {
		t.Fatalf("draft = %v value = %q", m.gs.draft, m.gs.items[0].Value)
	}

	// Down to the choice-less option; Left/Right must not add a draft entry.
	m.updateGameSettings(1 << DeviceIDJoypadDown)
	if m.cur().sel != 1 {
		t.Fatalf("expected cursor 1, got %d", m.cur().Cursor())
	}
	m.updateGameSettings(1<<DeviceIDJoypadLeft | 1<<DeviceIDJoypadRight)
	if _, ok := m.gs.draft["locked"]; ok {
		t.Fatalf("choice-less option was staged: %v", m.gs.draft)
	}

	// X resets the focused option to its default in the draft.
	m.updateGameSettings(1 << DeviceIDJoypadUp)
	m.updateGameSettings(1 << DeviceIDJoypadRight)
	m.updateGameSettings(1 << DeviceIDJoypadX)
	if m.gs.draft["region"] != "auto" || m.gs.items[0].Value != "auto" {
		t.Fatalf("X did not reset the draft: %v", m.gs.draft)
	}

	// B opens the save-scope prompt; B again returns to the list.
	m.updateGameSettings(1 << DeviceIDJoypadB)
	if !m.gs.saveAsk || m.page != menuPageGameSettings {
		t.Fatalf("expected save prompt, prompt=%v page=%v", m.gs.saveAsk, m.page)
	}
	m.updateGameSettings(1 << DeviceIDJoypadB)
	if m.gs.saveAsk || m.page != menuPageGameSettings {
		t.Fatalf("B should return to the list, prompt=%v page=%v", m.gs.saveAsk, m.page)
	}

	// X in the prompt discards the draft and leaves; nothing was saved.
	m.updateGameSettings(1 << DeviceIDJoypadB)
	m.updateGameSettings(1 << DeviceIDJoypadX)
	if m.gs.saveAsk || m.page != menuPageOptions || len(backend.applied) != 0 {
		t.Fatalf("discard: prompt=%v page=%v applied=%v", m.gs.saveAsk, m.page, backend.applied)
	}

	// Re-enter, stage a change and save it for this game.
	m.cur().sel = 2
	m.updateOptions(1 << DeviceIDJoypadA)
	m.updateGameSettings(1 << DeviceIDJoypadRight)
	m.updateGameSettings(1 << DeviceIDJoypadB)
	m.updateGameSettings(1 << DeviceIDJoypadA)
	if len(backend.applied) != 1 || backend.applied[0].scope != CoreOptionsForGame {
		t.Fatalf("game save = %+v", backend.applied)
	}
	if backend.applied[0].values["region"] != "ntsc-u" || m.page != menuPageOptions {
		t.Fatalf("game save values = %v page=%v", backend.applied[0].values, m.page)
	}

	// Re-enter and save for the core.
	m.cur().sel = 2
	m.updateOptions(1 << DeviceIDJoypadA)
	m.updateGameSettings(1 << DeviceIDJoypadRight)
	m.updateGameSettings(1 << DeviceIDJoypadB)
	m.updateGameSettings(1 << DeviceIDJoypadRight) // choose Always
	m.updateGameSettings(1 << DeviceIDJoypadA)
	if len(backend.applied) != 2 || backend.applied[1].scope != CoreOptionsForCore {
		t.Fatalf("core save = %+v", backend.applied)
	}

	// A failed save keeps the prompt open and reports the error.
	backend.err = errors.New("disk full")
	m.cur().sel = 2
	m.updateOptions(1 << DeviceIDJoypadA)
	m.updateGameSettings(1 << DeviceIDJoypadRight)
	m.updateGameSettings(1 << DeviceIDJoypadB)
	m.updateGameSettings(1 << DeviceIDJoypadA)
	if !m.gs.saveAsk || m.page != menuPageGameSettings {
		t.Fatalf("failed save closed the prompt, prompt=%v page=%v", m.gs.saveAsk, m.page)
	}
	if m.getStatus() == "" {
		t.Fatal("failed save did not report an error")
	}
	backend.err = nil

	// With no draft, B leaves without a prompt.
	m.updateGameSettings(1 << DeviceIDJoypadX) // discard the failed draft, back to Options
	m.cur().sel = 2
	m.updateOptions(1 << DeviceIDJoypadA)
	if act := m.updateGameSettings(1 << DeviceIDJoypadB); act != signalNone || m.page != menuPageOptions {
		t.Fatalf("expected back on options page, page=%v act=%v", m.page, act)
	}
	if act := m.updateOptions(1 << DeviceIDJoypadB); act != signalNone || m.page != menuPageMain {
		t.Fatalf("expected back on main page, page=%v act=%v", m.page, act)
	}
}

func TestMenuCloseDropsCoreOptionDraft(t *testing.T) {
	backend := &stubCoreOptions{options: []CoreOption{
		{Key: "region", Label: "Region", Default: "auto", Value: "auto",
			Choices: []CoreOptionChoice{{Value: "auto"}, {Value: "pal"}}},
	}}
	m := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})
	m.SetCoreOptions(backend)
	m.Open(true, "Test")
	m.enterGameSettings()
	m.updateGameSettings(1 << DeviceIDJoypadRight)
	if m.gs.draft == nil {
		t.Fatal("expected a staged edit")
	}

	m.Close()
	if m.gs.draft != nil || m.gs.saveAsk {
		t.Fatalf("close kept the draft: %v prompt=%v", m.gs.draft, m.gs.saveAsk)
	}
	if len(backend.applied) != 0 {
		t.Fatalf("close applied staged edits: %+v", backend.applied)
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
	m := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})

	// Single-disc games never get a tray entry.
	m.SetDiscs(&stubDiscs{count: 1})
	m.Open(true, "Test")
	for _, it := range m.mainItems() {
		if it.name == "Switch disc" {
			t.Fatal("single-disc game must not offer a swap entry")
		}
	}

	discs := &stubDiscs{count: 3}
	m.SetDiscs(discs)
	m.Open(true, "Test")
	items := m.mainItems()
	diskRow := -1
	for i, it := range items {
		if it.name == "Switch disc" {
			diskRow = i
			if it.value != "1/3" {
				t.Fatalf("expected tray value 1/3, got %q", it.value)
			}
		}
	}
	if diskRow < 0 {
		t.Fatal("expected a swap entry for a multi-disc game")
	}

	m.cur().sel = diskRow
	if act := m.updateMain(1 << DeviceIDJoypadA); act != signalNone || !m.trayOpen {
		t.Fatalf("expected disc tray, trayOpen=%v act=%v", m.trayOpen, act)
	}
	if m.tray.sel != 0 {
		t.Fatalf("expected cursor on the inserted disc, got %d", m.tray.Cursor())
	}

	// A inserts the focused disc, closes the menu and raises the swap notice.
	m.updateDiscTray(1 << DeviceIDJoypadDown)
	if act := m.updateDiscTray(1 << DeviceIDJoypadA); act != signalDiscSwapped {
		t.Fatalf("expected signalDiscSwapped after inserting a disc, got %v", act)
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
		if it.name == "Switch disc" {
			if it.value != "2/3" {
				t.Fatalf("expected tray value 2/3 after the swap, got %q", it.value)
			}
			m.cur().sel = i
		}
	}
	m.updateMain(1 << DeviceIDJoypadA)
	if act := m.updateDiscTray(1 << DeviceIDJoypadB); act != signalNone || m.trayOpen || m.page != menuPageMain {
		t.Fatalf("expected back on the main page, trayOpen=%v page=%v act=%v", m.trayOpen, m.page, act)
	}
	if len(discs.swapped) != 1 {
		t.Fatalf("expected no further swaps, got %v", discs.swapped)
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

func TestMenuScreenScraperPage(t *testing.T) {
	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	scraper := &Scraper{queued: make(chan struct{}, 1)}
	m := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth(), Settings: settings, Scraper: scraper})
	m.Open(false, "")

	// The Interface page hosts the ScreenScraper account entry.
	m.cur().sel = 2
	if act := m.updateMain(1 << DeviceIDJoypadA); act != signalNone || m.page != menuPageInterface {
		t.Fatalf("expected interface page, got page=%v act=%v", m.page, act)
	}
	m.cur().sel = 2 // Theme, Interface sounds, ScreenScraper account
	if act := m.updateInterface(1 << DeviceIDJoypadA); act != signalNone || m.page != menuPageScreenScraper {
		t.Fatalf("expected ScreenScraper page, got page=%v act=%v", m.page, act)
	}

	// The page renders both credential rows, unset on a fresh settings store.
	if got := m.screenScraperItems(); len(got) != 2 || got[0].value != "Not set" || got[1].value != "Not set" {
		t.Fatalf("expected two unset credential rows, got %+v", got)
	}

	// Login row opens an unmasked, empty keyboard; submitting stores the value.
	if m.updateScreenScraper(1<<DeviceIDJoypadA) != signalNone || m.osk == nil {
		t.Fatalf("expected OSK from login row, page=%v", m.page)
	}
	if m.osk.req.masked {
		t.Errorf("login prompt must not be masked")
	}
	if got := m.osk.kb.text(); got != "" {
		t.Errorf("login prompt must start empty, got %q", got)
	}
	if !strings.Contains(m.osk.req.hint, "not set") {
		t.Errorf("login hint must report the stored state, got %q", m.osk.req.hint)
	}
	m.osk.kb.buf = []rune("myuser")
	m.submitOSK()
	if m.page != menuPageScreenScraper {
		t.Fatalf("expected return to ScreenScraper page, got %v", m.page)
	}
	if got := settings.Snapshot().ScreenscraperUser; got == nil || *got != "myuser" {
		t.Errorf("ScreenscraperUser = %v, want myuser", got)
	}

	// Password row opens a masked keyboard and masks the stored value in its row.
	m.cur().sel = 1
	if m.updateScreenScraper(1<<DeviceIDJoypadA) != signalNone || m.osk == nil {
		t.Fatalf("expected OSK from password row, page=%v", m.page)
	}
	if !m.osk.req.masked {
		t.Errorf("password prompt must be masked")
	}
	m.osk.kb.buf = []rune("secret")
	m.submitOSK()
	if got := settings.Snapshot().ScreenscraperPassword; got == nil || *got != "secret" {
		t.Errorf("ScreenscraperPassword = %v, want secret", got)
	}
	if got := m.screenScraperItems()[1].value; got != "******" {
		t.Errorf("password row must mask the secret, got %q", got)
	}

	// Reopening the login never prefills the stored credential, and an empty
	// submit is rejected like every other required prompt.
	m.cur().sel = 0
	if m.updateScreenScraper(1<<DeviceIDJoypadA) != signalNone || m.osk == nil {
		t.Fatalf("expected OSK from login row, page=%v", m.page)
	}
	if got := m.osk.kb.text(); got != "" {
		t.Errorf("login prompt must never prefill the stored value, got %q", got)
	}
	if !strings.Contains(m.osk.req.hint, "set") {
		t.Errorf("reopened login hint must report the stored state, got %q", m.osk.req.hint)
	}
	m.submitOSK()
	if m.osk == nil {
		t.Errorf("empty submit must keep the OSK open")
	}
	if got := settings.Snapshot().ScreenscraperUser; got == nil || *got != "myuser" {
		t.Errorf("rejected submit must keep the login, got %v", got)
	}

	// B cancels the OSK overlay without saving; the page never changed.
	m.cur().sel = 1
	if m.updateScreenScraper(1<<DeviceIDJoypadA) != signalNone || m.osk == nil {
		t.Fatalf("expected OSK, page=%v", m.page)
	}
	m.osk.kb.buf = []rune("changed")
	if m.updateOSK(1<<DeviceIDJoypadB) != signalNone || m.osk != nil || m.page != menuPageScreenScraper {
		t.Errorf("B must cancel the OSK back to the ScreenScraper page, page=%v", m.page)
	}
	if got := settings.Snapshot().ScreenscraperPassword; got == nil || *got != "secret" {
		t.Errorf("cancel must not save, got %v", got)
	}
}

func TestMenuOSKEmptySubmitRejected(t *testing.T) {
	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	m := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth(), Settings: settings})
	m.Open(false, "")
	m.openOSK(oskRequest{heading: "ScreenScraper login", submit: func(string) {}})
	m.osk.kb.buf = nil
	m.submitOSK()
	if m.osk == nil {
		t.Errorf("empty submit must keep the OSK open")
	}
	if m.getStatus() == "" {
		t.Errorf("empty submit must surface an error message")
	}
}

func TestMenuOSKCancelReturnsToWiFi(t *testing.T) {
	m := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})
	m.Open(false, "")
	m.page = menuPageWiFi
	m.openOSK(m.wifiOSK(WiFiNetwork{SSID: "CoffeeShop"}, ""))
	if m.osk == nil || m.osk.req.heading != "Password: CoffeeShop" {
		t.Fatalf("unexpected OSK state: page=%v req=%+v", m.page, m.osk.req)
	}
	if !m.osk.req.masked {
		t.Errorf("wifi passphrase prompt must be masked")
	}
	m.osk.kb.buf = []rune("hunter2")
	if m.updateOSK(1<<DeviceIDJoypadB) != signalNone || m.osk != nil || m.page != menuPageWiFi {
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

func (s *stubSavestates) CompactSlots() error { return nil }

func (s *stubSavestates) Thumbnail(int) (image.Image, bool) { return nil, false }

func TestMenuSaveLoadEntries(t *testing.T) {
	slots := make([]SavestateSlot, 8)
	for i := range slots {
		slots[i].Slot = i
	}
	slots[0] = SavestateSlot{Slot: 0, Exists: true, ModTime: time.Now()}
	backend := &stubSavestates{slots: slots, active: 1}
	m := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})
	m.SetSavestates(backend)

	// Save without a backend is inert instead of panicking.
	plain := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})
	plain.Open(true, "Test")
	plain.cur().sel = 1 // Save
	if act := plain.updateMain(1 << DeviceIDJoypadA); act != signalNone || !plain.IsOpen() {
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
		switch it.name {
		case "Save":
			saveRow = i
		case "Load":
			loadRow = i
		}
	}
	if saveRow != 1 || loadRow != 2 {
		t.Fatalf("unexpected Save/Load rows: %d/%d", saveRow, loadRow)
	}

	// Focusing Save seeds the preview from the shortcut's active slot.
	m.ssSlot = 0
	m.updateMain(1 << DeviceIDJoypadDown)
	if m.cur().sel != saveRow || m.ssSlot != backend.active {
		t.Fatalf("expected Save on slot %d, cursor=%d slot=%d", backend.active, m.cur().sel, m.ssSlot)
	}

	// Left/right walk the slots while Save is focused.
	m.updateMain(1 << DeviceIDJoypadRight)
	if m.ssSlot != 2 {
		t.Fatalf("expected slot 2 after Right, got %d", m.ssSlot)
	}

	// A saves into the previewed empty slot and keeps the preview there.
	if act := m.updateMain(1 << DeviceIDJoypadA); act != signalNone {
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
	if m.cur().sel != loadRow || m.ssSlot != 0 {
		t.Fatalf("expected Load on newest slot 0, cursor=%d slot=%d", m.cur().sel, m.ssSlot)
	}
	if act := m.updateMain(1 << DeviceIDJoypadA); act != signalClose || m.IsOpen() {
		t.Fatalf("expected signalClose on load, act=%v open=%v", act, m.IsOpen())
	}
	if len(backend.loaded) != 1 || backend.loaded[0] != 0 {
		t.Fatalf("expected LoadState(0), got %v", backend.loaded)
	}

	// Saving over an occupied slot asks first; B keeps the state.
	m.Open(true, "Test")
	m.cur().sel = saveRow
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
	m.cur().sel = loadRow
	m.ssSlot = 0
	m.updateMain(1 << DeviceIDJoypadX)
	if len(backend.deleted) != 1 || backend.deleted[0] != 0 {
		t.Fatalf("expected DeleteState(0), got %v", backend.deleted)
	}
}
