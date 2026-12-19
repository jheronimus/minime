package shell

import (
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/platformtest"
)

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
	m := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth()})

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
	if act := m.updateMain(1 << platform.DeviceIDJoypadA); act != SignalClose || m.IsOpen() {
		t.Fatalf("expected SignalClose on Continue, act=%v open=%v", act, m.IsOpen())
	}

	m.Open(true, "Super Mario")
	m.cur().sel = 4
	if act := m.updateMain(1 << platform.DeviceIDJoypadA); act != SignalQuitGame {
		t.Fatalf("expected SignalQuitGame, got %v", act)
	}
	if m.IsOpen() {
		t.Fatalf("expected menu to close on Quit Game")
	}

	// platform.Power off is a launcher entry: the in-game menu only leaves the game.
	m.Open(false, "")
	m.cur().sel = 4
	if act := m.updateMain(1 << platform.DeviceIDJoypadA); act != SignalPoweroff {
		t.Fatalf("expected SignalPoweroff, got %v", act)
	}
}

// stubCoreOptions records ApplyOptions calls for menu page tests.
type stubCoreOptions struct {
	options []game.CoreOption
	applied []appliedCoreOptions
	err     error
}

type appliedCoreOptions struct {
	values map[string]string
	scope  game.CoreOptionScope
}

func (s *stubCoreOptions) Options() []game.CoreOption { return s.options }

func (s *stubCoreOptions) ApplyOptions(values map[string]string, scope game.CoreOptionScope) error {
	if s.err != nil {
		return s.err
	}
	s.applied = append(s.applied, appliedCoreOptions{values: maps.Clone(values), scope: scope})
	return nil
}

func TestMenuGameSettingsPage(t *testing.T) {
	backend := &stubCoreOptions{options: []game.CoreOption{
		{
			Key: "region", Label: "Region", Default: "auto", Value: "auto",
			Choices: []game.CoreOptionChoice{
				{Value: "auto", Label: "Auto"},
				{Value: "ntsc-u", Label: "NTSC-U"},
				{Value: "pal", Label: "PAL"},
			},
		},
		{Key: "locked", Label: "Locked", Default: "on", Value: "on"},
	}}
	m := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth()})
	m.SetCoreOptions(backend)
	m.Open(true, "Test")

	// Without a backend bound, selecting game.Core Options must not enter the page.
	plain := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth()})
	plain.Open(true, "Test")
	plain.cur().sel = 3 // Options
	if act := plain.updateMain(1 << platform.DeviceIDJoypadA); act != signalNone || plain.page != menuPageOptions {
		t.Fatalf("expected the Options page, page=%v act=%v", plain.page, act)
	}
	plain.cur().sel = 2 // game.Core Options
	if act := plain.updateOptions(1 << platform.DeviceIDJoypadA); act != signalNone || plain.page != menuPageOptions {
		t.Fatalf("expected to stay on Options without core options, page=%v act=%v", plain.page, act)
	}

	m.cur().sel = 3 // Options
	if act := m.updateMain(1 << platform.DeviceIDJoypadA); act != signalNone || m.page != menuPageOptions {
		t.Fatalf("expected options page, page=%v act=%v", m.page, act)
	}
	m.cur().sel = 2 // game.Core Options
	if act := m.updateOptions(1 << platform.DeviceIDJoypadA); act != signalNone || m.page != menuPageGameSettings {
		t.Fatalf("expected core options page, page=%v act=%v", m.page, act)
	}
	if len(m.gs.items) != 2 {
		t.Fatalf("expected 2 options, got %d", len(m.gs.items))
	}

	// Right stages a change; the backend is untouched until a save.
	m.updateGameSettings(1 << platform.DeviceIDJoypadRight)
	if len(backend.applied) != 0 {
		t.Fatalf("editing reached the core: %+v", backend.applied)
	}
	if m.gs.draft["region"] != "ntsc-u" || m.gs.items[0].Value != "ntsc-u" {
		t.Fatalf("draft = %v value = %q", m.gs.draft, m.gs.items[0].Value)
	}

	// Left stages the previous choice.
	m.updateGameSettings(1 << platform.DeviceIDJoypadLeft)
	if m.gs.draft["region"] != "auto" || m.gs.items[0].Value != "auto" {
		t.Fatalf("draft = %v value = %q", m.gs.draft, m.gs.items[0].Value)
	}

	// Down to the choice-less option; Left/Right must not add a draft entry.
	m.updateGameSettings(1 << platform.DeviceIDJoypadDown)
	if m.cur().sel != 1 {
		t.Fatalf("expected cursor 1, got %d", m.cur().Cursor())
	}
	m.updateGameSettings(1<<platform.DeviceIDJoypadLeft | 1<<platform.DeviceIDJoypadRight)
	if _, ok := m.gs.draft["locked"]; ok {
		t.Fatalf("choice-less option was staged: %v", m.gs.draft)
	}

	// X resets the focused option to its default in the draft.
	m.updateGameSettings(1 << platform.DeviceIDJoypadUp)
	m.updateGameSettings(1 << platform.DeviceIDJoypadRight)
	m.updateGameSettings(1 << platform.DeviceIDJoypadX)
	if m.gs.draft["region"] != "auto" || m.gs.items[0].Value != "auto" {
		t.Fatalf("X did not reset the draft: %v", m.gs.draft)
	}

	// B opens the save-scope prompt; B again returns to the list.
	m.updateGameSettings(1 << platform.DeviceIDJoypadB)
	if !m.gs.saveAsk || m.page != menuPageGameSettings {
		t.Fatalf("expected save prompt, prompt=%v page=%v", m.gs.saveAsk, m.page)
	}
	m.updateGameSettings(1 << platform.DeviceIDJoypadB)
	if m.gs.saveAsk || m.page != menuPageGameSettings {
		t.Fatalf("B should return to the list, prompt=%v page=%v", m.gs.saveAsk, m.page)
	}

	// X in the prompt discards the draft and leaves; nothing was saved.
	m.updateGameSettings(1 << platform.DeviceIDJoypadB)
	m.updateGameSettings(1 << platform.DeviceIDJoypadX)
	if m.gs.saveAsk || m.page != menuPageOptions || len(backend.applied) != 0 {
		t.Fatalf("discard: prompt=%v page=%v applied=%v", m.gs.saveAsk, m.page, backend.applied)
	}

	// Re-enter, stage a change and save it for this game.
	m.cur().sel = 2
	m.updateOptions(1 << platform.DeviceIDJoypadA)
	m.updateGameSettings(1 << platform.DeviceIDJoypadRight)
	m.updateGameSettings(1 << platform.DeviceIDJoypadB)
	m.updateGameSettings(1 << platform.DeviceIDJoypadA)
	if len(backend.applied) != 1 || backend.applied[0].scope != game.CoreOptionsForGame {
		t.Fatalf("game save = %+v", backend.applied)
	}
	if backend.applied[0].values["region"] != "ntsc-u" || m.page != menuPageOptions {
		t.Fatalf("game save values = %v page=%v", backend.applied[0].values, m.page)
	}

	// Re-enter and save for the core.
	m.cur().sel = 2
	m.updateOptions(1 << platform.DeviceIDJoypadA)
	m.updateGameSettings(1 << platform.DeviceIDJoypadRight)
	m.updateGameSettings(1 << platform.DeviceIDJoypadB)
	m.updateGameSettings(1 << platform.DeviceIDJoypadRight) // choose Always
	m.updateGameSettings(1 << platform.DeviceIDJoypadA)
	if len(backend.applied) != 2 || backend.applied[1].scope != game.CoreOptionsForCore {
		t.Fatalf("core save = %+v", backend.applied)
	}

	// A failed save keeps the prompt open and reports the error.
	backend.err = errors.New("disk full")
	m.cur().sel = 2
	m.updateOptions(1 << platform.DeviceIDJoypadA)
	m.updateGameSettings(1 << platform.DeviceIDJoypadRight)
	m.updateGameSettings(1 << platform.DeviceIDJoypadB)
	m.updateGameSettings(1 << platform.DeviceIDJoypadA)
	if !m.gs.saveAsk || m.page != menuPageGameSettings {
		t.Fatalf("failed save closed the prompt, prompt=%v page=%v", m.gs.saveAsk, m.page)
	}
	if m.getStatus() == "" {
		t.Fatal("failed save did not report an error")
	}
	backend.err = nil

	// With no draft, B leaves without a prompt.
	m.updateGameSettings(1 << platform.DeviceIDJoypadX) // discard the failed draft, back to Options
	m.cur().sel = 2
	m.updateOptions(1 << platform.DeviceIDJoypadA)
	if act := m.updateGameSettings(1 << platform.DeviceIDJoypadB); act != signalNone || m.page != menuPageOptions {
		t.Fatalf("expected back on options page, page=%v act=%v", m.page, act)
	}
	if act := m.updateOptions(1 << platform.DeviceIDJoypadB); act != signalNone || m.page != menuPageMain {
		t.Fatalf("expected back on main page, page=%v act=%v", m.page, act)
	}
}

func TestMenuCloseDropsCoreOptionDraft(t *testing.T) {
	backend := &stubCoreOptions{options: []game.CoreOption{
		{Key: "region", Label: "Region", Default: "auto", Value: "auto",
			Choices: []game.CoreOptionChoice{{Value: "auto"}, {Value: "pal"}}},
	}}
	m := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth()})
	m.SetCoreOptions(backend)
	m.Open(true, "Test")
	m.enterGameSettings()
	m.updateGameSettings(1 << platform.DeviceIDJoypadRight)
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
	m := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth()})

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
	if act := m.updateMain(1 << platform.DeviceIDJoypadA); act != signalNone || !m.trayOpen {
		t.Fatalf("expected disc tray, trayOpen=%v act=%v", m.trayOpen, act)
	}
	if m.tray.sel != 0 {
		t.Fatalf("expected cursor on the inserted disc, got %d", m.tray.Cursor())
	}

	// A inserts the focused disc, closes the menu and raises the swap notice.
	m.updateDiscTray(1 << platform.DeviceIDJoypadDown)
	if act := m.updateDiscTray(1 << platform.DeviceIDJoypadA); act != SignalDiscSwapped {
		t.Fatalf("expected SignalDiscSwapped after inserting a disc, got %v", act)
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
	m.updateMain(1 << platform.DeviceIDJoypadA)
	if act := m.updateDiscTray(1 << platform.DeviceIDJoypadB); act != signalNone || m.trayOpen || m.page != menuPageMain {
		t.Fatalf("expected back on the main page, trayOpen=%v page=%v act=%v", m.trayOpen, m.page, act)
	}
	if len(discs.swapped) != 1 {
		t.Fatalf("expected no further swaps, got %v", discs.swapped)
	}
}

func TestCycleChoice(t *testing.T) {
	choices := []game.CoreOptionChoice{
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
	s1 := platform.NewSettingsStore(path)
	_ = s1.Update(func(cfg *platform.Settings) {
		cfg.CoreOptions = map[string]map[string]string{
			"genesis_plus_gx": {"region": "pal"},
		}
	})

	s2 := platform.NewSettingsStore(path)
	got := s2.Snapshot().CoreOptions["genesis_plus_gx"]["region"]
	if got != "pal" {
		t.Fatalf("expected persisted region=pal, got %q", got)
	}
}

func TestMenuScreenScraperPage(t *testing.T) {
	settings := platform.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	scraper := game.NewScraper(settings, platformtest.NewWiFi(), t.TempDir(), nil, nil)
	t.Cleanup(func() { _ = scraper.Close() })
	m := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth(), Settings: settings, Scraper: scraper})
	m.Open(false, "")

	// The Interface page hosts the ScreenScraper account entry.
	m.cur().sel = 2
	if act := m.updateMain(1 << platform.DeviceIDJoypadA); act != signalNone || m.page != menuPageInterface {
		t.Fatalf("expected interface page, got page=%v act=%v", m.page, act)
	}
	m.cur().sel = 2 // Theme, Interface sounds, ScreenScraper account
	if act := m.updateInterface(1 << platform.DeviceIDJoypadA); act != signalNone || m.page != menuPageScreenScraper {
		t.Fatalf("expected ScreenScraper page, got page=%v act=%v", m.page, act)
	}

	// The page renders both credential rows, unset on a fresh settings store.
	if got := m.screenScraperItems(); len(got) != 2 || got[0].value != "Not set" || got[1].value != "Not set" {
		t.Fatalf("expected two unset credential rows, got %+v", got)
	}

	// Login row opens an unmasked, empty keyboard; submitting stores the value.
	if m.updateScreenScraper(1<<platform.DeviceIDJoypadA) != signalNone || m.osk == nil {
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
	if m.updateScreenScraper(1<<platform.DeviceIDJoypadA) != signalNone || m.osk == nil {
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
	if m.updateScreenScraper(1<<platform.DeviceIDJoypadA) != signalNone || m.osk == nil {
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
	if m.updateScreenScraper(1<<platform.DeviceIDJoypadA) != signalNone || m.osk == nil {
		t.Fatalf("expected OSK, page=%v", m.page)
	}
	m.osk.kb.buf = []rune("changed")
	if m.updateOSK(1<<platform.DeviceIDJoypadB) != signalNone || m.osk != nil || m.page != menuPageScreenScraper {
		t.Errorf("B must cancel the OSK back to the ScreenScraper page, page=%v", m.page)
	}
	if got := settings.Snapshot().ScreenscraperPassword; got == nil || *got != "secret" {
		t.Errorf("cancel must not save, got %v", got)
	}
}

func TestMenuOSKEmptySubmitRejected(t *testing.T) {
	settings := platform.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	m := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth(), Settings: settings})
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
	m := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth()})
	m.Open(false, "")
	m.page = menuPageWiFi
	m.openOSK(m.wifiOSK(platform.WiFiNetwork{SSID: "CoffeeShop"}, ""))
	if m.osk == nil || m.osk.req.heading != "Password: CoffeeShop" {
		t.Fatalf("unexpected OSK state: page=%v req=%+v", m.page, m.osk.req)
	}
	if !m.osk.req.masked {
		t.Errorf("wifi passphrase prompt must be masked")
	}
	m.osk.kb.buf = []rune("hunter2")
	if m.updateOSK(1<<platform.DeviceIDJoypadB) != signalNone || m.osk != nil || m.page != menuPageWiFi {
		t.Errorf("B must return to the wifi page, got %v", m.page)
	}
}

// stubSavestates records savestate backend calls for menu page tests.
type stubSavestates struct {
	slots   []game.Save
	active  int
	saved   []int
	loaded  []int
	deleted []int
}

func (s *stubSavestates) Game() game.Game {
	return game.Game{Title: "Test", Saves: s.slots}
}

func (s *stubSavestates) SaveStateSlot(slot int) error {
	s.saved = append(s.saved, slot)
	if slot >= len(s.slots) {
		s.slots = append(s.slots, game.Save{Slot: slot, ModTime: time.Now()})
	}
	s.active = slot + 1
	return nil
}

func (s *stubSavestates) ActiveStateSlot() int { return s.active }

func (s *stubSavestates) Slots() []game.Save { return s.slots }

func (s *stubSavestates) LoadState(slot int) error {
	s.loaded = append(s.loaded, slot)
	return nil
}

func (s *stubSavestates) DeleteState(slot int) error {
	s.deleted = append(s.deleted, slot)
	return nil
}

func (s *stubSavestates) CompactSlots() error { return nil }

func TestMenuSaveLoadEntries(t *testing.T) {
	// Slot 1 is a hole: the Save target. The strip walks the existing slots and
	// the spare one past the tail, never the hole itself.
	now := time.Now()
	slots := []game.Save{{Slot: 0, ModTime: now}, {Slot: 2, ModTime: now.Add(time.Minute)}}
	backend := &stubSavestates{slots: slots, active: 1}
	m := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth()})
	m.SetSavestates(backend)

	// Save without a backend is inert instead of panicking.
	plain := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth()})
	plain.Open(true, "Test")
	plain.cur().sel = 1 // Save
	if act := plain.updateMain(1 << platform.DeviceIDJoypadA); act != signalNone || !plain.IsOpen() {
		t.Fatalf("expected an inert save without a backend, act=%v open=%v", act, plain.IsOpen())
	}

	m.Open(true, "Test")
	if len(m.ssGame.Saves) != len(backend.slots) {
		t.Fatalf("expected %d slots, got %d", len(backend.slots), len(m.ssGame.Saves))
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
	m.updateMain(1 << platform.DeviceIDJoypadDown)
	if m.cur().sel != saveRow || m.ssSlot != backend.active {
		t.Fatalf("expected Save on slot %d, cursor=%d slot=%d", backend.active, m.cur().sel, m.ssSlot)
	}

	// Left/right walk the strip: the existing slots, then the spare one past
	// the tail. The hole at slot 1 is not a stop.
	m.updateMain(1 << platform.DeviceIDJoypadRight)
	if m.ssSlot != 2 {
		t.Fatalf("expected slot 2 after Right, got %d", m.ssSlot)
	}
	m.updateMain(1 << platform.DeviceIDJoypadRight)
	if m.ssSlot != 3 {
		t.Fatalf("expected the spare slot 3 after Right, got %d", m.ssSlot)
	}

	// A saves into the previewed empty slot and keeps the preview there.
	if act := m.updateMain(1 << platform.DeviceIDJoypadA); act != signalNone {
		t.Fatalf("expected the save to stay in the menu, act=%v", act)
	}
	if len(backend.saved) != 1 || backend.saved[0] != 3 {
		t.Fatalf("expected SaveStateSlot(3), got %v", backend.saved)
	}
	if m.ssSlot != 3 {
		t.Fatalf("expected the preview to stay on the saved slot 3, got %d", m.ssSlot)
	}

	// Load opens on the newest state and A restores it. The stub records no
	// timestamp for the slot it just saved, so slot 2 stays the newest.
	m.updateMain(1 << platform.DeviceIDJoypadDown)
	if m.cur().sel != loadRow || m.ssSlot != 2 {
		t.Fatalf("expected Load on newest slot 2, cursor=%d slot=%d", m.cur().sel, m.ssSlot)
	}
	if act := m.updateMain(1 << platform.DeviceIDJoypadA); act != SignalClose || m.IsOpen() {
		t.Fatalf("expected SignalClose on load, act=%v open=%v", act, m.IsOpen())
	}
	if len(backend.loaded) != 1 || backend.loaded[0] != 2 {
		t.Fatalf("expected LoadState(2), got %v", backend.loaded)
	}

	// Saving over an occupied slot asks first; B keeps the state.
	m.Open(true, "Test")
	m.cur().sel = saveRow
	m.ssSlot = 0
	m.updateMain(1 << platform.DeviceIDJoypadA)
	if m.ssConfirmSlot != 0 {
		t.Fatalf("expected an overwrite prompt for slot 0, got %d", m.ssConfirmSlot)
	}
	if len(backend.saved) != 1 {
		t.Fatalf("A must not save before confirmation, got %v", backend.saved)
	}
	m.updateMain(1 << platform.DeviceIDJoypadB)
	if m.ssConfirmSlot != -1 {
		t.Fatalf("expected the prompt dismissed, got %d", m.ssConfirmSlot)
	}

	// Confirming the prompt overwrites the previewed slot.
	m.updateMain(1 << platform.DeviceIDJoypadA)
	m.updateMain(1 << platform.DeviceIDJoypadA)
	if len(backend.saved) != 2 || backend.saved[1] != 0 {
		t.Fatalf("expected overwrite of slot 0, got %v", backend.saved)
	}

	// X deletes the previewed slot.
	m.cur().sel = loadRow
	m.ssSlot = 0
	m.updateMain(1 << platform.DeviceIDJoypadX)
	if len(backend.deleted) != 1 || backend.deleted[0] != 0 {
		t.Fatalf("expected DeleteState(0), got %v", backend.deleted)
	}
}

func TestMenuEffectsPage(t *testing.T) {
	e := game.NewEffects(nil, "gba", 640, 480, true)
	m := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth()})
	m.SetEffects(e)
	m.Open(true, "Test")

	// Without a session bound, Effects must not enter the page.
	plain := NewMenu(MenuConfig{WiFi: platformtest.NewWiFi(), BT: platformtest.NewBluetooth()})
	plain.Open(true, "Test")
	plain.cur().sel = 3 // Options
	plain.updateMain(1 << platform.DeviceIDJoypadA)
	plain.cur().sel = 3 // Effects
	if act := plain.updateOptions(1 << platform.DeviceIDJoypadA); act != signalNone || plain.page != menuPageOptions {
		t.Fatalf("expected to stay on Options without effects, page=%v act=%v", plain.page, act)
	}

	m.cur().sel = 3 // Options
	if act := m.updateMain(1 << platform.DeviceIDJoypadA); act != signalNone || m.page != menuPageOptions {
		t.Fatalf("expected Options page, page=%v act=%v", m.page, act)
	}
	m.cur().sel = 3 // Effects
	if act := m.updateOptions(1 << platform.DeviceIDJoypadA); act != signalNone || m.page != menuPageEffects {
		t.Fatalf("expected Effects page, page=%v act=%v", m.page, act)
	}
	if len(m.fx.items) != 4 { // scaling, effect, sharpness, bezel
		t.Fatalf("expected 4 rows in Aspect, got %d", len(m.fx.items))
	}

	// Aspect -> Native adds the Scale Factor row.
	m.cur().sel = 0
	m.updateEffects(1 << platform.DeviceIDJoypadRight)
	scaling := ""
	for _, o := range e.Options() {
		if o.Key == "scaling" {
			scaling = o.Value
		}
	}
	if scaling != "native" {
		t.Fatalf("scaling = %q, want native", scaling)
	}
	if len(m.fx.items) != 5 {
		t.Fatalf("expected 5 rows in Native, got %d", len(m.fx.items))
	}

	// The Bezel row is last and enables the artwork for the session.
	m.cur().sel = len(m.fx.items) - 1
	m.updateEffects(1 << platform.DeviceIDJoypadRight)
	if !e.BezelOn() {
		t.Fatal("expected the bezel to be enabled")
	}
}

// stubUpdater is an Updater whose install fails asynchronously, like the real
// one reporting a bad archive.
type stubUpdater struct {
	pending *Update
	onMain  func(func())
	setBusy func(bool)
}

func (u *stubUpdater) Check(navigate func()) {
	u.setBusy(false)
	navigate()
}

func (u *stubUpdater) Pending() *Update { return u.pending }

func (u *stubUpdater) Progress() UpdateProgress { return UpdateProgress{} }

func (u *stubUpdater) Apply(start func(), fail func(error), reboot func()) {
	start()
	go func() {
		time.Sleep(10 * time.Millisecond)
		u.setBusy(false)
		u.onMain(func() { fail(errors.New("install failed")) })
	}()
}

func TestMenuUpdateProgressScreen(t *testing.T) {
	upd := &stubUpdater{pending: &Update{Available: true, Board: "h700", AssetSize: 1 << 20}}
	m := NewMenu(MenuConfig{
		WiFi: platformtest.NewWiFi(),
		BT:   platformtest.NewBluetooth(),
		NewUpdater: func(onMain func(func()), setStatus func(string), setBusy func(bool)) Updater {
			upd.onMain, upd.setBusy = onMain, setBusy
			return upd
		},
	})
	m.Open(false, "")

	m.startUpdateCheck()
	if m.updOverlay != updConfirm {
		t.Fatalf("expected confirm overlay, got %v", m.updOverlay)
	}
	m.cur().sel = 0

	// A on "Install & reboot" switches to the dedicated progress screen.
	if act := m.updateConfirm(1 << platform.DeviceIDJoypadA); act != signalNone {
		t.Fatalf("expected signalNone, got %v", act)
	}
	if m.updOverlay != updProgress || !m.isBusy() {
		t.Fatalf("expected progress overlay with install in flight, overlay=%v busy=%v", m.updOverlay, m.isBusy())
	}

	// Input is locked on the progress screen: nothing navigates or cancels.
	if act := m.Update(0); act != signalNone {
		t.Fatalf("progress screen must swallow input, got %v", act)
	}
	if m.updOverlay != updProgress {
		t.Fatalf("progress overlay changed by input, overlay=%v", m.updOverlay)
	}

	// The failed install returns to the dialog with the error surfaced.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.Update(0) // applies the result the install worker posts
		if m.updOverlay == updConfirm && !m.isBusy() && m.getStatus() != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if m.updOverlay != updConfirm || m.isBusy() {
		t.Fatalf("expected return to confirm dialog after failure, overlay=%v busy=%v", m.updOverlay, m.isBusy())
	}
	if st := m.getStatus(); !strings.Contains(st, "Update failed") {
		t.Fatalf("expected failure status, got %q", st)
	}

	// Cancel returns to main and clears the flow.
	if act := m.updateConfirm(1 << platform.DeviceIDJoypadB); act != signalNone || m.updOverlay != updNone || m.page != menuPageMain {
		t.Fatalf("expected back on main, page=%v overlay=%v act=%v", m.page, m.updOverlay, act)
	}
}
