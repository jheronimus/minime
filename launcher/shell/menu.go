package shell

import (
	"errors"
	"fmt"
	"image"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/util"

	"github.com/hajimehoshi/ebiten/v2"
)

// The menu is two types (ui.go):
//
//	MenuItem   one row — what it shows and the closures that run it
//	MenuList   one page — the heading, the rows, and the cursor over them
//
// MenuStack holds one MenuList per menuPage, so every page keeps its own
// cursor. Modal states — the on-screen keyboard, the disc tray, the OTA flow,
// save confirmations — are overlays drawn above the page, which never changes
// while one is open. Pages build their rows with closures attached, so no
// update function has to switch on what a row means.

// newMenuStack lays out one MenuList per menuPage with the heading and the
// presentation each page uses for every frame it is on screen.
func newMenuStack() ListStack {
	st := NewListStack(menuPageCount)
	titles := map[int]string{
		menuPageMain:          "System menu",
		menuPageOptions:       "Options",
		menuPageWiFi:          "Wi-Fi",
		menuPageBT:            "Bluetooth",
		menuPageGameSettings:  "Emulation",
		menuPageEffects:       "Effects",
		menuPageScreenScraper: "ScreenScraper",
		menuPageInterface:     "Interface",
		menuPageKeyTest:       "Key tester",
	}
	for page, title := range titles {
		st.lists[page].title = title
		st.lists[page].kind = ListRow
	}
	for _, page := range []int{menuPageMain, menuPageOptions} {
		st.lists[page].kind = ListPill
	}
	return st
}

// openWiFi and openBT adapt the enter* pages to the row closure signature.
func (m *Menu) openWiFi() Signal { m.enterWiFi(); return signalNone }

func (m *Menu) openBT() Signal { m.enterBT(); return signalNone }

// Signal reports a menu transition that leaves the overlay: the app
// resumes the game, quits it, or powers off.
type Signal int

const (
	signalNone Signal = iota
	SignalClose
	SignalQuitGame
	SignalPoweroff
	// SignalDiscSwapped closes the menu after a tray change so the app
	// can show the swap notice over the resumed game.
	SignalDiscSwapped
)

// menuPage identifies a genuine menu page: a full-screen list the user
// navigates into and back out of. Modal states are overlays, not pages.
const (
	menuPageMain = iota
	menuPageOptions
	menuPageWiFi
	menuPageBT
	menuPageGameSettings
	menuPageEffects
	menuPageScreenScraper
	menuPageInterface
	menuPageKeyTest
	menuPageCount
)

// updOverlay is the OTA flow's modal state above the current page.
type updOverlay uint8

const (
	updNone     updOverlay = iota
	updConfirm             // install confirmation Dialog
	updProgress            // install in flight, input locked
)

// Menu is the single context-aware overlay for both system and in-game
// settings: a floating card over the dimmed launcher or paused game frame.
type Menu struct {
	audio *platform.Audio
	input *platform.InputService
	wifi  platform.WiFiBackend
	bt    platform.BluetoothBackend

	// mask is the frame's button state, handed over by the app's input arbiter
	// in Update. The menu never derives it from the input service: the arbiter
	// owns edge detection and the published masks, so a second reading would
	// be a second truth (and the key tester would disagree with navigation).
	mask uint32

	// OnRestart restarts the device through the launcher's clean path (shutdown
	// splash, card released, init unmounts it). Nil falls back to a plain reboot.
	OnRestart func()

	// coreOpts exposes the running core's options; a no-op backend while no game runs.
	coreOpts CoreOptionsBackend

	// effects exposes the running session's video effects; nil when no game runs.
	effects EffectsBackend

	// savestates exposes the running game's savestate slots; a no-op backend while no game runs.
	savestates SavestatesBackend

	// The running game drives the savestate strip through its Saves list,
	// refreshed on open and after each edit. ssSlot is the previewed slot.
	ssGame game.Game
	ssImgs map[int]*ebiten.Image
	ssSlot int

	// ssCompact latches a deleted slot: the stack renumbers its survivors only
	// when the user leaves the menu, so the hole stays visible while deleting.
	ssCompact bool

	// Overwrite-save confirmation: the slot awaiting consent, the shared
	// Dialog, and whether answering resumes the paused game (the prompt was
	// raised by a gameplay shortcut rather than the strip).
	ssConfirmSlot   int
	ssConfirm       Dialog
	ssConfirmResume bool
	ssConfirmLoad   bool // the prompt restores a state instead of overwriting one

	// settings and scraper back the ScreenScraper account page; nil until bound.
	settings *platform.SettingsStore
	scraper  *game.Scraper
	sfx      *SoundEffects

	open   bool
	inGame bool
	ListStack

	// wifiScan paces the Wi-Fi page's background scans (policy in link.go).
	wifiScan platform.WiFiScanPolicy

	// Async status state
	mu     sync.Mutex
	status string
	busy   bool

	// upd owns the interactive OTA flow; the update pages render it.
	upd Updater

	// dispatch hands results from background workers to the Update goroutine,
	// the only writer of navigation state (page, cursor, OSK request).
	dispatch Dispatcher

	// Virtual keyboard overlay: the shared prompt widget owns the request and
	// key state; a nil prompt means the keyboard is closed and the page
	// underneath resumes.
	osk *oskPrompt

	// Disc tray picker: a modal Dialog over the main page. trayOpen says the
	// Dialog is up; tray is the shared Dialog so its cursor never aliases the
	// page list's.
	trayOpen bool
	tray     Dialog

	// OTA flow overlay: confirmation Dialog, then a locked progress screen.
	updOverlay updOverlay
	updDlg     Dialog // the install confirmation's actions and cursor

	// Emulation and Effects pages: game.CoreOption snapshots. The Emulation
	// page's optionList also carries the staged draft and save Dialog.
	gs optionList
	fx optionList

	// discs exposes the running core's disc tray; a no-op backend while no game runs.
	discs DiscsBackend

	// discSwapped is the zero-based tray index inserted by the last swap.
	discSwapped int
}

// optionList is one game.CoreOption page's state: the snapshot, the help-scroll
// clock, and — on the Emulation page — the staged draft and its save-scope
// Dialog. The Effects page leaves the draft fields zero: edits apply live.
type optionList struct {
	items   []game.CoreOption
	shownAt time.Time

	draft   map[string]string // staged option changes, key → value
	saveAsk bool              // the save-scope Dialog is up
	save    Dialog            // the save-scope Dialog itself
}

// CoreOptionsBackend exposes the running core's options to the menu. It is
// implemented by game.GameSession; while no game runs the menu binds nopCoreOptions.
// The page edits
// a local draft; ApplyOptions is the only call that reaches the core, so
// abandoning an edit never changes the running game.
type CoreOptionsBackend interface {
	Options() []game.CoreOption
	ApplyOptions(values map[string]string, scope game.CoreOptionScope) error
}

// SetCoreOptions binds the running core's options backend; nil restores the no-op backend.
func (m *Menu) SetCoreOptions(b CoreOptionsBackend) {
	if b == nil {
		b = nopCoreOptions{}
	}
	m.coreOpts = b
}

// EffectsBackend exposes the running session's video effects to the menu. It
// is implemented by Effects; edits apply live, so the page snapshots the
// option rows on entry and rebuilds them after each change.
type EffectsBackend interface {
	Options() []game.CoreOption
	SetOption(key, value string)
}

// SetEffects binds (or clears) the running session's video effects.
func (m *Menu) SetEffects(e EffectsBackend) {
	m.effects = e
}

// SavestatesBackend exposes the running game's savestate slots to the menu. It
// is implemented by game.GameSession; while no game runs the menu binds nopSavestates.
type SavestatesBackend interface {
	// Game is the running game, its Saves refreshed from the card.
	Game() game.Game
	SaveStateSlot(slot int) error
	ActiveStateSlot() int
	Slots() []game.Save
	LoadState(slot int) error
	DeleteState(slot int) error
	// CompactSlots renumbers the existing slots to fill the gaps left by
	// deleted states, like a stack.
	CompactSlots() error
}

// SetSavestates binds the running game's savestate backend; nil restores the no-op backend.
func (m *Menu) SetSavestates(b SavestatesBackend) {
	if b == nil {
		b = nopSavestates{}
	}
	m.savestates = b
}

// DiscsBackend exposes a running multi-disc game's tray to the menu. It is
// implemented by game.GameSession; while no game runs the menu binds nopDiscs.
type DiscsBackend interface {
	DiskCount() int
	CurrentDisk() int
	SwapDisk(index int) error
}

// SetDiscs binds the running game's disc tray backend; nil restores the no-op backend.
func (m *Menu) SetDiscs(b DiscsBackend) {
	if b == nil {
		b = nopDiscs{}
	}
	m.discs = b
}

// errNoGameBackend is returned by the no-op backends bound while no game runs.
var errNoGameBackend = errors.New("no game running")

// nopCoreOptions reports no options, so the Emulation page keeps its
// "No core options" status exactly like an option-less core.
type nopCoreOptions struct{}

func (nopCoreOptions) Options() []game.CoreOption { return nil }

func (nopCoreOptions) ApplyOptions(map[string]string, game.CoreOptionScope) error { return nil }

// nopSavestates reports no slots and fails every write, keeping the Save and
// Load rows inert while no game runs.
type nopSavestates struct{}

func (nopSavestates) Game() game.Game         { return game.Game{} }
func (nopSavestates) SaveStateSlot(int) error { return errNoGameBackend }
func (nopSavestates) ActiveStateSlot() int    { return 0 }
func (nopSavestates) Slots() []game.Save      { return nil }
func (nopSavestates) LoadState(int) error     { return errNoGameBackend }
func (nopSavestates) DeleteState(int) error   { return errNoGameBackend }
func (nopSavestates) CompactSlots() error     { return nil }

// nopDiscs reports an empty tray, so the Switch Disc entry never appears.
type nopDiscs struct{}

func (nopDiscs) DiskCount() int     { return 0 }
func (nopDiscs) CurrentDisk() int   { return 0 }
func (nopDiscs) SwapDisk(int) error { return errNoGameBackend }

// MenuConfig carries the menu's dependencies. Audio, wifi and bt are the
// domains its pages drive; platform.Settings and game.Scraper back the ScreenScraper page
// (nil leaves it inert); Sounds are optional.
type MenuConfig struct {
	Audio      *platform.Audio
	Input      *platform.InputService
	WiFi       platform.WiFiBackend
	BT         platform.BluetoothBackend
	Settings   *platform.SettingsStore
	Scraper    *game.Scraper
	Sounds     *SoundEffects
	NewUpdater func(onMain func(fn func()), setStatus func(string), setBusy func(bool)) Updater
}

// controllersConnected reports whether an external controller is attached.
func (m *Menu) controllersConnected() bool {
	return m.input != nil && len(m.input.ExternalControllers()) > 0
}

// NewMenu constructs the unified menu controller.
func NewMenu(cfg MenuConfig) *Menu {
	m := &Menu{
		audio:      cfg.Audio,
		input:      cfg.Input,
		wifi:       cfg.WiFi,
		bt:         cfg.BT,
		settings:   cfg.Settings,
		scraper:    cfg.Scraper,
		sfx:        cfg.Sounds,
		coreOpts:   nopCoreOptions{},
		savestates: nopSavestates{},
		discs:      nopDiscs{},
		ListStack:  newMenuStack(),
		dispatch:   NewDispatcher(),
	}
	if cfg.NewUpdater != nil {
		m.upd = cfg.NewUpdater(m.dispatch.Post, m.setStatus, m.setBusy)
	}
	m.updDlg = NewDialog("System update", "", "Install & reboot", "Cancel")
	return m
}

// IsOpen reports whether the menu is currently active.
func (m *Menu) IsOpen() bool {
	return m.open
}

// Open activates the menu for the current context and pre-warms Wi-Fi scanning.
func (m *Menu) Open(inGame bool, title string) {
	m.open = true
	m.inGame = inGame
	if title == "" {
		title = "System menu"
	}
	m.lists[menuPageMain].title = title
	// A fresh menu starts every page at the top; within a session the pages
	// keep their cursors so Back returns to where the user was.
	for i := range m.lists {
		m.lists[i].Reset()
	}
	m.root(menuPageMain)
	m.osk = nil
	m.trayOpen = false
	m.updOverlay = updNone
	m.ssConfirmSlot = -1
	m.setStatus("")

	if inGame {
		m.refreshSavestates()
		// The Save entry opens on the shortcut's target slot, the first empty
		// one after the newest state.
		m.ssSlot = m.savestates.ActiveStateSlot()
	}
	if m.wifi != nil {
		m.wifi.PrewarmScan()
	}
}

// Close deactivates the menu and stops any active Bluetooth discovery.
func (m *Menu) Close() {
	if m.page == menuPageBT && m.bt != nil {
		m.bt.StopDiscoveryAsync()
	}
	// Deleting a state leaves a hole while the menu is open, so the user sees
	// which state went away. Quitting the menu closes the gap: the survivors
	// move down and renumber like a stack.
	if m.ssCompact {
		if err := m.savestates.CompactSlots(); err != nil {
			m.setStatus("Renumber failed: " + err.Error())
		}
	}
	m.ssCompact = false
	// Leaving the menu drops staged option edits: the running core only ever
	// receives values the user explicitly saved.
	m.gs.draft = nil
	m.gs.saveAsk = false
	m.open = false
}

func (m *Menu) setStatus(s string) {
	m.mu.Lock()
	m.status = s
	m.mu.Unlock()
}

func (m *Menu) getStatus() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *Menu) isBusy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.busy
}

func (m *Menu) setBusy(b bool) {
	m.mu.Lock()
	m.busy = b
	m.mu.Unlock()
}

// cur returns the page on screen; its embedded list owns that page's rows.
func (m *Menu) cur() *MenuList {
	return m.Cur()
}

// enterPage pushes the current page for B to unwind to. The target page keeps
// its own cursor, so it reopens where the user left it.
func (m *Menu) enterPage(p int) {
	m.Enter(int(p))
	m.setStatus("")
}

// backToParent pops to the page that opened the current one (the main page at the top level).
func (m *Menu) backToParent() {
	m.sfx.PlayBack()
	m.Back(menuPageMain)
	m.setStatus("")
}

// currentMask returns the button state the arbiter handed to Update this frame: the same mask navigation and page dispatch see, so the key tester reports exactly the buttons the menu acts on.
func (m *Menu) currentMask() uint32 {
	return m.mask
}

// persistSetting saves one settings mutation; the radio backends apply the power toggle themselves.
func (m *Menu) persistSetting(update func(*platform.Settings)) {
	if m.settings == nil {
		return
	}
	_ = m.settings.Update(update)
}

// persistWiFiEnabled saves the power-toggle intent; the backend applies it.
func (m *Menu) persistWiFiEnabled(on bool) {
	m.persistSetting(func(s *platform.Settings) { s.WiFiEnabled = new(on) })
}

// persistBluetoothEnabled saves the power-toggle intent; the backend applies it.
func (m *Menu) persistBluetoothEnabled(on bool) {
	m.persistSetting(func(s *platform.Settings) { s.BluetoothEnabled = new(on) })
}

// Update advances menu navigation, background scanning, and async actions.
// pressed is this frame's edge-detected buttons from the app's input arbiter.
func (m *Menu) Update(pressed uint32) Signal {
	m.dispatch.Drain()
	m.mask = pressed
	if !m.open {
		return signalNone
	}

	if m.page == menuPageWiFi {
		m.wifiScan.Tick(m.wifi)
	}

	// Modal overlays own input before the page underneath.
	switch m.updOverlay {
	case updConfirm:
		return m.updateConfirm(pressed)
	case updProgress:
		return signalNone // install in flight: input locked until reboot
	}
	if m.osk != nil {
		return m.updateOSK(pressed)
	}
	if m.trayOpen {
		return m.updateDiscTray(pressed)
	}

	switch m.page {
	case menuPageMain:
		return m.updateMain(pressed)
	case menuPageOptions:
		return m.updateOptions(pressed)
	case menuPageWiFi:
		return m.updateWiFi(pressed)
	case menuPageBT:
		return m.updateBT(pressed)
	case menuPageGameSettings:
		return m.updateGameSettings(pressed)
	case menuPageEffects:
		return m.updateEffects(pressed)
	case menuPageScreenScraper:
		return m.updateScreenScraper(pressed)
	case menuPageInterface:
		return m.updateInterface(pressed)
	case menuPageKeyTest:
		return m.updateKeyTest(pressed)
	}
	return signalNone
}

// --- Main page ---

// volumeItem builds the context-aware volume row on the 0-10 scale.
func (m *Menu) volumeItem() MenuItem {
	level := 0
	if m.audio != nil {
		level = m.audio.VolumeLevel()
	}
	return MenuItem{
		name:  "Sound volume",
		value: strconv.Itoa(level),
		open:  func() Signal { m.changeVolume(1); return signalNone },
		cycle: m.changeVolume,
	}
}

// changeVolume steps the menu volume; the audio domain shows the volume pill.
func (m *Menu) changeVolume(dir int) {
	if m.audio == nil {
		return
	}
	if m.audio.AddVolume(dir * 10) {
		m.sfx.PlayNav()
	}
}

// mainItems builds the main page rows for the current context. In-game the
// list adds game-specific commands (Continue, Save, Load, Options, ... Quit); the
// launcher keeps its flat list of system pages.
func (m *Menu) mainItems() []MenuItem {
	if m.inGame {
		items := []MenuItem{
			{name: "Continue", open: func() Signal { m.sfx.PlayBack(); m.Close(); return SignalClose }},
			{
				name:    "Save",
				open:    func() Signal { m.saveSlot(m.ssSlot); return signalNone },
				cycle:   func(dir int) { m.stepSlot(dir, true) },
				aux:     func() { m.deleteState(m.ssSlot) },
				focus:   func() { m.ssSlot = m.savestates.ActiveStateSlot() },
				preview: func(dst *ebiten.Image, r image.Rectangle) { m.drawSlotPreview(dst, r, true) },
				hints:   []barItem{{Badge: "A", Text: "Save"}, {Badge: "X", Text: "Delete"}, {Badge: "B", Text: "Resume"}},
			},
			{
				name:  "Load",
				open:  func() Signal { return m.loadSlot(m.ssSlot) },
				cycle: func(dir int) { m.stepSlot(dir, false) },
				aux:   func() { m.deleteState(m.ssSlot) },
				focus: m.focusNewestState,
				preview: func(dst *ebiten.Image, r image.Rectangle) {
					m.drawSlotPreview(dst, r, false)
				},
				hints: []barItem{{Badge: "A", Text: "Load"}, {Badge: "X", Text: "Delete"}, {Badge: "B", Text: "Resume"}},
			},
		}
		if m.controllersConnected() {
			items = append(items, m.volumeItem())
		}
		items = append(items, MenuItem{name: "Options", open: func() Signal { m.enterPage(menuPageOptions); return signalNone }})
		// Multi-disc games get a tray entry before Quit; single-disc cores
		// never show it.
		if n := m.diskCount(); n > 1 {
			items = append(items, MenuItem{
				name:  "Switch disc",
				value: fmt.Sprintf("%d/%d", m.currentDisk(n)+1, n),
				open:  func() Signal { m.sfx.PlayEnter(); m.enterDisks(); return signalNone },
			})
		}
		return append(items, MenuItem{
			name:        "Quit",
			destructive: true,
			open:        func() Signal { m.sfx.PlayBack(); m.Close(); return SignalQuitGame },
		})
	}

	items := []MenuItem{
		{name: "Wi-Fi", value: m.wifiValue(), open: m.openWiFi},
		{name: "Bluetooth", value: m.bluetoothValue(), open: m.openBT},
		{name: "Interface", open: func() Signal { m.enterPage(menuPageInterface); return signalNone }},
		{name: "Check for updates", open: func() Signal { m.sfx.PlayEnter(); m.startUpdateCheck(); return signalNone }},
		{name: "Power off", destructive: true, open: func() Signal { m.sfx.PlayBack(); m.Close(); return SignalPoweroff }},
	}
	if m.controllersConnected() {
		// Keep the controller-only entry next to the other system settings,
		// ahead of the terminal actions.
		items = append(items[:len(items)-1], append([]MenuItem{m.volumeItem()}, items[len(items)-1:]...)...)
	}
	return items
}

func (m *Menu) updateMain(pressed uint32) Signal {
	if m.isBusy() {
		return signalNone
	}
	if m.ssConfirmSlot >= 0 {
		return m.updateSaveConfirm(pressed)
	}
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		m.sfx.PlayBack()
		m.Close()
		return SignalClose
	}

	page, ev, moved := m.pollList(pressed, m.mainItems())
	if moved {
		m.sfx.PlayNav()
		m.focusSlot(page.Selected())
	}
	it := page.Selected()

	switch ev {
	case listLeft, listRight:
		if it.cycle != nil {
			dir := 1
			if ev == listLeft {
				dir = -1
			}
			it.cycle(dir)
		}
	case listConfirm:
		if it.open != nil {
			return it.open()
		}
	case listAux:
		if it.aux != nil {
			it.aux()
		}
	}
	return signalNone
}

// --- Save states ---
// The Save and Load rows act on a previewed slot: left/right steps it, A
// writes or restores it, X deletes it. Overwrites and restores ask first.

// slotPositions lists the slots the strip steps through in order: every
// existing slot, plus the next free one when Save may extend the list.
func (m *Menu) slotPositions(save bool) []int {
	saves := m.ssGame.Saves
	positions := make([]int, 0, len(saves)+1)
	after := -1
	for _, s := range saves {
		positions = append(positions, s.Slot)
		after = s.Slot
	}
	if save {
		positions = append(positions, game.NextEmptySlot(saves, after))
	}
	return positions
}

// focusSlot seeds the row's preview state when it takes the cursor.
func (m *Menu) focusSlot(it MenuItem) {
	if it.focus != nil {
		it.focus()
	}
}

// focusNewestState seeds the Load preview on the newest existing state.
func (m *Menu) focusNewestState() {
	if newest := m.ssGame.NewestSave(); newest != nil {
		m.ssSlot = newest.Slot
		return
	}
	m.ssSlot = 0
}

// stepSlot moves the Save/Load preview to the next position, wrapping over the
// existing slots (plus the spare Save slot).
func (m *Menu) stepSlot(dir int, save bool) {
	positions := m.slotPositions(save)
	if len(positions) == 0 {
		return
	}
	idx := slices.Index(positions, m.ssSlot)
	if idx < 0 {
		idx = 0
	}
	m.ssSlot = positions[(idx+dir+len(positions))%len(positions)]
	m.sfx.PlayNav()
}

// saveSlot writes into the previewed slot, asking before overwriting.
func (m *Menu) saveSlot(slot int) {
	if _, exists := m.ssGame.Save(slot); exists {
		m.requestConfirm(slot, false, false)
		return
	}
	m.saveState(slot)
}

// loadSlot restores the previewed slot and resumes the game.
func (m *Menu) loadSlot(slot int) Signal {
	if len(m.ssGame.Saves) == 0 {
		m.setStatus("No saves found")
		return signalNone
	}
	if _, exists := m.ssGame.Save(slot); !exists {
		m.setStatus(fmt.Sprintf("Slot %d is empty", slot+1))
		return signalNone
	}
	if err := m.savestates.LoadState(slot); err != nil {
		m.setStatus("Load failed: " + err.Error())
		return signalNone
	}
	m.Close()
	return SignalClose
}

// saveState writes the current state into the given slot and refreshes the preview so the new thumbnail shows.
func (m *Menu) saveState(slot int) {
	if err := m.savestates.SaveStateSlot(slot); err != nil {
		m.setStatus("Save failed: " + err.Error())
	} else {
		m.setStatus(fmt.Sprintf("Saved state slot %d", slot+1))
	}
	m.refreshSavestates()
	m.ssSlot = slot
}

// requestConfirm raises the savestate confirmation Dialog. load selects the load warning over the overwrite one; resumeAfter is set when the prompt came from a shortcut outside the menu.
func (m *Menu) requestConfirm(slot int, load, resumeAfter bool) {
	m.ssConfirmSlot = slot
	m.ssConfirmResume = resumeAfter
	m.ssConfirmLoad = load
	if load {
		m.ssConfirm = NewDialog("Load save state?",
			fmt.Sprintf("Slot %d will replace the current game.\nProgress since it was saved will be lost.", slot+1),
			"Load", "Cancel")
	} else {
		m.ssConfirm = NewDialog("Overwrite save?",
			fmt.Sprintf("Slot %d already has a save state.", slot+1),
			"Overwrite", "Cancel")
	}
	m.sfx.PlayNav()
}

// PromptOverwriteSave asks whether to overwrite an occupied slot, resuming the game once the prompt is answered. Used by the shortcut save action, where the menu is opened solely to host the confirmation.
func (m *Menu) PromptOverwriteSave(slot int) {
	m.requestConfirm(slot, false, true)
}

// PromptLoadState asks whether to restore a slot, warning that the current progress is lost, and resumes the game once the prompt is answered. Used by the shortcut load action.
func (m *Menu) PromptLoadState(slot int) {
	m.requestConfirm(slot, true, true)
}

// updateSaveConfirm routes the overwrite Dialog: the first action confirms,
// Cancel and B dismiss. resumeAfter closes the menu once answered.
func (m *Menu) updateSaveConfirm(pressed uint32) Signal {
	slot, load, resume := m.ssConfirmSlot, m.ssConfirmLoad, m.ssConfirmResume
	dismiss := func() Signal {
		m.ssConfirmSlot = -1
		m.ssConfirmLoad = false
		if resume {
			m.Close()
			return SignalClose
		}
		return signalNone
	}
	switch m.ssConfirm.Update(pressed) {
	case DialogMoved:
		m.sfx.PlayNav()
	case DialogCancelled:
		m.sfx.PlayBack()
		return dismiss()
	case DialogConfirmed:
		confirmed := m.ssConfirm.sel == 0
		m.ssConfirmSlot = -1
		m.ssConfirmLoad = false
		switch {
		case !confirmed:
			m.sfx.PlayBack()
		case load:
			if !m.restoreState(slot) {
				// Keep the menu up so the failure is readable; the game stays
				// paused until the player leaves.
				return signalNone
			}
		default:
			m.saveState(slot)
		}
		if resume {
			m.Close()
			return SignalClose
		}
	}
	return signalNone
}

// deleteState removes the given savestate slot and refreshes the strip. The preview falls back to the preceding slot (or the newest survivor), so it never lands on the hole the delete just left.
func (m *Menu) deleteState(slot int) {
	if _, exists := m.ssGame.Save(slot); !exists {
		m.setStatus("No save to delete")
		return
	}
	if err := m.savestates.DeleteState(slot); err != nil {
		m.setStatus("Delete failed: " + err.Error())
	} else {
		m.setStatus(fmt.Sprintf("Deleted slot %d", slot+1))
		m.ssCompact = true
	}
	m.refreshSavestates()
	m.ssSlot = game.PreviousSlot(m.ssGame.Saves, slot)
}

// restoreState loads a confirmed slot, reporting failures in the menu.
func (m *Menu) restoreState(slot int) bool {
	if err := m.savestates.LoadState(slot); err != nil {
		m.setStatus("Load failed: " + err.Error())
		return false
	}
	return true
}

// refreshSavestates re-snapshots the slots and clears cached thumbnails.
func (m *Menu) refreshSavestates() {
	m.ssGame.Saves = m.savestates.Slots()
	for _, img := range m.ssImgs {
		if img != nil {
			img.Deallocate()
		}
	}
	m.ssImgs = make(map[int]*ebiten.Image)
	if m.ssSlot > len(m.ssGame.Saves) {
		m.ssSlot = len(m.ssGame.Saves)
	}
}

// stateThumb decodes and caches the preview thumbnail of a slot, returning nil when the slot has none.
func (m *Menu) stateThumb(slot int) *ebiten.Image {
	save, exists := m.ssGame.Save(slot)
	if !exists || save.Thumbnail == "" {
		return nil
	}
	if img, ok := m.ssImgs[slot]; ok {
		return img
	}
	var img *ebiten.Image
	if src, err := util.DecodeImageFile(save.Thumbnail); err == nil {
		img = ebiten.NewImageFromImage(src)
	}
	m.ssImgs[slot] = img
	return img
}

// drawSlotPreview paints the focused save-state slot beside the menu: thumbnail (or an empty-slot plaque), caption and slot dots.
func (m *Menu) drawSlotPreview(screen *ebiten.Image, content image.Rectangle, save bool) {
	const (
		thumbW = 256
		thumbH = 176
	)
	r := image.Rect(content.Max.X-thumbW, content.Min.Y, content.Max.X, content.Min.Y+thumbH)

	positions := m.slotPositions(save)
	idx := slices.Index(positions, m.ssSlot)
	if idx < 0 {
		DrawText(screen, "No saves found", float64(r.Min.X), float64(vcenterY(r.Min.Y, r.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.menuTextMuted})
		return
	}

	caption := fmt.Sprintf("Slot %d · Empty", m.ssSlot+1)
	if info, exists := m.ssGame.Save(m.ssSlot); exists {
		caption = fmt.Sprintf("Slot %d · %s ago", m.ssSlot+1, util.DescribeAge(time.Since(info.ModTime)))
	}
	// A slot with no thumbnail still occupies the card's box, so the preview
	// keeps its geometry and the caption reads as the title.
	drawMedia(screen, r, Media{Image: m.stateThumb(m.ssSlot)}, caption, "", true, true)
	drawPageDots(screen, (r.Min.X+r.Max.X)/2, r.Max.Y+12, len(positions), idx, true)
}

// --- Options page ---

// optionsItems is the in-game Options page: the system toggles plus the two
// settings pages the pause menu offers.
func (m *Menu) optionsItems() []MenuItem {
	return []MenuItem{
		{name: "Wi-Fi", value: m.wifiValue(), open: m.openWiFi},
		{name: "Bluetooth", value: m.bluetoothValue(), open: m.openBT},
		{name: "Emulation", open: func() Signal { m.enterGameSettings(); return signalNone }},
		{name: "Effects", open: func() Signal { m.enterEffects(); return signalNone }},
	}
}

// updateOptions routes the Options page to the service and settings pages.
func (m *Menu) updateOptions(pressed uint32) Signal {
	page, ev, _ := m.pagePoll(pressed, m.optionsItems())
	if ev != listConfirm {
		return signalNone
	}
	if it := page.Selected(); it.open != nil {
		return it.open()
	}
	return signalNone
}

// --- Interface page ---

// settingTheme returns the persisted Interface theme name ("" = default).
func (m *Menu) settingTheme() string {
	if m.settings == nil {
		return ""
	}
	return m.settings.Snapshot().InterfaceTheme
}

// themeName is the active Interface palette name for the menu rows.
func (m *Menu) themeName() string {
	return interfaceThemes[themeIndexByName(m.settingTheme())].name
}

// cycleInterface switches to the next (dir 1) or previous (dir -1) Interface palette, applying it immediately and persisting the choice.
func (m *Menu) cycleInterface(dir int) {
	next := (themeIndexByName(m.settingTheme()) + dir + len(interfaceThemes)) % len(interfaceThemes)
	t := interfaceThemes[next]
	UseTheme(t.theme)
	if m.settings != nil {
		_ = m.settings.Update(func(s *platform.Settings) { s.InterfaceTheme = t.name })
	}
}

func (m *Menu) toggleInterfaceSounds() {
	if m.settings == nil {
		return
	}
	next := !m.settings.Snapshot().SoundsEnabled()
	_ = m.settings.Update(func(s *platform.Settings) {
		s.InterfaceSounds = &next
	})
	m.sfx.PlayNav()
}

// interfaceItems builds the Interface page rows.
func (m *Menu) interfaceItems() []MenuItem {
	soundsVal := "On"
	if m.settings != nil && !m.settings.Snapshot().SoundsEnabled() {
		soundsVal = "Off"
	}
	return []MenuItem{
		{
			name:  "Theme",
			value: m.themeName(),
			open:  func() Signal { m.cycleInterface(1); m.sfx.PlayNav(); return signalNone },
			cycle: func(dir int) { m.cycleInterface(dir); m.sfx.PlayNav() },
		},
		{
			name:  "Interface sounds",
			value: soundsVal,
			open:  func() Signal { m.toggleInterfaceSounds(); return signalNone },
			cycle: func(int) { m.toggleInterfaceSounds() },
		},
		{name: "ScreenScraper account", value: m.scraperUser(), open: func() Signal { m.enterScreenScraper(); return signalNone }},
		{name: "Key tester", open: func() Signal { m.enterKeyTest(); return signalNone }},
	}
}

func (m *Menu) updateInterface(pressed uint32) Signal {
	page, ev, _ := m.pagePoll(pressed, m.interfaceItems())
	it := page.Selected()
	switch ev {
	case listLeft, listRight:
		if it.cycle != nil {
			dir := 1
			if ev == listLeft {
				dir = -1
			}
			it.cycle(dir)
		}
	case listConfirm:
		if it.open != nil {
			return it.open()
		}
	}
	return signalNone
}

// --- ScreenScraper account page ---
//
// The page edits the one ScreenScraper account the background scraper uses.
// Stored values are only ever compared for presence, so both rows show a
// placeholder instead of the secret itself: the keyboard is seeded with an
// empty field rather than with the stored credential.

func (m *Menu) enterScreenScraper() {
	if m.settings == nil {
		m.setStatus("ScreenScraper unavailable")
		return
	}
	m.enterPage(menuPageScreenScraper)
}

// scraperUser is the stored login as the Interface row shows it.
func (m *Menu) scraperUser() string {
	if m.settings == nil {
		return "N/A"
	}
	return util.ValueOr(m.settings.Snapshot().ScreenscraperUser, "Not set")
}

// screenScraperItems builds the credential rows: the login is shown, the
// password is masked to its length.
func (m *Menu) screenScraperItems() []MenuItem {
	st := m.settings.Snapshot()
	pass := "Not set"
	if p := util.ValueOr(st.ScreenscraperPassword, ""); p != "" {
		pass = strings.Repeat("*", min(len(p), 20))
	}
	return []MenuItem{
		{name: "Login", value: util.ValueOr(st.ScreenscraperUser, "Not set"),
			open: func() Signal { m.askScraperCredential(false); return signalNone }},
		{name: "Password", value: pass,
			open: func() Signal { m.askScraperCredential(true); return signalNone }},
	}
}

func (m *Menu) updateScreenScraper(pressed uint32) Signal {
	page, ev, _ := m.pagePoll(pressed, m.screenScraperItems())
	if ev != listConfirm {
		return signalNone
	}
	if it := page.Selected(); it.open != nil {
		return it.open()
	}
	return signalNone
}

// askScraperCredential opens the keyboard for one credential. The field starts
// empty — the stored value is never prefilled — and the prompt reports whether
// something is already stored. Submitting replaces the stored credential.
func (m *Menu) askScraperCredential(password bool) {
	field, stored, set := "login", m.settings.Snapshot().ScreenscraperUser, "Login"
	if password {
		field, stored, set = "password", m.settings.Snapshot().ScreenscraperPassword, "Password"
	}
	// The keyboard has no masked-field prefill, so it says in words whether a
	// value is stored instead of reproducing it. The field starts empty and
	// typing replaces the whole credential.
	state := "not set"
	if util.ValueOr(stored, "") != "" {
		state = "set"
	}
	m.openOSK(oskRequest{
		heading: "ScreenScraper " + field,
		hint:    set + " is " + state + " · type to replace it",
		masked:  password,
		submit: func(v string) {
			if password {
				m.saveScraperSecret(func(s *platform.Settings) { s.ScreenscraperPassword = stringPtr(v) })
				return
			}
			m.saveScraperSecret(func(s *platform.Settings) { s.ScreenscraperUser = stringPtr(v) })
		},
	})
}

// stringPtr stores an empty entry as no value at all.
func stringPtr(v string) *string {
	if v == "" {
		return nil
	}
	return new(v)
}

// saveScraperSecret stores one ScreenScraper credential and nudges the scraper.
func (m *Menu) saveScraperSecret(set func(*platform.Settings)) {
	if err := m.settings.Update(set); err != nil {
		m.setStatus("Save failed: " + err.Error())
		return
	}
	m.setStatus("Saved")
	if m.scraper != nil {
		m.scraper.Nudge()
	}
}

// --- Wi-Fi page ---

// wifiValue summarizes the Wi-Fi radio state for a menu row.
func (m *Menu) wifiValue() string {
	if m.wifi == nil {
		return "Off"
	}
	st := m.wifi.State()
	switch {
	case !st.Available:
		return "N/A"
	case st.ConnectedSSID != "":
		return st.ConnectedSSID
	case st.Powered:
		return "On"
	}
	return "Off"
}

func (m *Menu) enterWiFi() {
	m.enterPage(menuPageWiFi)
	m.wifiScan.Reset()
	if m.wifi != nil && m.wifi.State().Powered {
		m.wifiScan.Kick()
		m.wifi.ScanAsync()
	}
}

// powerToggleItem builds the pinned first row of a radio page (Wi-Fi,
// Bluetooth): the radio's name with its power state, noting an active scan.
func powerToggleItem(label string, powered, scanning bool) MenuItem {
	value := "Off"
	if powered {
		value = "On"
		if scanning {
			value = "On (scanning...)"
		}
	}
	return MenuItem{name: label, value: value, fixed: true}
}

// wifiItems builds the Wi-Fi rows: the power toggle pinned on top, then one
// row per discovered network while powered.
func (m *Menu) wifiItems(st platform.WiFiState) []MenuItem {
	items := []MenuItem{powerToggleItem("Wi-Fi", st.Powered, st.Scanning)}
	if !st.Powered {
		return items
	}
	for _, n := range st.Networks {
		var icons []IconName
		if n.Type != "open" {
			icons = append(icons, IconKey)
		}
		icons = append(icons, signalIcon(n.Signal))
		right := ""
		switch {
		case st.ConnectingPath == n.Path:
			right = "Connecting..."
		case n.Connected:
			right = "Connected"
		case n.Known:
			right = "Saved"
		}
		items = append(items, MenuItem{name: n.SSID, value: right, valueIcons: icons})
	}
	return items
}

func (m *Menu) updateWiFi(pressed uint32) Signal {
	if m.wifi == nil {
		if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
			m.backToParent()
		}
		return signalNone
	}

	st := m.wifi.State()
	// Row 0 is the pinned power toggle; the networks follow it.
	page, ev, moved := m.pagePoll(pressed, m.wifiItems(st))
	if moved {
		m.wifiScan.Reset() // moved off the idle window: rescan soon
	}
	cur := page.Cursor()

	if cur == 0 {
		if ev == listConfirm || ev == listLeft || ev == listRight {
			target := !st.Powered
			m.wifiScan.Reset()
			m.wifiScan.Kick()
			m.persistWiFiEnabled(target)
			m.wifi.SetPoweredAsync(target)
		}
		return signalNone
	}

	if ev == listAux && pressed&(1<<platform.DeviceIDJoypadX) != 0 && st.Powered {
		net := st.Networks[cur-1]
		if net.Known || net.Connected {
			go func() { _ = m.wifi.ForgetNetwork(net.Path) }()
		}
		return signalNone
	}

	if ev == listConfirm && st.Powered && st.ConnectingPath == "" {
		net := st.Networks[cur-1]
		if net.Connected {
			return signalNone
		}
		if net.Known || net.Type == "open" {
			m.connectWiFi(net, "")
		} else {
			m.openOSK(m.wifiOSK(net, ""))
		}
	}
	return signalNone
}

// wifiOSK builds the keyboard prompt for joining a Wi-Fi network.
func (m *Menu) wifiOSK(net platform.WiFiNetwork, status string) oskRequest {
	return oskRequest{
		heading: "Password: " + net.SSID,
		masked:  true,
		status:  status,
		submit: func(pass string) {
			m.connectWiFi(net, pass)
		},
	}
}

func (m *Menu) connectWiFi(net platform.WiFiNetwork, passphrase string) {
	m.setStatus("")
	go platform.ConnectNetwork(m.wifi, net, passphrase, func() {
		m.dispatch.Post(func() {
			m.openOSK(m.wifiOSK(net, "Wrong passphrase"))
		})
	})
}

// --- Bluetooth page ---

// bluetoothValue summarizes the Bluetooth radio state for a menu row.
func (m *Menu) bluetoothValue() string {
	if m.bt == nil {
		return "Off"
	}
	st := m.bt.State()
	switch {
	case !st.Available:
		return "N/A"
	case st.Powered:
		connected := 0
		for _, d := range st.Devices {
			if d.Connected {
				connected++
			}
		}
		if connected > 0 {
			return fmt.Sprintf("%d connected", connected)
		}
		return "On"
	}
	return "Off"
}

func (m *Menu) enterBT() {
	m.enterPage(menuPageBT)
	if m.bt != nil && m.bt.State().Powered {
		m.bt.StartDiscoveryAsync()
	}
}

// btItems builds the Bluetooth rows: the power toggle pinned on top, then one
// row per discovered device while powered.
func (m *Menu) btItems(st platform.BluetoothState) []MenuItem {
	items := []MenuItem{powerToggleItem("Bluetooth", st.Powered, st.Discovering)}
	if !st.Powered {
		return items
	}
	for _, d := range st.Devices {
		right := d.Kind.String()
		switch {
		case d.Connecting:
			right = "Connecting..."
		case d.Connected:
			right = d.Kind.String() + " | Connected"
		case d.Paired:
			right = d.Kind.String() + " | Paired"
		}
		items = append(items, MenuItem{name: d.Name, value: right})
	}
	return items
}

func (m *Menu) updateBT(pressed uint32) Signal {
	if m.bt == nil {
		if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
			m.backToParent()
		}
		return signalNone
	}
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		m.bt.StopDiscoveryAsync()
	}

	st := m.bt.State()
	// Row 0 is the pinned power toggle; the devices follow it.
	page, ev, _ := m.pagePoll(pressed, m.btItems(st))
	cur := page.Cursor()

	if cur == 0 {
		if ev == listConfirm || ev == listLeft || ev == listRight {
			target := !st.Powered
			m.persistBluetoothEnabled(target)
			m.bt.SetPoweredAsync(target)
		}
		return signalNone
	}

	if ev == listAux && pressed&(1<<platform.DeviceIDJoypadX) != 0 && st.Powered {
		dev := st.Devices[cur-1]
		go func() { _ = m.bt.Unpair(dev.Path) }()
		return signalNone
	}

	if ev == listConfirm && st.Powered {
		dev := st.Devices[cur-1]
		if dev.Connecting {
			return signalNone
		}
		go func() {
			if dev.Connected {
				_ = m.bt.Disconnect(dev.Path)
				return
			}
			if err := m.bt.Connect(dev.Path); err != nil && !dev.Paired {
				// Silently drop unpaired stale device.
				m.bt.DropDevice(dev.Path)
			}
		}()
	}
	return signalNone
}

// --- game.CoreOption pages ---
// The Emulation page (the running core's options, edited as a draft saved
// through the scope prompt) and the Effects page (the session's video
// effects, applied live) share the optionList mechanics: snapshot on enter,
// ◀▶/A cycle values, help text scrolls below the list.

// enterOptionList snapshots items into l and opens page, or reports the empty
// state through the page's status line. Entering always starts a fresh list:
// staged drafts and dialogs do not survive re-entry.
func (m *Menu) enterOptionList(p int, l *optionList, items []game.CoreOption, empty string) {
	if len(items) == 0 {
		m.setStatus(empty)
		return
	}
	*l = optionList{items: items, shownAt: time.Now()}
	m.enterPage(p)
}

// enterGameSettings snapshots the running core's options for the Emulation page.
func (m *Menu) enterGameSettings() {
	m.enterOptionList(menuPageGameSettings, &m.gs, m.coreOpts.Options(), "No core options")
}

// coreOptionItems converts core-option snapshots into list rows; a value that
// differs from the core default gets the " *" modified marker.
func coreOptionItems(items []game.CoreOption) []MenuItem {
	out := make([]MenuItem, len(items))
	for i, opt := range items {
		value := choiceLabel(opt, opt.Value)
		if opt.Value != opt.Default {
			value += " *"
		}
		out[i] = MenuItem{name: opt.Label, value: value}
	}
	return out
}

// pollOptionList polls a game.CoreOption page's rebuilt rows. It reports ok=false
// when B backed out to the parent page — pagePoll already navigated, so the
// caller must not dispatch. A cursor move restarts the help scroll.
func (m *Menu) pollOptionList(pressed uint32, l *optionList) (page *MenuList, ok bool) {
	page, _, moved := m.pagePoll(pressed, coreOptionItems(l.items))
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		return nil, false
	}
	if moved {
		l.shownAt = time.Now()
	}
	return page, true
}

// updateGameSettings edits a local draft. Values only reach the running core when the user saves them from the scope prompt.
func (m *Menu) updateGameSettings(pressed uint32) Signal {
	if m.gs.saveAsk {
		return m.updateSaveScope(pressed)
	}
	if len(m.gs.draft) > 0 && pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		m.gs.saveAsk = true
		m.gs.save = NewDialog("Save settings",
			"Apply these settings to this game only, or always for this core?\nAlways applies to every game and system using this emulator.",
			"This game", "Always")
		m.sfx.PlayEnter()
		return signalNone
	}
	page, ok := m.pollOptionList(pressed, &m.gs)
	if !ok || len(m.gs.items) == 0 {
		return signalNone
	}

	cur := page.Cursor()
	opt := m.gs.items[cur]
	if pressed&(1<<platform.DeviceIDJoypadX) != 0 {
		if opt.Value != opt.Default {
			m.setDraftOption(cur, opt.Default)
		}
		return signalNone
	}
	// A cycles forward like ◀▶; Start deliberately does not (matches the old page).
	if next, ok := nextOptionValue(opt, pressed); ok {
		m.setDraftOption(cur, next)
	}
	return signalNone
}

// setDraftOption stages one value without touching the running core.
func (m *Menu) setDraftOption(index int, value string) {
	if index < 0 || index >= len(m.gs.items) {
		return
	}
	if m.gs.draft == nil {
		m.gs.draft = make(map[string]string)
	}
	m.gs.draft[m.gs.items[index].Key] = value
	m.gs.items[index].Value = value
}

// updateSaveScope routes the save-scope Dialog: the shared Dialog owns
// navigation and A/B; X discards the staged changes.
func (m *Menu) updateSaveScope(pressed uint32) Signal {
	switch m.gs.save.Update(pressed) {
	case DialogMoved:
		m.sfx.PlayNav()
	case DialogCancelled:
		m.gs.saveAsk = false
		m.sfx.PlayBack()
	case DialogConfirmed:
		scope := game.CoreOptionsForGame
		status := "Saved for this game"
		if m.gs.save.sel == 1 {
			scope = game.CoreOptionsForCore
			status = "Saved for this core"
		}
		if err := m.coreOpts.ApplyOptions(m.gs.draft, scope); err != nil {
			m.setStatus("Save failed: " + err.Error())
			return signalNone
		}
		m.gs.draft = nil
		m.gs.saveAsk = false
		m.sfx.PlayEnter()
		m.backToParent()
		m.setStatus(status)
		return signalNone
	}
	if pressed&(1<<platform.DeviceIDJoypadX) != 0 {
		m.gs.draft = nil
		m.gs.saveAsk = false
		m.sfx.PlayBack()
		m.backToParent()
		m.setStatus("Changes discarded")
	}
	return signalNone
}

// enterEffects snapshots the running session's video effects page.
func (m *Menu) enterEffects() {
	if m.effects == nil {
		m.setStatus("No effects available")
		return
	}
	m.enterOptionList(menuPageEffects, &m.fx, m.effects.Options(), "No effects available")
}

func (m *Menu) updateEffects(pressed uint32) Signal {
	page, ok := m.pollOptionList(pressed, &m.fx)
	if !ok || len(m.fx.items) == 0 || m.effects == nil {
		return signalNone
	}

	cur := page.Cursor()
	opt := m.fx.items[cur]
	if next, ok := nextOptionValue(opt, pressed); ok {
		m.effects.SetOption(opt.Key, next)
		// The row set changes with the mode (Scale Factor only exists for
		// Native, Bezel only when art exists), so rebuild the snapshot.
		m.fx.items = m.effects.Options()
		page.SetItems(coreOptionItems(m.fx.items))
	}
	return signalNone
}

// --- System update overlay ---

func (m *Menu) startUpdateCheck() {
	if m.upd == nil {
		m.setStatus("Updates unavailable")
		return
	}
	m.setBusy(true)
	m.upd.Check(func() {
		m.updDlg.sel = 0
		m.updOverlay = updConfirm
	})
}

func (m *Menu) updateConfirm(pressed uint32) Signal {
	if m.isBusy() {
		return signalNone
	}
	dismiss := func() Signal {
		m.updOverlay = updNone
		m.sfx.PlayBack()
		m.setStatus("")
		return signalNone
	}
	switch m.updDlg.Update(pressed) {
	case DialogMoved:
		m.sfx.PlayNav()
	case DialogCancelled:
		return dismiss()
	case DialogConfirmed:
		if m.updDlg.sel == 1 || m.upd.Pending() == nil {
			return dismiss()
		}
		m.setBusy(true)
		m.upd.Apply(
			func() { m.updOverlay = updProgress },
			func(err error) {
				m.updOverlay = updConfirm
				m.updDlg.sel = 0
				m.setStatus("Update failed: " + err.Error())
			},
			func() {
				if m.OnRestart != nil {
					m.OnRestart()
				} else {
					platform.RebootDevice()
				}
			},
		)
	}
	return signalNone
}

// drawUpdateProgress renders the OTA install screen: status line, progress bar and a no-power-off note. Input is locked until the reboot.
func (m *Menu) drawUpdateProgress(screen *ebiten.Image, w, h int) {
	p := m.upd.Progress()

	content := m.drawScreen(screen, w, h)

	DrawText(screen, p.Message, float64(content.Min.X), float64(content.Min.Y+2),
		TextOptions{Size: textBody, Weight: weightSemiBold, Color: theme.menuText})

	// The reboot phase is a message, not more work: showing the completed bar
	// again here read as a second, nonsensical progress bar.
	if p.Phase == "reboot" {
		return
	}

	// One bar covers the whole install: download, extraction and applying all
	// report into the same percentage.
	bar := image.Rect(content.Min.X, content.Min.Y+32, content.Max.X, content.Min.Y+48)
	frac := indeterminateBarFrac(time.Now())
	if p.Percent >= 0 {
		frac = float64(p.Percent) / 100
	}
	drawProgressBar(screen, bar, max(0.02, frac)) // never fully empty while working

	DrawText(screen, "Do not power off the device.", float64(content.Min.X), float64(content.Min.Y+62),
		TextOptions{Size: textSmall, Color: theme.menuTextMuted})
}

// --- Disc tray overlay ---

// diskCount returns the running core's disc count, 0 when it exposes none.
func (m *Menu) diskCount() int {
	return max(0, m.discs.DiskCount())
}

// currentDisk clamps the inserted disc index to the available discs.
func (m *Menu) currentDisk(n int) int {
	if n <= 0 {
		return 0
	}
	return min(max(0, m.discs.CurrentDisk()), n-1)
}

// enterDisks opens the disc tray picker over the main page.
func (m *Menu) enterDisks() {
	n := m.diskCount()
	if n <= 1 {
		m.setStatus("No disc changes available")
		return
	}
	m.tray = NewDialog("Switch disc", "")
	m.tray.maxRows = 6
	m.tray.sel = m.currentDisk(n)
	m.trayOpen = true
}

// diskItems builds the disc-tray rows with the inserted disc checked.
func diskItems(n, current int) []MenuItem {
	items := make([]MenuItem, n)
	for i := range n {
		on := i == current
		items[i] = MenuItem{name: fmt.Sprintf("Disc %d", i+1), checked: on}
		if on {
			items[i].value = "Inserted"
		}
	}
	return items
}

// updateDiscTray routes the tray Dialog: A inserts the focused disc and resumes, B backs out without changing anything.
func (m *Menu) updateDiscTray(pressed uint32) Signal {
	n := m.diskCount()
	if n <= 1 {
		m.trayOpen = false
		return signalNone
	}
	m.tray.SetItems(diskItems(n, m.currentDisk(n)))
	switch m.tray.Update(pressed) {
	case DialogMoved:
		m.sfx.PlayNav()
		return signalNone
	case DialogCancelled:
		m.sfx.PlayBack()
		m.trayOpen = false
		return signalNone
	case DialogConfirmed:
	default:
		return signalNone
	}

	// Inserting the disc that is already in the tray just resumes.
	disc := m.tray.Cursor()
	inserted := disc != m.discs.CurrentDisk()
	if inserted {
		if err := m.discs.SwapDisk(disc); err != nil {
			m.setStatus("Disc change failed: " + err.Error())
			return signalNone
		}
		m.sfx.PlayEnter()
		m.discSwapped = disc
	}
	m.trayOpen = false
	m.Close()
	if inserted {
		return SignalDiscSwapped
	}
	return SignalClose
}

// SwappedDisc returns the 1-based disc inserted by the last tray change.
func (m *Menu) SwappedDisc() int {
	return m.discSwapped + 1
}

// drawDiscTray renders the tray picker as a modal over the main page.
func (m *Menu) drawDiscTray(screen *ebiten.Image) {
	if n := m.diskCount(); n > 1 {
		m.tray.SetItems(diskItems(n, m.currentDisk(n)))
		m.tray.MenuList.Draw(screen, screen.Bounds())
	}
}

// --- Virtual keyboard overlay ---

func (m *Menu) openOSK(req oskRequest) {
	m.osk = &oskPrompt{}
	m.osk.open(req)
	m.setStatus(req.status)
}

func (m *Menu) updateOSK(pressed uint32) Signal {
	switch m.osk.update(pressed) {
	case oskCancel:
		m.osk = nil
	case oskSubmit:
		m.submitOSK()
	}
	return signalNone
}

func (m *Menu) submitOSK() {
	req := m.osk.req
	text := m.osk.text()
	if text == "" {
		if req.initial == "" {
			m.setStatus("Value cannot be empty")
			return
		}
		// OK without edits keeps the prefilled value.
		text = req.initial
	}
	m.osk = nil
	if req.submit != nil {
		req.submit(text)
	}
}

func (m *Menu) drawOSK(screen *ebiten.Image) {
	m.osk.drawPage(screen, theme.menuScrim)
}

// --- Shared shell ---

// Draw renders the full-screen menu: the dimmed frame, the current page and contextual key hints. The caller draws the underlying launcher or paused game first.
func (m *Menu) Draw(screen *ebiten.Image) {
	if !m.open {
		return
	}

	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()

	if m.updOverlay == updConfirm {
		// Blocking confirmation: its own centered Dialog, no card behind. A
		// transient status (e.g. the install failure) renders in the hints'
		// place, mirroring the other pages.
		msg := "A new testing release is available."
		if info := m.upd.Pending(); info != nil {
			msg = fmt.Sprintf("Testing build ready for %s (%.1f MB)", info.Board, float64(info.AssetSize)/(1024*1024))
		}
		m.updDlg.body = msg
		m.updDlg.Draw(screen)
		if st := m.getStatus(); st != "" {
			drawMenuStatus(screen, h, st)
		}
		return
	}

	if m.updOverlay == updProgress {
		// Install in flight: a dedicated screen, input locked.
		m.drawUpdateProgress(screen, w, h)
		return
	}

	if m.osk != nil {
		// The keyboard covers the screen like a page; the page underneath
		// is untouched and resumes when the prompt closes.
		m.drawOSK(screen)
	} else {
		m.drawPage(screen, w, h)

		if m.page == menuPageMain && m.ssConfirmSlot >= 0 {
			m.ssConfirm.Draw(screen)
		}
		if m.trayOpen {
			m.drawDiscTray(screen)
		}
	}

	// Contextual key hints along the bottom; a transient status message takes
	// their place while set.
	if st := m.getStatus(); st != "" {
		drawMenuStatus(screen, h, st)
	} else {
		drawKeyHints(screen, 24, h-52, m.footerHints(), true)
	}
}

// drawMenuStatus paints a transient status message along the menu's bottom
// edge, in the slot the key hints would otherwise occupy.
func drawMenuStatus(screen *ebiten.Image, h int, st string) {
	DrawText(screen, st, 24, float64(h-48), TextOptions{Size: textSmall, Color: theme.menuText})
}

// cardTitle is the heading drawn at the top-left of the menu.
func (m *Menu) cardTitle() string {
	if m.updOverlay == updProgress {
		return "Updating system"
	}
	return m.cur().title
}

// footerHints returns the contextual key hints for the current context.
func (m *Menu) footerHints() []barItem {
	if m.ssConfirmSlot >= 0 {
		return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Cancel"}}
	}
	if m.gs.saveAsk {
		return []barItem{{Badge: "A", Text: "Save"}, {Badge: "B", Text: "Back"}, {Badge: "X", Text: "Discard"}}
	}
	if m.osk != nil {
		return []barItem{{Badge: "A", Text: "Type"}, {Badge: "B", Text: "Cancel"}}
	}
	if m.trayOpen {
		return []barItem{{Badge: "A", Text: "Insert"}, {Badge: "B", Text: "Back"}}
	}
	switch m.page {
	case menuPageGameSettings:
		return []barItem{{Badge: "X", Text: "Default"}, {Badge: "B", Text: "Back"}}
	case menuPageEffects:
		return []barItem{{Badge: "B", Text: "Back"}}
	case menuPageScreenScraper:
		return []barItem{{Badge: "A", Text: "Edit"}, {Badge: "B", Text: "Back"}}
	case menuPageWiFi:
		return []barItem{{Badge: "A", Text: "Select"}, {Badge: "X", Text: "Forget"}, {Badge: "B", Text: "Back"}}
	case menuPageBT:
		return []barItem{{Badge: "A", Text: "Select"}, {Badge: "X", Text: "Unpair"}, {Badge: "B", Text: "Back"}}
	case menuPageInterface:
		return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Back"}}
	case menuPageKeyTest:
		return []barItem{{Badge: "START+SELECT", Text: "Quit"}}
	case menuPageOptions:
		return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Back"}}
	}
	// Main page: the save-state entries advertise their slot controls.
	if m.inGame {
		if h := m.cur().FocusedHints(); h != nil {
			return h
		}
		return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Resume"}}
	}
	return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Back"}}
}

// menuMarginX is the left inset of the full-screen heading and rows.
const menuMarginX = 28

// menuTrayReserve is the right-edge room kept clear of the heading for the
// status tray (clock, battery, Bluetooth, Wi-Fi), so long titles ellipsize
// instead of running underneath it.
const menuTrayReserve = 190

// drawPage paints the page on screen: its shell, its rows through the one
// render path, and whatever the page adds around them.
func (m *Menu) drawPage(screen *ebiten.Image, w, h int) {
	content := m.drawScreen(screen, w, h)
	page := m.cur()

	if l := m.optionPage(); l != nil {
		m.syncOptionHelp(page, l)
	}

	items, empty := m.pageItems()
	page.empty = empty
	page.extra = m.pageExtra()
	page.footer = m.pageFooter()
	page.vfooter = 0
	if page.footer.Text != "" {
		page.vfooter = 40
	}
	page.SetItems(items)
	page.Draw(screen, content)

	if l := m.optionPage(); l != nil && l.saveAsk {
		l.save.Draw(screen)
	}

	if m.inGame {
		if it := page.Selected(); it.preview != nil {
			it.preview(screen, content)
		}
	}
}

// pageFooter returns the note a page keeps in the band under its rows.
func (m *Menu) pageFooter() TextBlock {
	if m.page == menuPageScreenScraper {
		return TextBlock{Text: "Game art is scraped automatically while online."}
	}
	return TextBlock{}
}

// pageExtra returns the page-specific chrome the list paints under its rows.
func (m *Menu) pageExtra() func(dst *ebiten.Image, r image.Rectangle) {
	if m.page == menuPageKeyTest {
		return m.keyTestExtra
	}
	return nil
}

// pageItems returns the rows and the empty-state line for the page on screen.
func (m *Menu) pageItems() ([]MenuItem, string) {
	switch m.page {
	case menuPageMain:
		return m.mainItems(), ""
	case menuPageOptions:
		return m.optionsItems(), ""
	case menuPageWiFi:
		if m.wifi == nil {
			return nil, "Wi-Fi unavailable"
		}
		return m.wifiItems(m.wifi.State()), ""
	case menuPageBT:
		if m.bt == nil {
			return nil, "Bluetooth unavailable"
		}
		return m.btItems(m.bt.State()), ""
	case menuPageInterface:
		return m.interfaceItems(), ""
	case menuPageScreenScraper:
		if m.settings == nil {
			return nil, "ScreenScraper unavailable"
		}
		return m.screenScraperItems(), ""
	case menuPageGameSettings:
		return nil, "No core options"
	case menuPageEffects:
		return nil, "No effects available"
	}
	return nil, ""
}

// drawScreen paints the full-screen menu shell over the frozen frame — the backdrop scrim and the page heading — and returns the content column pages render into. There is no panel: entries sit directly on the dimmed frame.
func (m *Menu) drawScreen(screen *ebiten.Image, w, h int) image.Rectangle {
	screen.Fill(theme.menuScrim)
	const titleSize, titleWeight = textTitle + 6, weightBold
	title := ellipsizeText(m.cardTitle(), float64(w-menuMarginX-menuTrayReserve), titleSize, titleWeight)
	DrawText(screen, title, float64(menuMarginX), 20,
		TextOptions{Size: titleSize, Weight: titleWeight, Color: theme.menuText})
	return image.Rect(menuMarginX, 64, w-menuMarginX, h-64)
}

// pollList feeds items through the current page's list and returns the page,
// the event and whether the cursor moved. Pages rebuild their rows every poll,
// so SetItems runs before Update.
func (m *Menu) pollList(pressed uint32, items []MenuItem) (*MenuList, listEventKind, bool) {
	page := m.cur()
	page.SetItems(items)
	ev, moved := page.Update(pressed)
	return page, ev, moved
}

// pagePoll backs out to the parent page on B and polls the current page's
// rebuilt rows, playing the nav sound on cursor moves. It returns the page,
// the list event and whether the cursor moved; pages dispatch on ev.
func (m *Menu) pagePoll(pressed uint32, items []MenuItem) (*MenuList, listEventKind, bool) {
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		m.backToParent()
		return m.cur(), listNone, false
	}
	page, ev, moved := m.pollList(pressed, items)
	if moved {
		m.sfx.PlayNav()
	}
	return page, ev, moved
}

// optionPage returns the game.CoreOption page's state, or nil on pages that are not
// one. The Emulation and Effects pages share every mechanic, so no caller
// switches on which of the two is up.
func (m *Menu) optionPage() *optionList {
	switch m.page {
	case menuPageGameSettings:
		return &m.gs
	case menuPageEffects:
		return &m.fx
	}
	return nil
}

// syncOptionHelp reserves the help band under a game.CoreOption page and points it
// at the focused option's description. Long descriptions scroll a line at a
// time so they can be read without leaving the page, and the clock restarts
// whenever the reader moves to another option.
func (m *Menu) syncOptionHelp(page *MenuList, l *optionList) {
	page.vfooter = 46
	desc := ""
	if cur := page.Cursor(); cur >= 0 && cur < len(l.items) {
		desc = l.items[cur].Description
	}
	if desc == "" {
		page.vfooter = 0
		return
	}
	if desc != page.footer.Text {
		l.shownAt = time.Now()
	}
	page.footer = TextBlock{Text: desc, AutoScroll: true, Since: l.shownAt}
}

// nextOptionValue returns the choice ◀/▶/A steps opt to; ok is false when the
// input does not cycle or the value is unchanged.
func nextOptionValue(opt game.CoreOption, pressed uint32) (string, bool) {
	dir := 0
	switch {
	case pressed&(1<<platform.DeviceIDJoypadLeft) != 0:
		dir = -1
	case pressed&(1<<platform.DeviceIDJoypadRight) != 0, pressed&(1<<platform.DeviceIDJoypadA) != 0:
		dir = 1
	}
	if dir == 0 || len(opt.Choices) <= 1 {
		return "", false
	}
	next := cycleChoice(opt.Choices, opt.Value, dir)
	return next, next != opt.Value
}

// cycleChoice returns the choice after (dir 1) or before (dir -1) the current value, wrapping around. A value the core did not declare maps to the first choice (dir 1) or the last one (dir -1).
func cycleChoice(choices []game.CoreOptionChoice, cur string, dir int) string {
	if len(choices) == 0 {
		return cur
	}
	curIdx := -1
	for i, c := range choices {
		if c.Value == cur {
			curIdx = i
			break
		}
	}
	if curIdx < 0 {
		if dir < 0 {
			return choices[len(choices)-1].Value
		}
		return choices[0].Value
	}
	return choices[(curIdx+dir+len(choices))%len(choices)].Value
}

// choiceLabel returns the display label of the active value, falling back to the raw value when the core did not declare it as a choice.
func choiceLabel(opt game.CoreOption, value string) string {
	for _, c := range opt.Choices {
		if c.Value == value {
			if c.Label != "" {
				return c.Label
			}
			return c.Value
		}
	}
	return value
}
