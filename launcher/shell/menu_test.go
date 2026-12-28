package shell

import (
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/library"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/platform/platformtest"
	"github.com/jheronimus/minime/launcher/settings"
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

// newTestMenu builds a launcher menu with stub radios and nothing else bound.
func newTestMenu() *Menu {
	return NewMenu(nil, platformtest.NewWiFi(), platformtest.NewBluetooth(), nil, nil, nil, nil)
}

// selectRow moves the current page's cursor onto the named row and presses A.
func selectRow(t *testing.T, m *Menu, name string) Signal {
	t.Helper()
	rows := menus[m.page].items(m)
	i := idxOf(rows, name)
	if i < 0 {
		t.Fatalf("page %d has no %q row: %+v", m.page, name, rows)
	}
	m.Cur().sel = i
	return m.Update(press(platform.DeviceIDJoypadA))
}

func TestMenuContextSwitching(t *testing.T) {
	m := newTestMenu()

	m.Open(false, "")
	sysItems := m.mainItems()
	wantSystem := []string{"Wi-Fi", "Bluetooth", "Power", "Interface", "Time", "Check for updates", "Power off"}
	if len(sysItems) != len(wantSystem) {
		t.Fatalf("expected %d system rows, got %+v", len(wantSystem), sysItems)
	}
	for i, want := range wantSystem {
		if sysItems[i].name != want || sysItems[i].open == nil {
			t.Fatalf("system row %d = %q (action %v), want %q", i, sysItems[i].name, sysItems[i].open != nil, want)
		}
	}

	m.Open(true, "Super Mario")
	gameItems := m.mainItems()
	wantGame := []string{"Continue", "Save", "Load", "Options", "Quit", "Power off"}
	if len(gameItems) != len(wantGame) {
		t.Fatalf("expected %d in-game rows, got %+v", len(wantGame), gameItems)
	}
	for i, want := range wantGame {
		if gameItems[i].name != want || gameItems[i].open == nil {
			t.Fatalf("in-game row %d = %q (action %v), want %q", i, gameItems[i].name, gameItems[i].open != nil, want)
		}
	}

	// Continue closes the menu so the game resumes.
	m.Cur().sel = 0
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != SignalClose || m.IsOpen() {
		t.Fatalf("expected SignalClose on Continue, act=%v open=%v", act, m.IsOpen())
	}

	m.Open(true, "Super Mario")
	m.Cur().sel = 4
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != SignalQuitGame {
		t.Fatalf("expected SignalQuitGame, got %v", act)
	}
	if m.IsOpen() {
		t.Fatal("expected menu to close on Quit")
	}

	m.Open(true, "Super Mario")
	m.Cur().sel = 5
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != SignalPoweroff || m.IsOpen() {
		t.Fatalf("expected SignalPoweroff in-game, act=%v open=%v", act, m.IsOpen())
	}

	// Power settings remain available from the launcher menu.
	m.Open(false, "")
	if act := selectRow(t, m, "Power"); act != signalNone || m.page != int(pagePower) {
		t.Fatalf("expected the Power page, page=%v act=%v", m.page, act)
	}

	m.Open(false, "")
	if act := selectRow(t, m, "Power off"); act != SignalPoweroff || m.IsOpen() {
		t.Fatalf("expected SignalPoweroff in launcher, act=%v open=%v", act, m.IsOpen())
	}
}

// TestNoVolumeRow pins the removal of the volume row. A TV controls its own
// gain, so the launcher pins that route at full scale and offers no level of
// its own to change; on the handheld the rocker is always in reach.
func TestNoVolumeRow(t *testing.T) {
	m := newTestMenu()
	m.Open(false, "")
	if idxOf(m.mainItems(), "Sound volume") >= 0 {
		t.Fatal("launcher menu should not offer a volume row")
	}

	m.Open(true, "Game")
	if idxOf(m.mainItems(), "Sound volume") >= 0 {
		t.Fatal("in-game menu should not offer a volume row")
	}
}

// stubRun is the menu's game backend for the page tests: it records every call
// the Emulation, Effects, savestate and tray pages make.
type stubRun struct {
	options []game.CoreOption
	effects *game.Screen
	err     error

	applied []appliedCoreOptions
	slots   []library.Save
	active  int
	saved   []int
	loaded  []int
	deleted []int
	discs   int
	current int
	swapped []int
}

type appliedCoreOptions struct {
	values map[string]string
	scope  game.CoreOptionScope
}

func (s *stubRun) Options() []game.CoreOption { return s.options }

func (s *stubRun) ApplyOptions(values map[string]string, scope game.CoreOptionScope) error {
	if s.err != nil {
		return s.err
	}
	s.applied = append(s.applied, appliedCoreOptions{values: maps.Clone(values), scope: scope})
	return nil
}

func (s *stubRun) EffectOptions() []game.CoreOption {
	if s.effects == nil {
		return nil
	}
	return s.effects.Options()
}

func (s *stubRun) SetEffect(key, value string) {
	if s.effects != nil {
		s.effects.SetOption(key, value)
	}
}

func (s *stubRun) Game() library.Game { return library.Game{Title: "Test", Saves: s.slots} }

func (s *stubRun) SaveStateSlot(slot int) error {
	s.saved = append(s.saved, slot)
	if slot >= len(s.slots) {
		s.slots = append(s.slots, library.Save{Slot: slot, ModTime: time.Now()})
	}
	s.active = slot + 1
	return nil
}

func (s *stubRun) ActiveStateSlot() int { return s.active }

func (s *stubRun) Slots() []library.Save { return s.slots }

func (s *stubRun) LoadState(slot int) error {
	s.loaded = append(s.loaded, slot)
	return nil
}

func (s *stubRun) DeleteState(slot int) error {
	s.deleted = append(s.deleted, slot)
	return nil
}

func (s *stubRun) CompactSlots() error { return nil }

func (s *stubRun) DiskCount() int   { return s.discs }
func (s *stubRun) CurrentDisk() int { return s.current }

func (s *stubRun) SwapDisk(index int) error {
	s.current = index
	s.swapped = append(s.swapped, index)
	return nil
}

// TestMenuRadioPagesBackOut covers the regression where the Wi-Fi and
// Bluetooth pages handled B only when their backend was nil, so B did nothing
// on a device whose radios exist.
func TestMenuRadioPagesBackOut(t *testing.T) {
	m := newTestMenu()

	for _, tc := range []struct {
		name string
		open func()
		page menuPage
	}{
		{"wi-fi", m.openWiFi, pageWiFi},
		{"bluetooth", m.openBT, pageBT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.Open(false, "")
			tc.open()
			if m.page != int(tc.page) {
				t.Fatalf("page = %d, want %d", m.page, tc.page)
			}
			m.Update(press(platform.DeviceIDJoypadB))
			if m.page != int(pageMain) || !m.IsOpen() {
				t.Fatalf("B left page = %d open = %v, want the main page", m.page, m.IsOpen())
			}
		})
	}
}

func TestMenuGameSettingsPage(t *testing.T) {
	backend := &stubRun{options: []game.CoreOption{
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
	m := newTestMenu()
	m.BindRun(backend)
	m.Open(true, "Test")

	// Without a backend bound, the Emulation row stays on Options.
	plain := newTestMenu()
	plain.Open(true, "Test")
	plain.Cur().sel = idxOf(plain.mainItems(), "Options")
	if act := plain.Update(press(platform.DeviceIDJoypadA)); act != signalNone || plain.page != int(pageOptions) {
		t.Fatalf("expected the Options page, page=%v act=%v", plain.page, act)
	}
	plain.Cur().sel = idxOf(plain.optionsItems(), "Emulation")
	if act := plain.Update(press(platform.DeviceIDJoypadA)); act != signalNone || plain.page != int(pageOptions) {
		t.Fatalf("expected to stay on Options without core options, page=%v act=%v", plain.page, act)
	}

	if act := selectRow(t, m, "Options"); act != signalNone || m.page != int(pageOptions) {
		t.Fatalf("expected options page, page=%v act=%v", m.page, act)
	}
	if act := selectRow(t, m, "Emulation"); act != signalNone || m.page != int(pageGameSettings) {
		t.Fatalf("expected core options page, page=%v act=%v", m.page, act)
	}
	if len(m.opt) != 2 {
		t.Fatalf("expected 2 options, got %d", len(m.opt))
	}

	// Right stages a change; the backend is untouched until a save.
	m.Update(press(platform.DeviceIDJoypadRight))
	if len(backend.applied) != 0 {
		t.Fatalf("editing reached the core: %+v", backend.applied)
	}
	if m.draft["region"] != "ntsc-u" || m.opt[0].Value != "ntsc-u" {
		t.Fatalf("draft = %v value = %q", m.draft, m.opt[0].Value)
	}

	// Left stages the previous choice.
	m.Update(press(platform.DeviceIDJoypadLeft))
	if m.draft["region"] != "auto" || m.opt[0].Value != "auto" {
		t.Fatalf("draft = %v value = %q", m.draft, m.opt[0].Value)
	}

	// Down to the choice-less option; Left/Right must not add a draft entry.
	m.Update(press(platform.DeviceIDJoypadDown))
	if m.Cur().sel != 1 {
		t.Fatalf("expected cursor 1, got %d", m.Cur().Cursor())
	}
	m.Update(press(platform.DeviceIDJoypadLeft) | press(platform.DeviceIDJoypadRight))
	if _, ok := m.draft["locked"]; ok {
		t.Fatalf("choice-less option was staged: %v", m.draft)
	}

	// X resets the focused option to its default in the draft.
	m.Update(press(platform.DeviceIDJoypadUp))
	m.Update(press(platform.DeviceIDJoypadRight))
	m.Update(press(platform.DeviceIDJoypadX))
	if m.draft["region"] != "auto" || m.opt[0].Value != "auto" {
		t.Fatalf("X did not reset the draft: %v", m.draft)
	}

	// B opens the save-scope prompt; B again cancels it and drops the draft,
	// returning to the page that opened Emulation. The core is never touched.
	m.Update(press(platform.DeviceIDJoypadB))
	if m.dlg == nil || m.page != int(pageGameSettings) {
		t.Fatalf("expected save prompt, prompt=%v page=%v", m.dlg, m.page)
	}
	m.Update(press(platform.DeviceIDJoypadB))
	if m.dlg != nil || m.page != int(pageOptions) || len(backend.applied) != 0 {
		t.Fatalf("discard: prompt=%v page=%v applied=%v", m.dlg, m.page, backend.applied)
	}

	// Re-enter, stage a change and save it for this game.
	selectRow(t, m, "Emulation")
	m.Update(press(platform.DeviceIDJoypadRight))
	m.Update(press(platform.DeviceIDJoypadB))
	m.Update(press(platform.DeviceIDJoypadA))
	if len(backend.applied) != 1 || backend.applied[0].scope != game.CoreOptionsForGame {
		t.Fatalf("game save = %+v", backend.applied)
	}
	if backend.applied[0].values["region"] != "ntsc-u" || m.page != int(pageOptions) {
		t.Fatalf("game save values = %v page=%v", backend.applied[0].values, m.page)
	}

	// Re-enter and save for the core.
	selectRow(t, m, "Emulation")
	m.Update(press(platform.DeviceIDJoypadRight))
	m.Update(press(platform.DeviceIDJoypadB))
	m.Update(press(platform.DeviceIDJoypadRight)) // choose Always
	m.Update(press(platform.DeviceIDJoypadA))
	if len(backend.applied) != 2 || backend.applied[1].scope != game.CoreOptionsForCore {
		t.Fatalf("core save = %+v", backend.applied)
	}

	// A failed save keeps the prompt open and reports the error.
	backend.err = errors.New("disk full")
	selectRow(t, m, "Emulation")
	m.Update(press(platform.DeviceIDJoypadRight))
	m.Update(press(platform.DeviceIDJoypadB))
	m.Update(press(platform.DeviceIDJoypadA))
	if m.dlg == nil || m.page != int(pageGameSettings) {
		t.Fatalf("failed save closed the prompt, prompt=%v page=%v", m.dlg, m.page)
	}
	if m.getStatus() == "" {
		t.Fatal("failed save did not report an error")
	}
	backend.err = nil

	// Cancelling the prompt drops the draft and returns to Options, where B
	// unwinds one page at a time back to the main page.
	m.Update(press(platform.DeviceIDJoypadB))
	if m.dlg != nil || m.page != int(pageOptions) {
		t.Fatalf("expected back on options page, prompt=%v page=%v", m.dlg, m.page)
	}
	if act := m.Update(press(platform.DeviceIDJoypadB)); act != signalNone || m.page != int(pageMain) {
		t.Fatalf("expected back on main page, page=%v act=%v", m.page, act)
	}
}

func TestMenuCloseDropsCoreOptionDraft(t *testing.T) {
	backend := &stubRun{options: []game.CoreOption{
		{Key: "region", Label: "Region", Default: "auto", Value: "auto",
			Choices: []game.CoreOptionChoice{{Value: "auto"}, {Value: "pal"}}},
	}}
	m := newTestMenu()
	m.BindRun(backend)
	m.Open(true, "Test")
	m.enterGameSettings()
	m.Update(press(platform.DeviceIDJoypadRight))
	if m.draft == nil {
		t.Fatal("expected a staged edit")
	}

	m.Close()
	if m.draft != nil || m.dlg != nil {
		t.Fatalf("close kept the draft: %v prompt=%v", m.draft, m.dlg)
	}
	if len(backend.applied) != 0 {
		t.Fatalf("close applied staged edits: %+v", backend.applied)
	}
}

func TestMenuDiskPage(t *testing.T) {
	m := newTestMenu()

	// Single-disc games never get a tray entry.
	m.BindRun(&stubRun{discs: 1})
	m.Open(true, "Test")
	if idxOf(m.mainItems(), "Switch disc") >= 0 {
		t.Fatal("single-disc game must not offer a swap entry")
	}

	discs := &stubRun{discs: 3}
	m.BindRun(discs)
	m.Open(true, "Test")
	var diskRow int
	for i, it := range m.mainItems() {
		if it.name == "Switch disc" {
			diskRow = i
			if it.value != "1/3" {
				t.Fatalf("expected tray value 1/3, got %q", it.value)
			}
		}
	}
	if diskRow == 0 {
		t.Fatal("expected a swap entry for a multi-disc game")
	}

	m.Cur().sel = diskRow
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != signalNone || m.dlg == nil {
		t.Fatalf("expected disc tray, dialog=%v act=%v", m.dlg, act)
	}
	if m.dlg.sel != 0 {
		t.Fatalf("expected cursor on the inserted disc, got %d", m.dlg.Cursor())
	}

	// A inserts the focused disc, closes the menu and raises the swap notice.
	m.Update(press(platform.DeviceIDJoypadDown))
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != SignalDiscSwapped {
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
	for i, it := range m.mainItems() {
		if it.name == "Switch disc" {
			if it.value != "2/3" {
				t.Fatalf("expected tray value 2/3 after the swap, got %q", it.value)
			}
			m.Cur().sel = i
		}
	}
	m.Update(press(platform.DeviceIDJoypadA))
	if act := m.Update(press(platform.DeviceIDJoypadB)); act != signalNone || m.dlg != nil || m.page != int(pageMain) {
		t.Fatalf("expected back on the main page, dialog=%v page=%v act=%v", m.dlg, m.page, act)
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
	s1 := settings.NewSettingsStore(path)
	_ = s1.Update(func(cfg *settings.Settings) {
		cfg.CoreOptions = map[string]map[string]string{
			"genesis_plus_gx": {"region": "pal"},
		}
	})

	s2 := settings.NewSettingsStore(path)
	got := s2.Snapshot().CoreOptions["genesis_plus_gx"]["region"]
	if got != "pal" {
		t.Fatalf("expected persisted region=pal, got %q", got)
	}
}

func TestMenuScreenScraperPage(t *testing.T) {
	store := settings.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	scraper := library.NewScraper(store, platformtest.NewWiFi(), t.TempDir(), nil, nil, nil)
	t.Cleanup(func() { _ = scraper.Close() })
	m := NewMenu(nil, platformtest.NewWiFi(), platformtest.NewBluetooth(), store, scraper, nil, nil)
	m.Open(false, "")

	// The Interface page hosts the ScreenScraper account entry.
	if act := selectRow(t, m, "Interface"); act != signalNone || m.page != int(pageInterface) {
		t.Fatalf("expected interface page, got page=%v act=%v", m.page, act)
	}
	if act := selectRow(t, m, "ScreenScraper account"); act != signalNone || m.page != int(pageScreenScraper) {
		t.Fatalf("expected ScreenScraper page, got page=%v act=%v", m.page, act)
	}

	// The page renders both credential rows, unset on a fresh settings store.
	if got := m.screenScraperItems(); len(got) != 2 || got[0].value != "Not set" || got[1].value != "Not set" {
		t.Fatalf("expected two unset credential rows, got %+v", got)
	}

	// Login row opens an unmasked, empty keyboard; submitting stores the value.
	if m.Update(press(platform.DeviceIDJoypadA)) != signalNone || m.dlg == nil {
		t.Fatalf("expected OSK from login row, page=%v", m.page)
	}
	if m.dlg.field.masked {
		t.Error("login prompt must not be masked")
	}
	if got := m.dlg.field.kb.text(); got != "" {
		t.Errorf("login prompt must start empty, got %q", got)
	}
	if !strings.Contains(m.dlg.field.hint, "not set") {
		t.Errorf("login hint must report the stored state, got %q", m.dlg.field.hint)
	}
	m.dlg.field.kb.buf = []rune("myuser")
	m.Update(press(platform.DeviceIDJoypadStart))
	if m.page != int(pageScreenScraper) {
		t.Fatalf("expected return to ScreenScraper page, got %v", m.page)
	}
	if got := store.Snapshot().ScreenscraperUser; got == nil || *got != "myuser" {
		t.Errorf("ScreenscraperUser = %v, want myuser", got)
	}

	// Password row opens a masked keyboard and masks the stored value in its row.
	m.Cur().sel = 1
	if m.Update(press(platform.DeviceIDJoypadA)) != signalNone || m.dlg == nil {
		t.Fatalf("expected OSK from password row, page=%v", m.page)
	}
	if !m.dlg.field.masked {
		t.Error("password prompt must be masked")
	}
	m.dlg.field.kb.buf = []rune("secret")
	m.Update(press(platform.DeviceIDJoypadStart))
	if got := store.Snapshot().ScreenscraperPassword; got == nil || *got != "secret" {
		t.Errorf("ScreenscraperPassword = %v, want secret", got)
	}
	if got := m.screenScraperItems()[1].value; got != "******" {
		t.Errorf("password row must mask the secret, got %q", got)
	}

	// Reopening the login never prefills the stored credential, and an empty
	// submit is rejected like every other required prompt.
	m.Cur().sel = 0
	if m.Update(press(platform.DeviceIDJoypadA)) != signalNone || m.dlg == nil {
		t.Fatalf("expected OSK from login row, page=%v", m.page)
	}
	if got := m.dlg.field.kb.text(); got != "" {
		t.Errorf("login prompt must never prefill the stored value, got %q", got)
	}
	if !strings.Contains(m.dlg.field.hint, "set") {
		t.Errorf("reopened login hint must report the stored state, got %q", m.dlg.field.hint)
	}
	m.Update(press(platform.DeviceIDJoypadStart))
	if m.dlg == nil {
		t.Error("empty submit must keep the OSK open")
	}
	if got := store.Snapshot().ScreenscraperUser; got == nil || *got != "myuser" {
		t.Errorf("rejected submit must keep the login, got %v", got)
	}

	// B cancels the OSK overlay without saving; the page never changed.
	m.Cur().sel = 1
	if m.Update(press(platform.DeviceIDJoypadA)) != signalNone || m.dlg == nil {
		t.Fatalf("expected OSK, page=%v", m.page)
	}
	m.dlg.field.kb.buf = []rune("changed")
	if m.Update(press(platform.DeviceIDJoypadB)) != signalNone || m.dlg != nil || m.page != int(pageScreenScraper) {
		t.Errorf("B must cancel the OSK back to the ScreenScraper page, page=%v", m.page)
	}
	if got := store.Snapshot().ScreenscraperPassword; got == nil || *got != "secret" {
		t.Errorf("cancel must not save, got %v", got)
	}
}

func TestMenuUpdateCheckNeedsNetwork(t *testing.T) {
	wifi := platformtest.NewWiFi()
	if err := wifi.SetPowered(false); err != nil {
		t.Fatalf("SetPowered: %v", err)
	}
	upd := &stubUpdater{}
	m := NewMenu(nil, wifi, platformtest.NewBluetooth(), nil, nil, nil,
		func(onMain func(func()), setStatus func(string), setBusy func(bool)) Updater {
			upd.onMain, upd.setBusy = onMain, setBusy
			return upd
		})
	m.Open(false, "")

	// Checking for updates while offline raises the shared setup prompt and
	// never starts the request.
	if act := selectRow(t, m, "Check for updates"); act != signalNone {
		t.Fatalf("expected signalNone, got %v", act)
	}
	if m.dlg == nil || m.dlg.title != "No network" || len(m.dlg.actions) != 2 ||
		m.dlg.actions[0] != "Set up" || m.dlg.actions[1] != "Ignore" {
		t.Fatalf("dlg = %v, want the No network setup prompt", m.dlg)
	}
	// Set up jumps to the Wi-Fi page.
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != signalNone {
		t.Fatalf("expected signalNone, got %v", act)
	}
	if m.dlg != nil || m.page != int(pageWiFi) {
		t.Fatalf("Set up: dlg=%v page=%v, want the Wi-Fi page", m.dlg, m.page)
	}

	// Ignore closes the prompt and stays where the action started.
	m.Open(false, "")
	if act := selectRow(t, m, "Check for updates"); act != signalNone || m.dlg == nil {
		t.Fatalf("expected setup prompt, dlg=%v", m.dlg)
	}
	m.Update(press(platform.DeviceIDJoypadDown))
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != signalNone {
		t.Fatalf("expected signalNone, got %v", act)
	}
	if m.dlg != nil || m.page != int(pageMain) {
		t.Fatalf("Ignore: dlg=%v page=%v, want the main page", m.dlg, m.page)
	}
}

func TestMenuOSKEmptySubmitRejected(t *testing.T) {
	store := settings.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	m := NewMenu(nil, platformtest.NewWiFi(), platformtest.NewBluetooth(), store, nil, nil, nil)
	m.Open(false, "")
	m.dlg = NewDialog("", "").WithField(&oskInput{heading: "ScreenScraper login", submit: func(string) {}})
	m.dlg.field.kb.buf = nil
	m.Update(press(platform.DeviceIDJoypadStart))
	if m.dlg == nil {
		t.Error("empty submit must keep the OSK open")
	}
	if m.getStatus() == "" {
		t.Error("empty submit must surface an error message")
	}
}

func TestMenuOSKCancelReturnsToWiFi(t *testing.T) {
	m := newTestMenu()
	m.Open(false, "")
	m.page = int(pageWiFi)
	m.askPassword(platform.WiFiNetwork{SSID: "CoffeeShop"}, "")
	if m.dlg == nil || m.dlg.field.heading != "Password: CoffeeShop" {
		t.Fatalf("unexpected OSK state: page=%v dlg=%+v", m.page, m.dlg)
	}
	if !m.dlg.field.masked {
		t.Error("wifi passphrase prompt must be masked")
	}
	m.dlg.field.kb.buf = []rune("hunter2")
	if m.Update(press(platform.DeviceIDJoypadB)) != signalNone || m.dlg != nil || m.page != int(pageWiFi) {
		t.Errorf("B must return to the wifi page, got %v", m.page)
	}
}

func TestMenuSaveLoadEntries(t *testing.T) {
	// Slot 1 is a hole: the Save target. The strip walks the existing slots and
	// the spare one past the tail, never the hole itself.
	now := time.Now()
	slots := []library.Save{{Slot: 0, ModTime: now}, {Slot: 2, ModTime: now.Add(time.Minute)}}
	backend := &stubRun{slots: slots, active: 1}
	m := newTestMenu()
	m.BindRun(backend)

	// Save without a backend is inert instead of panicking.
	plain := newTestMenu()
	plain.Open(true, "Test")
	plain.Cur().sel = idxOf(plain.mainItems(), "Save")
	if act := plain.Update(press(platform.DeviceIDJoypadA)); act != signalNone || !plain.IsOpen() {
		t.Fatalf("expected an inert save without a backend, act=%v open=%v", act, plain.IsOpen())
	}

	m.Open(true, "Test")
	if len(m.ssGame.Saves) != len(backend.slots) {
		t.Fatalf("expected %d slots, got %d", len(backend.slots), len(m.ssGame.Saves))
	}
	if m.ssSlot != 1 {
		t.Fatalf("expected the preview to open on the active empty slot 1, got %d", m.ssSlot)
	}

	saveRow, loadRow := idxOf(m.mainItems(), "Save"), idxOf(m.mainItems(), "Load")
	if saveRow != 1 || loadRow != 2 {
		t.Fatalf("unexpected Save/Load rows: %d/%d", saveRow, loadRow)
	}

	// Focusing Save seeds the preview from the shortcut's active slot.
	m.ssSlot = 0
	m.Update(press(platform.DeviceIDJoypadDown))
	if m.Cur().sel != saveRow || m.ssSlot != backend.active {
		t.Fatalf("expected Save on slot %d, cursor=%d slot=%d", backend.active, m.Cur().sel, m.ssSlot)
	}

	// Left/right walk the strip: the existing slots, then the spare one past
	// the tail. The hole at slot 1 is not a stop.
	m.Update(press(platform.DeviceIDJoypadRight))
	if m.ssSlot != 2 {
		t.Fatalf("expected slot 2 after Right, got %d", m.ssSlot)
	}
	m.Update(press(platform.DeviceIDJoypadRight))
	if m.ssSlot != 3 {
		t.Fatalf("expected the spare slot 3 after Right, got %d", m.ssSlot)
	}

	// A saves into the previewed empty slot and keeps the preview there.
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != signalNone {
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
	m.Update(press(platform.DeviceIDJoypadDown))
	if m.Cur().sel != loadRow || m.ssSlot != 2 {
		t.Fatalf("expected Load on newest slot 2, cursor=%d slot=%d", m.Cur().sel, m.ssSlot)
	}
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != SignalClose || m.IsOpen() {
		t.Fatalf("expected SignalClose on load, act=%v open=%v", act, m.IsOpen())
	}
	if len(backend.loaded) != 1 || backend.loaded[0] != 2 {
		t.Fatalf("expected LoadState(2), got %v", backend.loaded)
	}

	// Saving over an occupied slot asks first; B keeps the state.
	m.Open(true, "Test")
	m.Cur().sel = saveRow
	m.ssSlot = 0
	m.Update(press(platform.DeviceIDJoypadA))
	if m.dlg == nil || len(backend.saved) != 1 {
		t.Fatalf("expected an overwrite prompt before saving, dlg=%v saved=%v", m.dlg, backend.saved)
	}
	m.Update(press(platform.DeviceIDJoypadB))
	if m.dlg != nil {
		t.Fatal("expected the prompt dismissed")
	}

	// Confirming the prompt overwrites the previewed slot.
	m.Update(press(platform.DeviceIDJoypadA))
	m.Update(press(platform.DeviceIDJoypadA))
	if len(backend.saved) != 2 || backend.saved[1] != 0 {
		t.Fatalf("expected overwrite of slot 0, got %v", backend.saved)
	}

	// X deletes the previewed slot.
	m.Cur().sel = loadRow
	m.ssSlot = 0
	m.Update(press(platform.DeviceIDJoypadX))
	if len(backend.deleted) != 1 || backend.deleted[0] != 0 {
		t.Fatalf("expected DeleteState(0), got %v", backend.deleted)
	}
}

func TestMenuEffectsPage(t *testing.T) {
	e := game.NewScreen(nil, "gba", 640, 480, true)
	m := newTestMenu()
	m.BindRun(&stubRun{effects: e})
	m.Open(true, "Test")

	// Without a session bound, Effects must not enter the page.
	plain := newTestMenu()
	plain.Open(true, "Test")
	plain.Cur().sel = idxOf(plain.mainItems(), "Options")
	plain.Update(press(platform.DeviceIDJoypadA))
	plain.Cur().sel = idxOf(plain.optionsItems(), "Effects")
	if act := plain.Update(press(platform.DeviceIDJoypadA)); act != signalNone || plain.page != int(pageOptions) {
		t.Fatalf("expected to stay on Options without effects, page=%v act=%v", plain.page, act)
	}

	if act := selectRow(t, m, "Options"); act != signalNone || m.page != int(pageOptions) {
		t.Fatalf("expected Options page, page=%v act=%v", m.page, act)
	}
	if act := selectRow(t, m, "Effects"); act != signalNone || m.page != int(pageEffects) {
		t.Fatalf("expected Effects page, page=%v act=%v", m.page, act)
	}
	if len(m.opt) != 4 { // scaling, effect, sharpness, bezel
		t.Fatalf("expected 4 rows in Aspect, got %d", len(m.opt))
	}

	// Aspect -> Native adds the Scale Factor row.
	m.Cur().sel = 0
	m.Update(press(platform.DeviceIDJoypadRight))
	scaling := ""
	for _, o := range e.Options() {
		if o.Key == "scaling" {
			scaling = o.Value
		}
	}
	if scaling != "native" {
		t.Fatalf("scaling = %q, want native", scaling)
	}
	if len(m.opt) != 5 {
		t.Fatalf("expected 5 rows in Native, got %d", len(m.opt))
	}

	// The Bezel row is last and enables the artwork for the session.
	m.Cur().sel = len(m.opt) - 1
	m.Update(press(platform.DeviceIDJoypadRight))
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
	m := NewMenu(nil, platformtest.NewWiFi(), platformtest.NewBluetooth(), nil, nil, nil,
		func(onMain func(func()), setStatus func(string), setBusy func(bool)) Updater {
			upd.onMain, upd.setBusy = onMain, setBusy
			return upd
		})
	m.Open(false, "")

	if act := selectRow(t, m, "Check for updates"); act != signalNone {
		t.Fatalf("expected signalNone, got %v", act)
	}
	if m.dlg == nil || m.dlg.progress != nil {
		t.Fatalf("expected the install confirmation, dlg=%v", m.dlg)
	}

	// A on "Install & reboot" swaps in the progress dialog.
	if act := m.Update(press(platform.DeviceIDJoypadA)); act != signalNone {
		t.Fatalf("expected signalNone, got %v", act)
	}
	if m.dlg == nil || m.dlg.progress == nil || !m.isBusy() {
		t.Fatalf("expected the progress dialog in flight, dlg=%v busy=%v", m.dlg, m.isBusy())
	}

	// The progress dialog is locked: neither B nor A navigates or cancels.
	for _, b := range []uint32{platform.DeviceIDJoypadB, platform.DeviceIDJoypadA} {
		if act := m.Update(press(b)); act != signalNone || m.dlg.progress == nil {
			t.Fatalf("progress dialog must swallow input, act=%v dlg=%v", act, m.dlg)
		}
	}

	// The failed install replaces the progress dialog with the error.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.Update(0) // applies the result the install worker posts
		if !m.isBusy() && m.dlg != nil && m.dlg.progress == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if m.isBusy() || m.dlg == nil || m.dlg.progress != nil {
		t.Fatalf("expected the failure dialog after the install, dlg=%v busy=%v", m.dlg, m.isBusy())
	}
	if st := m.getStatus(); !strings.Contains(st, "Update failed") {
		t.Fatalf("expected failure status, got %q", st)
	}

	// Dismissing it returns to the main page and clears the flow.
	if act := m.Update(press(platform.DeviceIDJoypadB)); act != signalNone || m.dlg != nil || m.page != int(pageMain) {
		t.Fatalf("expected back on main, page=%v dlg=%v act=%v", m.page, m.dlg, act)
	}
}
