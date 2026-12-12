package main

import (
	"errors"
	"fmt"
	"image"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
)

// The menu is a page table over three types:
//
//	MenuItem    one row — what it shows, and optionally what it does
//	MenuPage    one screen — a heading plus the list that owns its cursor
//	MenuAction  what activating a row starts when it is not a page change
//
// Menu.pages holds one page per menuPage value, so every page owns its rows,
// cursor, layout and scroll. Menu.page is the page on screen and Menu.parents
// is the trail B unwinds through. Modal states — the on-screen keyboard, the
// disc tray, the OTA flow, save confirmations — are overlays drawn above the
// page, which never changes while one is open.

// MenuResult reports a menu transition that leaves the overlay: the app
// resumes the game, quits it, or powers off.
type MenuResult int

const (
	MenuResultNone MenuResult = iota
	MenuResultClose
	MenuResultQuitGame
	MenuResultPoweroff
	// MenuResultDiscSwapped closes the menu after a tray change so the app
	// can show the swap notice over the resumed game.
	MenuResultDiscSwapped
)

// menuPage identifies a genuine menu page: a full-screen list the user
// navigates into and back out of. Modal states are overlays, not pages.
type menuPage int

const (
	menuPageMain menuPage = iota
	menuPageOptions
	menuPageWiFi
	menuPageBT
	menuPageGameSettings
	menuPageEffects
	menuPageAccounts
	menuPageInterface
	menuPageKeyTest
	menuPageCount
)

// MenuAction is what activating a row starts when it does not open another
// page: close the menu, save a state, step the volume, flip a switch. Pages
// put the action on the row they build, so their update reads the user's
// intent instead of matching row positions.
type MenuAction int

const (
	menuActionNone         MenuAction = iota
	menuActionClose                   // leave the menu and resume what is underneath
	menuActionQuitGame                // close the running game
	menuActionPowerOff                // shut the device down
	menuActionSaveState               // write the previewed savestate slot
	menuActionLoadState               // restore the previewed savestate slot
	menuActionVolume                  // step the system volume
	menuActionSwitchDisc              // open the disc tray picker
	menuActionCheckUpdate             // start the OTA check
	menuActionCycleTheme              // switch to the next Interface palette
	menuActionToggleSounds            // flip Interface Sounds on or off
)

// menuItemID names a row on pages that dispatch by identity rather than row
// position: the main page's destinations, the Interface page's Key Tester and
// the account fields.
type menuItemID int

const (
	menuItemNone menuItemID = iota
	menuItemOptions
	menuItemGameSettings
	menuItemEffects
	menuItemWiFi
	menuItemBluetooth
	menuItemAccounts
	menuItemInterface
	menuItemKeyTest
	menuItemLogin
	menuItemPassword
)

// MenuItem is one row of a menu page. Rendering comes entirely from the
// display fields through drawRow; id names the row where a page dispatches by
// identity, and action marks rows that start something instead of opening
// another page. There are no per-row callbacks: the page maps the list event
// plus the focused row to domain work.
type MenuItem struct {
	id     menuItemID
	action MenuAction

	label       string
	icon        IconName   // leading glyph before the label
	value       string     // right-aligned secondary text
	valueIcons  []IconName // glyphs between value and the right edge, keyed first
	chevron     bool       // value › — the row leads somewhere
	checked     *bool      // radio state drawn before the label
	destructive bool       // accent label (Quit, Power Off)
}

// MenuPage is one full-screen page: its heading plus the row list that owns
// the page's items, cursor, layout and scroll. A page keeps its cursor while
// another page is on screen, so coming back restores the user's position.
type MenuPage struct {
	Title string
	uiList
}

// newPages lays out one page per menuPage, in enum order, each with its
// heading and the list presentation it uses for every frame it is on screen.
func newPages() []MenuPage {
	pages := make([]MenuPage, menuPageCount)
	pages[menuPageMain] = MenuPage{Title: "System Menu", layout: listPill}
	pages[menuPageOptions] = MenuPage{Title: "Options", layout: listPill}
	pages[menuPageWiFi] = MenuPage{Title: "Wi-Fi", layout: listRow, fixed: 1}
	pages[menuPageBT] = MenuPage{Title: "Bluetooth", layout: listRow, fixed: 1}
	pages[menuPageGameSettings] = MenuPage{Title: "Emulation", layout: listRow}
	pages[menuPageEffects] = MenuPage{Title: "Effects", layout: listRow}
	pages[menuPageAccounts] = MenuPage{Title: "Scraper account", layout: listRow}
	pages[menuPageInterface] = MenuPage{Title: "Interface", layout: listRow}
	pages[menuPageKeyTest] = MenuPage{Title: "Key Tester", layout: listRow}
	return pages
}

// updOverlay is the OTA flow's modal state above the current page.
type updOverlay uint8

const (
	updNone     updOverlay = iota
	updConfirm             // install confirmation dialog
	updProgress            // install in flight, input locked
)

// Menu is the single context-aware overlay for both system and in-game
// settings: a floating card over the dimmed launcher or paused game frame.
type Menu struct {
	audio *Audio
	input *InputService
	wifi  WiFiBackend
	bt    BluetoothBackend

	// onRestart restarts the device through the launcher's clean path (shutdown
	// splash, card released, init unmounts it). Nil falls back to a plain reboot.
	onRestart func()

	// coreOpts exposes the running core's options; a no-op backend while no game runs.
	coreOpts CoreOptionsBackend

	// effects exposes the running session's video effects; nil when no game runs.
	effects *Effects

	// savestates exposes the running game's savestate slots; a no-op backend while no game runs.
	savestates SavestatesBackend

	// Savestates strip snapshot, refreshed on open and after each edit
	ssSlots []SavestateSlot
	ssImgs  map[int]*ebiten.Image
	ssSlot  int // strip slot cursor

	// ssCompact latches a deleted slot: the stack renumbers its survivors only
	// when the user leaves the menu, so the hole stays visible while deleting.
	ssCompact bool

	// Overwrite-save confirmation: the slot awaiting consent, the dialog
	// cursor, and whether accepting/cancelling resumes the paused game (the
	// prompt was raised by a gameplay shortcut rather than the strip).
	ssConfirmSlot   int
	ssConfirmCursor int
	ssConfirmResume bool
	ssConfirmLoad   bool // the prompt restores a state instead of overwriting one

	// accounts powers the Online accounts page; nil until bound.
	settings *SettingsStore
	scraper  *Scraper
	sfx      *SoundEffects

	open      bool
	inGame    bool
	page      menuPage   // the page on screen
	pages     []MenuPage // one per menuPage: heading, rows, cursor, layout, scroll
	parents   []menuPage // pages B unwinds through; empty at the top level
	updCursor int        // update-confirm dialog cursor (a dialog, not a list)

	// wifiScan paces the Wi-Fi page's background scans (policy in link.go).
	wifiScan WiFiScanPolicy

	// Async status state
	mu     sync.Mutex
	status string
	busy   bool

	// upd owns the interactive OTA flow; the update pages render it.
	upd *Updater

	// dispatch hands results from background workers to the Update goroutine,
	// the only writer of navigation state (page, cursor, OSK request).
	dispatch chan func()

	// Virtual keyboard overlay: widget state lives in ui.go, the request is
	// menu flow. A nil request means the keyboard is closed; the page
	// underneath never changes while it is open.
	oskReq *oskRequest
	kb     osk

	// Disc tray picker: a modal dialog over the main page. tray is its own
	// list so its cursor never aliases the page list's.
	trayOpen bool
	tray     uiList

	// OTA flow overlay: confirmation dialog, then a locked progress screen.
	updOverlay updOverlay

	// Game settings page snapshot and its unsaved edits
	gsItems      []CoreOption
	gsShownAt    time.Time         // when the focused option's help text appeared
	gsDraft      map[string]string // staged option changes, key → value
	gsSavePrompt bool              // the save-scope dialog is up
	gsSaveCursor int               // 0 = this game, 1 = always

	// Effects page snapshot, refreshed on entry and after each edit
	fxItems   []CoreOption
	fxShownAt time.Time

	// discs exposes the running core's disc tray; a no-op backend while no game runs.
	discs DiscsBackend

	// discSwapped is the zero-based tray index inserted by the last swap.
	discSwapped int
}

// CoreOptionsBackend exposes the running core's options to the menu. It is
// implemented by GameSession; while no game runs the menu binds nopCoreOptions.
// The page edits
// a local draft; ApplyOptions is the only call that reaches the core, so
// abandoning an edit never changes the running game.
type CoreOptionsBackend interface {
	Options() []CoreOption
	ApplyOptions(values map[string]string, scope CoreOptionScope) error
}

// SetCoreOptions binds the running core's options backend; nil restores the no-op backend.
func (m *Menu) SetCoreOptions(b CoreOptionsBackend) {
	if b == nil {
		b = nopCoreOptions{}
	}
	m.coreOpts = b
}

// SetEffects binds (or clears) the running session's video effects.
func (m *Menu) SetEffects(e *Effects) {
	m.effects = e
}

// SavestatesBackend exposes the running game's savestate slots to the menu. It
// is implemented by GameSession; while no game runs the menu binds nopSavestates.
type SavestatesBackend interface {
	SaveStateSlot(slot int) error
	ActiveStateSlot() int
	Slots() []SavestateSlot
	LoadState(slot int) error
	DeleteState(slot int) error
	// CompactSlots renumbers the existing slots to fill the gaps left by
	// deleted states, like a stack.
	CompactSlots() error
	Thumbnail(slot int) (image.Image, bool)
}

// SetSavestates binds the running game's savestate backend; nil restores the no-op backend.
func (m *Menu) SetSavestates(b SavestatesBackend) {
	if b == nil {
		b = nopSavestates{}
	}
	m.savestates = b
}

// DiscsBackend exposes a running multi-disc game's tray to the menu. It is
// implemented by GameSession; while no game runs the menu binds nopDiscs.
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

func (nopCoreOptions) Options() []CoreOption { return nil }

func (nopCoreOptions) ApplyOptions(map[string]string, CoreOptionScope) error { return nil }

// nopSavestates reports no slots and fails every write, keeping the Save and
// Load rows inert while no game runs.
type nopSavestates struct{}

func (nopSavestates) SaveStateSlot(int) error           { return errNoGameBackend }
func (nopSavestates) ActiveStateSlot() int              { return 0 }
func (nopSavestates) Slots() []SavestateSlot            { return nil }
func (nopSavestates) LoadState(int) error               { return errNoGameBackend }
func (nopSavestates) DeleteState(int) error             { return errNoGameBackend }
func (nopSavestates) CompactSlots() error               { return nil }
func (nopSavestates) Thumbnail(int) (image.Image, bool) { return nil, false }

// nopDiscs reports an empty tray, so the Switch Disc entry never appears.
type nopDiscs struct{}

func (nopDiscs) DiskCount() int     { return 0 }
func (nopDiscs) CurrentDisk() int   { return 0 }
func (nopDiscs) SwapDisk(int) error { return errNoGameBackend }

// BindAccounts connects the Online accounts page to persistent settings and the background art scraper. Optional; the page is inert until bound.
func (m *Menu) BindAccounts(settings *SettingsStore, scraper *Scraper) {
	m.settings = settings
	m.scraper = scraper
}

// SetSounds binds optional UI haptic sound effects to menu navigation.
func (m *Menu) SetSounds(sfx *SoundEffects) {
	m.sfx = sfx
}

// controllersConnected reports whether an external controller is attached.
func (m *Menu) controllersConnected() bool {
	return m.input != nil && len(m.input.ExternalControllers()) > 0
}

// NewMenu constructs the unified menu controller.
func NewMenu(audio *Audio, input *InputService, wifi WiFiBackend, bt BluetoothBackend) *Menu {
	m := &Menu{
		audio:      audio,
		input:      input,
		wifi:       wifi,
		bt:         bt,
		coreOpts:   nopCoreOptions{},
		savestates: nopSavestates{},
		discs:      nopDiscs{},
		pages:      newPages(),
		dispatch:   make(chan func(), 16),
	}
	m.upd = NewUpdater(m.onMain, m.setStatus, m.setBusy)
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
		title = "System Menu"
	}
	m.pages[menuPageMain].Title = title
	m.page = menuPageMain
	m.parents = m.parents[:0]
	// A fresh menu starts every page at the top; within a session the pages
	// keep their cursors so Back returns to where the user was.
	for i := range m.pages {
		m.pages[i].Reset()
	}
	m.oskReq = nil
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
	m.gsDraft = nil
	m.gsSavePrompt = false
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
func (m *Menu) cur() *MenuPage {
	return &m.pages[m.page]
}

// enterPage pushes the current page for B to unwind to. The target page keeps
// its own cursor, so it reopens where the user left it.
func (m *Menu) enterPage(p menuPage) {
	m.parents = append(m.parents, m.page)
	m.page = p
	m.setStatus("")
}

// backToParent pops to the page that opened the current one (the main page at the top level).
func (m *Menu) backToParent() {
	m.sfx.PlayBack()
	if n := len(m.parents); n > 0 {
		m.page = m.parents[n-1]
		m.parents = m.parents[:n-1]
	} else {
		m.page = menuPageMain
	}
	m.setStatus("")
}

func (m *Menu) currentMask() uint32 {
	if m.input == nil {
		return 0
	}
	return m.input.RawState()
}

// persistWiFiEnabled saves the power-toggle intent; the backend applies it.
func (m *Menu) persistWiFiEnabled(on bool) {
	if m.settings == nil {
		return
	}
	_ = m.settings.Update(func(s *Settings) { s.WiFiEnabled = new(on) })
}

// persistBluetoothEnabled saves the power-toggle intent; the backend applies it.
func (m *Menu) persistBluetoothEnabled(on bool) {
	if m.settings == nil {
		return
	}
	_ = m.settings.Update(func(s *Settings) { s.BluetoothEnabled = new(on) })
}

// onMain schedules fn to run on the next Update. Background workers report results this way instead of mutating navigation state that Update and Draw read on the main goroutine.
func (m *Menu) onMain(fn func()) {
	m.dispatch <- fn
}

// runDispatched applies the results posted by background workers.
func (m *Menu) runDispatched() {
	for {
		select {
		case fn := <-m.dispatch:
			fn()
		default:
			return
		}
	}
}

// Update advances menu navigation, background scanning, and async actions.
// pressed is this frame's edge-detected buttons from the app's input arbiter.
func (m *Menu) Update(pressed uint32) MenuResult {
	m.runDispatched()
	if !m.open {
		return MenuResultNone
	}

	if m.page == menuPageWiFi {
		m.wifiScan.Tick(m.wifi)
	}

	// Modal overlays own input before the page underneath.
	switch m.updOverlay {
	case updConfirm:
		return m.updateConfirm(pressed)
	case updProgress:
		return MenuResultNone // install in flight: input locked until reboot
	}
	if m.oskReq != nil {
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
	case menuPageAccounts:
		return m.updateAccounts(pressed)
	case menuPageInterface:
		return m.updateInterface(pressed)
	case menuPageKeyTest:
		return m.updateKeyTest(pressed)
	}
	return MenuResultNone
}

// --- Main page ---

// volumeItem builds the context-aware volume row on the 0-10 scale.
func (m *Menu) volumeItem() MenuItem {
	level := 0
	if m.audio != nil {
		level = m.audio.VolumeLevel()
	}
	return MenuItem{action: menuActionVolume, label: "Sound Volume", value: strconv.Itoa(level)}
}

// changeVolume steps the menu volume; the audio domain shows the volume pill.
func (m *Menu) changeVolume(dir int) {
	if m.audio == nil {
		return
	}
	level := max(0, min(10, m.audio.VolumeLevel()+dir))
	if level == m.audio.VolumeLevel() {
		return
	}
	m.audio.SetVolumeLevel(level)
	m.sfx.PlayNav()
}

// openPage follows a row's id to the page it opens, keeping the guards that
// stop a page opening without its backend. Navigation never leaves the menu.
func (m *Menu) openPage(id menuItemID) MenuResult {
	m.sfx.PlayEnter()
	switch id {
	case menuItemOptions:
		m.enterPage(menuPageOptions)
	case menuItemGameSettings:
		m.enterGameSettings()
	case menuItemEffects:
		m.enterEffects()
	case menuItemWiFi:
		m.enterWiFi()
	case menuItemBluetooth:
		m.enterBT()
	case menuItemAccounts:
		m.enterAccounts()
	case menuItemInterface:
		m.enterPage(menuPageInterface)
	}
	return MenuResultNone
}

// mainItems builds the main page rows for the current context. In-game the
// list follows MinUI and Allium (Continue, Save, Load, Options, ... Quit); the
// launcher keeps its flat list of system pages.
func (m *Menu) mainItems() []MenuItem {
	if m.inGame {
		items := []MenuItem{
			{action: menuActionClose, label: "Continue"},
			{action: menuActionSaveState, label: "Save"},
			{action: menuActionLoadState, label: "Load"},
		}
		if m.controllersConnected() {
			items = append(items, m.volumeItem())
		}
		items = append(items, MenuItem{id: menuItemOptions, label: "Options"})
		// Multi-disc games get a tray entry before Quit; single-disc cores
		// never show it.
		if n := m.diskCount(); n > 1 {
			items = append(items, MenuItem{action: menuActionSwitchDisc, label: "Switch Disc", value: fmt.Sprintf("%d/%d", m.currentDisk(n)+1, n)})
		}
		return append(items, MenuItem{action: menuActionQuitGame, label: "Quit", destructive: true})
	}

	items := []MenuItem{
		{id: menuItemWiFi, label: "Wi-Fi", value: m.wifiValue()},
		{id: menuItemBluetooth, label: "Bluetooth", value: m.bluetoothValue()},
		{id: menuItemInterface, label: "Interface"},
		{action: menuActionCheckUpdate, label: "Check for updates"},
		{action: menuActionPowerOff, label: "Power Off", destructive: true},
	}
	if m.controllersConnected() {
		// Keep the controller-only entry next to the other system settings,
		// ahead of the terminal actions.
		items = append(items[:len(items)-1], append([]MenuItem{m.volumeItem()}, items[len(items)-1:]...)...)
	}
	return items
}

func (m *Menu) updateMain(pressed uint32) MenuResult {
	if m.isBusy() {
		return MenuResultNone
	}
	if m.ssConfirmSlot >= 0 {
		return m.updateSaveConfirm(pressed)
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.sfx.PlayBack()
		m.Close()
		return MenuResultClose
	}

	page, ev, moved := m.pollList(pressed, m.mainItems())
	if moved {
		m.sfx.PlayNav()
		m.focusSlot(page.focused())
	}

	it := page.focused()
	switch {
	case ev == listLeft || ev == listRight:
		dir := 1
		if ev == listLeft {
			dir = -1
		}
		switch it.action {
		case menuActionVolume:
			m.changeVolume(dir)
		case menuActionSaveState, menuActionLoadState:
			m.stepSlot(pressed, it.action == menuActionSaveState)
		}
	case pressed&(1<<DeviceIDJoypadX|1<<DeviceIDJoypadY) != 0 &&
		(it.action == menuActionSaveState || it.action == menuActionLoadState):
		// Some handhelds label the north/west face button differently;
		// accept either so the footer's Delete key always works.
		m.deleteState(m.ssSlot)
	case ev == listConfirm:
		if it.id != menuItemNone {
			return m.openPage(it.id)
		}
		switch it.action {
		case menuActionClose:
			m.sfx.PlayBack()
			m.Close()
			return MenuResultClose
		case menuActionSaveState:
			m.saveSlot(m.ssSlot)
		case menuActionLoadState:
			return m.loadSlot(m.ssSlot)
		case menuActionSwitchDisc:
			m.sfx.PlayEnter()
			m.enterDisks()
		case menuActionVolume:
			m.changeVolume(1)
		case menuActionCheckUpdate:
			m.sfx.PlayEnter()
			m.startUpdateCheck()
		case menuActionQuitGame:
			m.sfx.PlayBack()
			m.Close()
			return MenuResultQuitGame
		case menuActionPowerOff:
			m.sfx.PlayBack()
			m.Close()
			return MenuResultPoweroff
		}
	}
	return MenuResultNone
}

func (m *Menu) drawMain(screen *ebiten.Image, w, h int) {
	content := m.drawScreen(screen, w, h)
	page := m.cur()
	page.SetItems(m.mainItems())
	page.Draw(screen, content)

	// Save and Load carry the slot preview; every other entry leaves the right
	// side of the screen to the game frame.
	if !m.inGame {
		return
	}
	switch page.focused().action {
	case menuActionSaveState:
		m.drawSlotPreview(screen, content, true)
	case menuActionLoadState:
		m.drawSlotPreview(screen, content, false)
	}
}

// --- Save states ---
// The Save and Load rows act on a previewed slot: left/right steps it, A
// writes or restores it, X deletes it. Overwrites and restores ask first.

// slotCount is the number of preview positions for Save or Load. Save always offers one extra empty slot at the end; Load lists only existing slots.
func (m *Menu) slotCount(save bool) int {
	n := len(m.ssSlots)
	if save {
		n++
	}
	return n
}

// focusSlot seeds the slot preview when Save or Load takes focus: Save opens on the shortcut's target slot, Load on the newest state.
func (m *Menu) focusSlot(it MenuItem) {
	switch it.action {
	case menuActionSaveState:
		m.ssSlot = min(m.savestates.ActiveStateSlot(), m.slotCount(true)-1)
	case menuActionLoadState:
		if newest := newestSavestate(m.ssSlots); newest != nil {
			m.ssSlot = newest.Slot
		} else {
			m.ssSlot = 0
		}
	}
}

// stepSlot moves the Save/Load preview by one slot, wrapping over the used slots (plus the spare Save slot).
func (m *Menu) stepSlot(pressed uint32, save bool) {
	count := m.slotCount(save)
	if count == 0 {
		return
	}
	dir := 1
	if pressed&(1<<DeviceIDJoypadLeft) != 0 {
		dir = -1
	}
	m.ssSlot = (m.ssSlot + dir + count) % count
	m.sfx.PlayNav()
}

// saveSlot writes into the previewed slot, asking before overwriting.
func (m *Menu) saveSlot(slot int) {
	if slot >= 0 && slot < len(m.ssSlots) && m.ssSlots[slot].Exists {
		m.requestOverwrite(slot, false)
		return
	}
	m.saveState(slot)
}

// loadSlot restores the previewed slot and resumes the game.
func (m *Menu) loadSlot(slot int) MenuResult {
	if len(m.ssSlots) == 0 {
		m.setStatus("No saves found")
		return MenuResultNone
	}
	if slot < 0 || slot >= len(m.ssSlots) || !m.ssSlots[slot].Exists {
		m.setStatus(fmt.Sprintf("Slot %d is empty", slot+1))
		return MenuResultNone
	}
	if err := m.savestates.LoadState(slot); err != nil {
		m.setStatus("Load failed: " + err.Error())
		return MenuResultNone
	}
	m.Close()
	return MenuResultClose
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

// requestConfirm raises the savestate confirmation dialog. load selects the load warning over the overwrite one; resumeAfter is set when the prompt came from a shortcut outside the menu.
func (m *Menu) requestConfirm(slot int, load, resumeAfter bool) {
	m.ssConfirmSlot = slot
	m.ssConfirmCursor = 0
	m.ssConfirmResume = resumeAfter
	m.ssConfirmLoad = load
	m.sfx.PlayNav()
}

// requestOverwrite raises the overwrite confirmation for an occupied slot.
func (m *Menu) requestOverwrite(slot int, resumeAfter bool) {
	m.requestConfirm(slot, false, resumeAfter)
}

// PromptOverwriteSave asks whether to overwrite an occupied slot, resuming the game once the prompt is answered. Used by the shortcut save action, where the menu is opened solely to host the confirmation.
func (m *Menu) PromptOverwriteSave(slot int) {
	m.requestOverwrite(slot, true)
}

// PromptLoadState asks whether to restore a slot, warning that the current progress is lost, and resumes the game once the prompt is answered. Used by the shortcut load action.
func (m *Menu) PromptLoadState(slot int) {
	m.requestConfirm(slot, true, true)
}

// updateSaveConfirm routes the overwrite dialog: A overwrites, B cancels.
func (m *Menu) updateSaveConfirm(pressed uint32) MenuResult {
	if pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
		m.ssConfirmCursor = 1 - m.ssConfirmCursor
		m.sfx.PlayNav()
	}

	confirmed := pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 && m.ssConfirmCursor == 0
	cancelled := pressed&(1<<DeviceIDJoypadB) != 0 ||
		(pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 && m.ssConfirmCursor == 1)
	if !confirmed && !cancelled {
		return MenuResultNone
	}

	slot := m.ssConfirmSlot
	load := m.ssConfirmLoad
	resume := m.ssConfirmResume
	m.ssConfirmSlot = -1
	m.ssConfirmLoad = false
	if confirmed {
		if load {
			if !m.restoreState(slot) {
				// Keep the menu up so the failure is readable; the game stays
				// paused until the player leaves.
				return MenuResultNone
			}
		} else {
			m.saveState(slot)
		}
	} else {
		m.sfx.PlayBack()
	}
	if resume {
		m.Close()
		return MenuResultClose
	}
	return MenuResultNone
}

// deleteState removes the given savestate slot and refreshes the strip. The preview falls back to the preceding slot (or the newest survivor), so it never lands on the hole the delete just left.
func (m *Menu) deleteState(slot int) {
	if slot < 0 || slot >= len(m.ssSlots) || !m.ssSlots[slot].Exists {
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
	m.ssSlot = previousStateSlot(m.ssSlots, slot)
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
	m.ssSlots = m.savestates.Slots()
	m.ssImgs = make(map[int]*ebiten.Image)
	if m.ssSlot > len(m.ssSlots) {
		m.ssSlot = len(m.ssSlots)
	}
}

// stateThumb decodes and caches the preview thumbnail of a slot, returning nil when the slot has none.
func (m *Menu) stateThumb(slot int) *ebiten.Image {
	if slot >= len(m.ssSlots) || !m.ssSlots[slot].HasThumbnail {
		return nil
	}
	if img, ok := m.ssImgs[slot]; ok {
		return img
	}
	var img *ebiten.Image
	if src, has := m.savestates.Thumbnail(slot); has {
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

	if m.ssSlot < 0 || (!save && len(m.ssSlots) == 0) {
		drawThumbnail(screen, r, ThumbnailOptions{Emblem: true, Title: "No saves found", Focused: true})
		return
	}
	if m.ssSlot >= m.slotCount(save) {
		return
	}

	var info SavestateSlot
	if m.ssSlot < len(m.ssSlots) {
		info = m.ssSlots[m.ssSlot]
	}
	caption := fmt.Sprintf("Slot %d · Empty", m.ssSlot+1)
	if info.Exists {
		caption = fmt.Sprintf("Slot %d · %s ago", m.ssSlot+1, describeAge(time.Since(info.ModTime)))
	}
	if img := m.stateThumb(m.ssSlot); img != nil {
		drawThumbnail(screen, r, ThumbnailOptions{
			Image:   img,
			Badge:   caption,
			Scrim:   true,
			Focused: true,
			Filter:  ebiten.FilterNearest,
		})
	} else {
		drawThumbnail(screen, r, ThumbnailOptions{Emblem: true, Title: caption, Focused: true})
	}
	drawPageDots(screen, (r.Min.X+r.Max.X)/2, r.Max.Y+12, m.slotCount(save), m.ssSlot, true)
}

// drawSaveConfirm confirms overwriting an occupied slot or loading a state.
func (m *Menu) drawSaveConfirm(screen *ebiten.Image) {
	d := dialog{
		Title:    "Overwrite Save?",
		Body:     fmt.Sprintf("Slot %d already has a save state.", m.ssConfirmSlot+1),
		Actions:  []string{"Overwrite", "Cancel"},
		Selected: m.ssConfirmCursor,
	}
	if m.ssConfirmLoad {
		d = dialog{
			Title:    "Load Save State?",
			Body:     fmt.Sprintf("Slot %d will replace the current game.\nProgress since it was saved will be lost.", m.ssConfirmSlot+1),
			Actions:  []string{"Load", "Cancel"},
			Selected: m.ssConfirmCursor,
		}
	}
	d.draw(screen)
}

// --- Options page ---

// optionsItems is the in-game Options page: the system toggles plus the two
// settings pages the pause menu offers.
func (m *Menu) optionsItems() []MenuItem {
	return []MenuItem{
		{id: menuItemWiFi, label: "Wi-Fi", value: m.wifiValue()},
		{id: menuItemBluetooth, label: "Bluetooth", value: m.bluetoothValue()},
		{id: menuItemGameSettings, label: "Emulation"},
		{id: menuItemEffects, label: "Effects"},
	}
}

// updateOptions routes the Options page to the service and settings pages.
func (m *Menu) updateOptions(pressed uint32) MenuResult {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuResultNone
	}
	page, ev, moved := m.pollList(pressed, m.optionsItems())
	if moved {
		m.sfx.PlayNav()
	}
	if ev != listConfirm {
		return MenuResultNone
	}
	return m.openPage(page.focused().id)
}

func (m *Menu) drawOptions(screen *ebiten.Image, w, h int) {
	m.drawListPage(screen, w, h, m.optionsItems(), "")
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
	useTheme(t.theme)
	if m.settings != nil {
		_ = m.settings.Update(func(s *Settings) { s.InterfaceTheme = t.name })
	}
}

func (m *Menu) toggleInterfaceSounds() {
	if m.settings == nil {
		return
	}
	next := !m.settings.Snapshot().SoundsEnabled()
	_ = m.settings.Update(func(s *Settings) {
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
		{action: menuActionCycleTheme, label: "Theme", value: m.themeName()},
		{action: menuActionToggleSounds, label: "Interface Sounds", value: soundsVal},
		{id: menuItemAccounts, label: "Scraper account", value: m.accountsValue()},
		{id: menuItemKeyTest, label: "Key Tester"},
	}
}

func (m *Menu) updateInterface(pressed uint32) MenuResult {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuResultNone
	}
	page, ev, moved := m.pollList(pressed, m.interfaceItems())
	if moved {
		m.sfx.PlayNav()
	}

	// Key Tester opens from this page but is launcher-only, so it carries an id
	// instead of an action and the row switch checks it first.
	it := page.focused()
	switch ev {
	case listLeft, listRight:
		dir := 1
		if ev == listLeft {
			dir = -1
		}
		switch it.action {
		case menuActionCycleTheme:
			m.cycleInterface(dir)
			m.sfx.PlayNav()
		case menuActionToggleSounds:
			m.toggleInterfaceSounds()
		}
	case listConfirm:
		switch {
		case it.id == menuItemKeyTest:
			m.enterKeyTest()
		case it.id == menuItemAccounts:
			m.enterAccounts()
		case it.action == menuActionCycleTheme:
			m.cycleInterface(1)
			m.sfx.PlayNav()
		case it.action == menuActionToggleSounds:
			m.toggleInterfaceSounds()
		}
	}
	return MenuResultNone
}

func (m *Menu) drawInterface(screen *ebiten.Image, w, h int) {
	m.drawListPage(screen, w, h, m.interfaceItems(), "")
}

// --- Scraper account page ---

func (m *Menu) enterAccounts() {
	if m.settings == nil {
		m.setStatus("Accounts unavailable")
		return
	}
	m.enterPage(menuPageAccounts)
}

// accountsValue summarizes the stored ScreenScraper account for the Interface page.
func (m *Menu) accountsValue() string {
	if m.settings == nil {
		return "N/A"
	}
	st := m.settings.Snapshot()
	if st.ScreenscraperUser != nil && *st.ScreenscraperUser != "" {
		return *st.ScreenscraperUser
	}
	return "Not set"
}

// accountsItems builds the Scraper account rows with masked secrets.
func (m *Menu) accountsItems() []MenuItem {
	st := m.settings.Snapshot()
	user := "Not set"
	if u := stringDeref(st.ScreenscraperUser); u != "" {
		user = u
	}
	pass := "Not set"
	if p := stringDeref(st.ScreenscraperPassword); p != "" {
		pass = strings.Repeat("*", min(len(p), 20))
	}
	return []MenuItem{
		{id: menuItemLogin, label: "ScreenScraper Login", value: user},
		{id: menuItemPassword, label: "ScreenScraper Password", value: pass},
	}
}

func (m *Menu) updateAccounts(pressed uint32) MenuResult {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuResultNone
	}
	page, ev, _ := m.pollList(pressed, m.accountsItems())
	if ev != listConfirm {
		return MenuResultNone
	}
	st := m.settings.Snapshot()
	switch page.focused().id {
	case menuItemLogin:
		m.openOSK(oskRequest{
			heading: "ScreenScraper Login",
			initial: stringDeref(st.ScreenscraperUser),
			submit:  m.saveScreenscraperUser,
		})
	case menuItemPassword:
		m.openOSK(oskRequest{
			heading: "ScreenScraper Password",
			initial: stringDeref(st.ScreenscraperPassword),
			masked:  true,
			submit:  m.saveScreenscraperPassword,
		})
	}
	return MenuResultNone
}

func (m *Menu) saveScreenscraperUser(v string) {
	if err := m.settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new(v)
	}); err != nil {
		m.setStatus("Save failed: " + err.Error())
		return
	}
	m.setStatus("Saved")
	if m.scraper != nil {
		m.scraper.Nudge()
	}
}

func (m *Menu) saveScreenscraperPassword(v string) {
	if err := m.settings.Update(func(s *Settings) {
		s.ScreenscraperPassword = new(v)
	}); err != nil {
		m.setStatus("Save failed: " + err.Error())
		return
	}
	m.setStatus("Saved")
	if m.scraper != nil {
		m.scraper.Nudge()
	}
}

// stringDeref dereferences an optional settings string for display.
func stringDeref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (m *Menu) drawAccounts(screen *ebiten.Image, w, h int) {
	content := m.drawScreen(screen, w, h)
	if m.settings == nil {
		drawText(screen, "Accounts unavailable", float64(content.Min.X), float64(vcenterY(content.Min.Y, content.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.menuTextMuted})
		return
	}
	page := m.cur()
	page.SetItems(m.accountsItems())
	page.Draw(screen, content)
	drawText(screen, "Game art is scraped automatically while online.", float64(content.Min.X), float64(content.Min.Y+2*46+6),
		TextOptions{Size: textSmall, Color: theme.menuTextMuted})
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

// wifiItems builds the Wi-Fi rows: the power toggle pinned on top, then one
// row per discovered network while powered.
func (m *Menu) wifiItems(st WiFiState) []MenuItem {
	toggleVal := "Off"
	if st.Powered {
		toggleVal = "On"
	}
	if st.Scanning {
		toggleVal = "On (Scanning...)"
	}
	items := []MenuItem{{label: "Wi-Fi", value: toggleVal}}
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
		items = append(items, MenuItem{label: n.SSID, value: right, valueIcons: icons})
	}
	return items
}

func (m *Menu) updateWiFi(pressed uint32) MenuResult {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuResultNone
	}
	if m.wifi == nil {
		return MenuResultNone
	}

	st := m.wifi.State()
	// Row 0 is the pinned power toggle; the networks follow it.
	page, ev, moved := m.pollList(pressed, m.wifiItems(st))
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
		return MenuResultNone
	}

	if ev == listAux && pressed&(1<<DeviceIDJoypadX) != 0 && st.Powered {
		net := st.Networks[cur-1]
		if net.Known || net.Connected {
			go func() { _ = m.wifi.ForgetNetwork(net.Path) }()
		}
		return MenuResultNone
	}

	if ev == listConfirm && st.Powered && st.ConnectingPath == "" {
		net := st.Networks[cur-1]
		if net.Connected {
			return MenuResultNone
		}
		if net.Known || net.Type == "open" {
			m.connectWiFi(net, "")
		} else {
			m.openOSK(m.wifiOSK(net, ""))
		}
	}
	return MenuResultNone
}

// wifiOSK builds the keyboard prompt for joining a Wi-Fi network.
func (m *Menu) wifiOSK(net WiFiNetwork, status string) oskRequest {
	return oskRequest{
		heading: "Password: " + net.SSID,
		masked:  true,
		status:  status,
		submit: func(pass string) {
			m.connectWiFi(net, pass)
		},
	}
}

func (m *Menu) connectWiFi(net WiFiNetwork, passphrase string) {
	m.setStatus("")
	go ConnectNetwork(m.wifi, net, passphrase, func() {
		m.onMain(func() {
			m.openOSK(m.wifiOSK(net, "Wrong passphrase"))
		})
	})
}

func (m *Menu) drawWiFi(screen *ebiten.Image, w, h int) {
	if m.wifi == nil {
		content := m.drawScreen(screen, w, h)
		drawText(screen, "Wi-Fi unavailable", float64(content.Min.X), float64(vcenterY(content.Min.Y, content.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.menuTextMuted})
		return
	}
	m.drawListPage(screen, w, h, m.wifiItems(m.wifi.State()), "")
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
func (m *Menu) btItems(st BluetoothState) []MenuItem {
	toggleVal := "Off"
	if st.Powered {
		toggleVal = "On"
		if st.Discovering {
			toggleVal = "On (Scanning...)"
		}
	}
	items := []MenuItem{{label: "Bluetooth", value: toggleVal}}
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
		items = append(items, MenuItem{label: d.Name, value: right})
	}
	return items
}

func (m *Menu) updateBT(pressed uint32) MenuResult {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		if m.bt != nil {
			m.bt.StopDiscoveryAsync()
		}
		m.backToParent()
		return MenuResultNone
	}
	if m.bt == nil {
		return MenuResultNone
	}

	st := m.bt.State()
	// Row 0 is the pinned power toggle; the devices follow it.
	page, ev, _ := m.pollList(pressed, m.btItems(st))
	cur := page.Cursor()

	if cur == 0 {
		if ev == listConfirm {
			target := !st.Powered
			m.persistBluetoothEnabled(target)
			m.bt.SetPoweredAsync(target)
		}
		return MenuResultNone
	}

	if ev == listAux && pressed&(1<<DeviceIDJoypadX) != 0 && st.Powered {
		dev := st.Devices[cur-1]
		go func() { _ = m.bt.Unpair(dev.Path) }()
		return MenuResultNone
	}

	if ev == listConfirm && st.Powered {
		dev := st.Devices[cur-1]
		if dev.Connecting {
			return MenuResultNone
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
	return MenuResultNone
}

func (m *Menu) drawBT(screen *ebiten.Image, w, h int) {
	if m.bt == nil {
		content := m.drawScreen(screen, w, h)
		drawText(screen, "Bluetooth unavailable", float64(content.Min.X), float64(vcenterY(content.Min.Y, content.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.menuTextMuted})
		return
	}
	m.drawListPage(screen, w, h, m.btItems(m.bt.State()), "")
}

// --- Emulation page ---
// The running core's options, edited as a draft that only reaches the core
// when the user saves it from the scope prompt.

// enterGameSettings snapshots the running core's options for the settings page.
func (m *Menu) enterGameSettings() {
	items := m.coreOpts.Options()
	if len(items) == 0 {
		m.setStatus("No core options")
		return
	}
	m.gsItems = items
	m.gsDraft = nil
	m.gsSavePrompt = false
	m.gsSaveCursor = 0
	m.enterPage(menuPageGameSettings)
	m.gsShownAt = time.Now()
}

// coreOptionItems converts core-option snapshots into list rows; a value that
// differs from the core default gets the " *" modified marker.
func coreOptionItems(items []CoreOption) []MenuItem {
	out := make([]MenuItem, len(items))
	for i, opt := range items {
		value := choiceLabel(opt, opt.Value)
		if opt.Value != opt.Default {
			value += " *"
		}
		out[i] = MenuItem{label: opt.Label, value: value}
	}
	return out
}

// updateGameSettings edits a local draft. Values only reach the running core when the user saves them from the scope prompt.
func (m *Menu) updateGameSettings(pressed uint32) MenuResult {
	if m.gsSavePrompt {
		return m.updateSaveScope(pressed)
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		if len(m.gsDraft) > 0 {
			m.gsSavePrompt = true
			m.gsSaveCursor = 0
			m.sfx.PlayEnter()
			return MenuResultNone
		}
		m.backToParent()
		return MenuResultNone
	}
	if len(m.gsItems) == 0 {
		return MenuResultNone
	}
	page, _, moved := m.pollList(pressed, coreOptionItems(m.gsItems))
	if moved {
		m.gsShownAt = time.Now() // restart the help scroll for the new option
	}

	cur := page.Cursor()
	opt := m.gsItems[cur]
	if pressed&(1<<DeviceIDJoypadX) != 0 {
		if opt.Value != opt.Default {
			m.setDraftOption(cur, opt.Default)
		}
		return MenuResultNone
	}
	// A cycles forward like ◀▶; Start deliberately does not (matches the old page).
	dir := 0
	switch {
	case pressed&(1<<DeviceIDJoypadLeft) != 0:
		dir = -1
	case pressed&(1<<DeviceIDJoypadRight) != 0, pressed&(1<<DeviceIDJoypadA) != 0:
		dir = 1
	}
	if dir != 0 && len(opt.Choices) > 1 {
		if next := cycleChoice(opt.Choices, opt.Value, dir); next != opt.Value {
			m.setDraftOption(cur, next)
		}
	}
	return MenuResultNone
}

// setDraftOption stages one value without touching the running core.
func (m *Menu) setDraftOption(index int, value string) {
	if index < 0 || index >= len(m.gsItems) {
		return
	}
	if m.gsDraft == nil {
		m.gsDraft = make(map[string]string)
	}
	m.gsDraft[m.gsItems[index].Key] = value
	m.gsItems[index].Value = value
}

// updateSaveScope routes the save-scope dialog: A saves, B returns to the option list, X discards the staged changes.
func (m *Menu) updateSaveScope(pressed uint32) MenuResult {
	if pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
		m.gsSaveCursor = 1 - m.gsSaveCursor
		m.sfx.PlayNav()
		return MenuResultNone
	}
	switch {
	case pressed&(1<<DeviceIDJoypadX) != 0:
		m.gsDraft = nil
		m.gsSavePrompt = false
		m.sfx.PlayBack()
		m.backToParent()
		m.setStatus("Changes discarded")
	case pressed&(1<<DeviceIDJoypadB) != 0:
		m.gsSavePrompt = false
		m.sfx.PlayBack()
	case pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0:
		scope := CoreOptionsForGame
		status := "Saved for this game"
		if m.gsSaveCursor == 1 {
			scope = CoreOptionsForCore
			status = "Saved for this core"
		}
		if err := m.coreOpts.ApplyOptions(m.gsDraft, scope); err != nil {
			m.setStatus("Save failed: " + err.Error())
			return MenuResultNone
		}
		m.gsDraft = nil
		m.gsSavePrompt = false
		m.sfx.PlayEnter()
		m.backToParent()
		m.setStatus(status)
	}
	return MenuResultNone
}

func (m *Menu) drawGameSettings(screen *ebiten.Image, w, h int) {
	m.drawChoicePage(screen, w, h, m.gsItems, m.gsShownAt, "No core options")
	if m.gsSavePrompt {
		d := dialog{
			Title:    "Save Settings",
			Body:     "Apply these settings to this game only, or always for this core?\nAlways applies to every game and system using this emulator.",
			Actions:  []string{"This Game", "Always"},
			Selected: m.gsSaveCursor,
		}
		d.draw(screen)
	}
}

// --- Effects page ---

// enterEffects snapshots the running session's video effects page.
func (m *Menu) enterEffects() {
	if m.effects == nil {
		m.setStatus("No effects available")
		return
	}
	items := m.effects.Options()
	if len(items) == 0 {
		m.setStatus("No effects available")
		return
	}
	m.fxItems = items
	m.enterPage(menuPageEffects)
	m.fxShownAt = time.Now()
}

func (m *Menu) updateEffects(pressed uint32) MenuResult {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuResultNone
	}
	if len(m.fxItems) == 0 || m.effects == nil {
		return MenuResultNone
	}
	page, _, moved := m.pollList(pressed, coreOptionItems(m.fxItems))
	if moved {
		m.fxShownAt = time.Now() // restart the help scroll for the new option
	}

	cur := page.Cursor()
	opt := m.fxItems[cur]
	dir := 0
	switch {
	case pressed&(1<<DeviceIDJoypadLeft) != 0:
		dir = -1
	case pressed&(1<<DeviceIDJoypadRight) != 0, pressed&(1<<DeviceIDJoypadA) != 0:
		dir = 1
	}
	if dir != 0 && len(opt.Choices) > 1 {
		if next := cycleChoice(opt.Choices, opt.Value, dir); next != opt.Value {
			m.effects.SetOption(opt.Key, next)
			// The row set changes with the mode (Scale Factor only exists for
			// Native, Bezel only when art exists), so rebuild the snapshot.
			m.fxItems = m.effects.Options()
			page.SetItems(coreOptionItems(m.fxItems))
		}
	}
	return MenuResultNone
}

func (m *Menu) drawEffects(screen *ebiten.Image, w, h int) {
	m.drawChoicePage(screen, w, h, m.fxItems, m.fxShownAt, "No effects available")
}

// --- System update overlay ---

func (m *Menu) startUpdateCheck() {
	m.setBusy(true)
	m.upd.Check(func() {
		m.updCursor = 0
		m.updOverlay = updConfirm
	})
}

func (m *Menu) updateConfirm(pressed uint32) MenuResult {
	if m.isBusy() {
		return MenuResultNone
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.updOverlay = updNone
		m.sfx.PlayBack()
		m.setStatus("")
		return MenuResultNone
	}
	if pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
		m.updCursor = 1 - m.updCursor
	}
	if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 {
		if m.updCursor == 1 {
			m.updOverlay = updNone
			m.sfx.PlayBack()
			m.setStatus("")
			return MenuResultNone
		}
		if m.upd.Pending() == nil {
			m.updOverlay = updNone
			m.sfx.PlayBack()
			m.setStatus("")
			return MenuResultNone
		}
		m.setBusy(true)
		m.upd.Apply(
			func() { m.updOverlay = updProgress },
			func(err error) {
				m.updOverlay = updConfirm
				m.updCursor = 0
				m.setStatus("Update failed: " + err.Error())
			},
			func() {
				if m.onRestart != nil {
					m.onRestart()
				} else {
					rebootDevice()
				}
			},
		)
	}
	return MenuResultNone
}

func (m *Menu) drawUpdateConfirm(screen *ebiten.Image) {
	info := m.upd.Pending()

	msg := "A new testing release is available."
	if info != nil {
		msg = fmt.Sprintf("Testing build ready for %s (%.1f MB)", info.Board, float64(info.AssetSize)/(1024*1024))
	}
	d := dialog{
		Title:    "System Update",
		Body:     msg,
		Actions:  []string{"Install & Reboot", "Cancel"},
		Selected: m.updCursor,
	}
	d.draw(screen)
}

// drawUpdateProgress renders the OTA install screen: status line, progress bar and a no-power-off note. Input is locked until the reboot.
func (m *Menu) drawUpdateProgress(screen *ebiten.Image, w, h int) {
	p := m.upd.Progress()

	content := m.drawScreen(screen, w, h)

	drawText(screen, p.Message, float64(content.Min.X), float64(content.Min.Y+2),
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

	drawText(screen, "Do not power off the device.", float64(content.Min.X), float64(content.Min.Y+62),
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
	m.trayOpen = true
	m.tray.Reset()
	m.tray.cursor = m.currentDisk(n)
}

// diskItems builds the disc-tray rows with the inserted disc checked.
func diskItems(n, current int) []MenuItem {
	items := make([]MenuItem, n)
	for i := range n {
		on := i == current
		items[i] = MenuItem{label: fmt.Sprintf("Disc %d", i+1), checked: &on}
		if on {
			items[i].value = "Inserted"
		}
	}
	return items
}

// updateDiscTray routes the tray dialog: A inserts the focused disc and resumes, B backs out without changing anything.
func (m *Menu) updateDiscTray(pressed uint32) MenuResult {
	n := m.diskCount()
	if n <= 1 {
		m.trayOpen = false
		return MenuResultNone
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.trayOpen = false
		m.sfx.PlayBack()
		return MenuResultNone
	}
	m.tray.SetItems(diskItems(n, m.currentDisk(n)))
	ev, moved := m.tray.Update(pressed)
	if moved {
		m.sfx.PlayNav()
	}
	if ev != listConfirm {
		return MenuResultNone
	}

	// Inserting the disc that is already in the tray just resumes.
	inserted := m.tray.Cursor() != m.discs.CurrentDisk()
	if inserted {
		if err := m.discs.SwapDisk(m.tray.Cursor()); err != nil {
			m.setStatus("Disc change failed: " + err.Error())
			return MenuResultNone
		}
		m.sfx.PlayEnter()
		m.discSwapped = m.tray.Cursor()
	}
	m.trayOpen = false
	m.Close()
	if inserted {
		return MenuResultDiscSwapped
	}
	return MenuResultClose
}

// SwappedDisc returns the 1-based disc inserted by the last tray change.
func (m *Menu) SwappedDisc() int {
	return m.discSwapped + 1
}

// drawDiscTray renders the tray picker as a modal over the main page: a
// titled panel with the disc rows, scrolling when the tray outgrows it.
func (m *Menu) drawDiscTray(screen *ebiten.Image, w, h int) {
	n := m.diskCount()
	if n <= 1 {
		return
	}
	const (
		panelW   = 300
		visible  = 6
		rowPitch = 46 // listRow pitch
	)
	titleH := int(textHeight("Ay", textTitle, weightSemiBold))
	rows := min(n, visible)
	boxH := 20 + titleH + 10 + rows*rowPitch + 14
	x, y := (w-panelW)/2, (h-boxH)/2
	drawModal(screen, image.Rect(x, y, x+panelW, y+boxH))
	drawText(screen, "Switch Disc", float64(x+panelW/2), float64(y+20),
		TextOptions{Size: textTitle, Weight: weightSemiBold, Align: alignCenter})
	m.tray.SetItems(diskItems(n, m.currentDisk(n)))
	m.tray.Draw(screen, image.Rect(x+16, y+20+titleH+10, x+panelW-16, y+boxH-14))
}

// --- Virtual keyboard overlay ---

// oskRequest describes one prompt shown on the on-screen keyboard overlay.
type oskRequest struct {
	heading string // shown in the header bar
	hint    string // optional line above the entry field explaining the prompt
	initial string // prefilled text; OK without edits keeps it
	masked  bool   // hide typed characters (passwords)
	status  string // status message shown on entry
	submit  func(value string)
}

func (m *Menu) openOSK(req oskRequest) {
	m.oskReq = &req
	m.kb.open(req.initial)
	m.setStatus(req.status)
}

func (m *Menu) updateOSK(pressed uint32) MenuResult {
	switch m.kb.update(pressed) {
	case oskCancel:
		m.oskReq = nil
	case oskSubmit:
		m.submitOSK()
	}
	return MenuResultNone
}

func (m *Menu) submitOSK() {
	req := m.oskReq
	text := m.kb.text()
	if text == "" {
		if req.initial == "" {
			m.setStatus("Value cannot be empty")
			return
		}
		// OK without edits keeps the prefilled value.
		text = req.initial
	}
	m.oskReq = nil
	if req.submit != nil {
		req.submit(text)
	}
}

func (m *Menu) drawOSK(screen *ebiten.Image, w, h int) {
	content := m.drawScreen(screen, w, h)
	// The keycap grid is sized for a comfortable width and centered in the
	// full-screen content column, with the optional hint line above it.
	const kbH = 40 + 14 + 4*42 + 3*8 // field + gap + keycap grid
	kbW := min(content.Dx(), 560)
	hintH := 0
	if m.oskReq.hint != "" {
		hintH = int(textHeight("Ay", textSmall, weightRegular)) + 10
	}
	top := content.Min.Y + max(0, (content.Dy()-(hintH+kbH))/2)
	cx := (content.Min.X + content.Max.X) / 2
	if hintH > 0 {
		drawText(screen, m.oskReq.hint, float64(cx), float64(top+hintH/2-int(textHeight("Ay", textSmall, weightRegular))/2),
			TextOptions{Size: textSmall, Color: theme.menuTextMuted, Align: alignCenter})
	}
	r := image.Rect(
		(content.Min.X+content.Max.X-kbW)/2, top+hintH,
		(content.Min.X+content.Max.X+kbW)/2, top+hintH+kbH)
	m.kb.draw(screen, r, m.oskReq.masked)
}

// --- Shared shell ---

// Draw renders the full-screen menu: the dimmed frame, the current page and contextual key hints. The caller draws the underlying launcher or paused game first.
func (m *Menu) Draw(screen *ebiten.Image) {
	if !m.open {
		return
	}

	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()

	if m.updOverlay == updConfirm {
		// Blocking confirmation: its own centered dialog, no card behind. A
		// transient status (e.g. the install failure) renders in the hints'
		// place, mirroring the other pages.
		m.drawUpdateConfirm(screen)
		if st := m.getStatus(); st != "" {
			drawText(screen, st, 24, float64(h-48), TextOptions{Size: textSmall, Color: theme.menuText})
		}
		return
	}

	if m.updOverlay == updProgress {
		// Install in flight: a dedicated screen, input locked.
		m.drawUpdateProgress(screen, w, h)
		return
	}

	if m.oskReq != nil {
		// The keyboard covers the screen like a page; the page underneath
		// is untouched and resumes when the prompt closes.
		m.drawOSK(screen, w, h)
	} else {
		switch m.page {
		case menuPageMain:
			m.drawMain(screen, w, h)
		case menuPageOptions:
			m.drawOptions(screen, w, h)
		case menuPageWiFi:
			m.drawWiFi(screen, w, h)
		case menuPageBT:
			m.drawBT(screen, w, h)
		case menuPageGameSettings:
			m.drawGameSettings(screen, w, h)
		case menuPageEffects:
			m.drawEffects(screen, w, h)
		case menuPageAccounts:
			m.drawAccounts(screen, w, h)
		case menuPageInterface:
			m.drawInterface(screen, w, h)
		case menuPageKeyTest:
			m.drawKeyTest(screen, w, h)
		}

		if m.page == menuPageMain && m.ssConfirmSlot >= 0 {
			m.drawSaveConfirm(screen)
		}
		if m.trayOpen {
			m.drawDiscTray(screen, w, h)
		}
	}

	// Contextual key hints along the bottom; a transient status message takes
	// their place while set.
	if st := m.getStatus(); st != "" {
		drawText(screen, st, 24, float64(h-48), TextOptions{Size: textSmall, Color: theme.menuText})
	} else {
		drawKeyHints(screen, 24, h-52, m.footerHints(), true)
	}
}

// cardTitle is the heading drawn at the top-left of the menu.
func (m *Menu) cardTitle() string {
	if m.oskReq != nil {
		return m.oskReq.heading
	}
	if m.updOverlay == updProgress {
		return "Updating System"
	}
	return m.cur().Title
}

// footerHints returns the contextual key hints for the current context.
func (m *Menu) footerHints() []barItem {
	if m.ssConfirmSlot >= 0 {
		return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Cancel"}}
	}
	if m.gsSavePrompt {
		return []barItem{{Badge: "A", Text: "Save"}, {Badge: "B", Text: "Back"}, {Badge: "X", Text: "Discard"}}
	}
	if m.oskReq != nil {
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
	case menuPageAccounts:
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
		if page := m.cur(); len(page.items) > 0 {
			switch page.focused().action {
			case menuActionSaveState:
				return []barItem{{Badge: "A", Text: "Save"}, {Badge: "X", Text: "Delete"}, {Badge: "B", Text: "Resume"}}
			case menuActionLoadState:
				return []barItem{{Badge: "A", Text: "Load"}, {Badge: "X", Text: "Delete"}, {Badge: "B", Text: "Resume"}}
			}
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

// drawScreen paints the full-screen menu shell over the frozen frame — the backdrop scrim and the page heading — and returns the content column pages render into. Like MinUI and Allium there is no panel: entries sit directly on the dimmed frame.
func (m *Menu) drawScreen(screen *ebiten.Image, w, h int) image.Rectangle {
	screen.Fill(theme.menuScrim)
	const titleSize, titleWeight = textTitle + 6, weightBold
	title := ellipsizeText(m.cardTitle(), float64(w-menuMarginX-menuTrayReserve), titleSize, titleWeight)
	drawText(screen, title, float64(menuMarginX), 20,
		TextOptions{Size: titleSize, Weight: titleWeight, Color: theme.menuText})
	return image.Rect(menuMarginX, 64, w-menuMarginX, h-64)
}

// pollList feeds items through the current page's list and returns the page,
// the event and whether the cursor moved. Pages rebuild their rows every poll,
// so SetItems runs before Update.
func (m *Menu) pollList(pressed uint32, items []MenuItem) (*MenuPage, listEventKind, bool) {
	page := m.cur()
	page.SetItems(items)
	ev, moved := page.Update(pressed)
	return page, ev, moved
}

// drawListPage renders the standard full-screen list page — shell, rows and an
// optional centered empty state — and returns the content rect for pages that
// draw extra chrome inside it.
func (m *Menu) drawListPage(screen *ebiten.Image, w, h int, items []MenuItem, empty string) image.Rectangle {
	content := m.drawScreen(screen, w, h)
	if len(items) == 0 {
		if empty != "" {
			drawText(screen, empty, float64(content.Min.X), float64(vcenterY(content.Min.Y, content.Dy(), textBody, weightRegular)),
				TextOptions{Size: textBody, Color: theme.menuTextMuted})
		}
		return content
	}
	page := m.cur()
	page.SetItems(items)
	page.Draw(screen, content)
	return content
}

// drawChoicePage renders a scrolling option list with the focused option's help text in the bottom band. Emulation options and Effects share the shape.
func (m *Menu) drawChoicePage(screen *ebiten.Image, w, h int, items []CoreOption, shownAt time.Time, empty string) {
	content := m.drawScreen(screen, w, h)
	if len(items) == 0 {
		drawText(screen, empty, float64(content.Min.X), float64(vcenterY(content.Min.Y, content.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.menuTextMuted})
		return
	}
	help := image.Rect(content.Min.X, content.Max.Y-46, content.Max.X, content.Max.Y)
	list := image.Rect(content.Min.X, content.Min.Y, content.Max.X, help.Min.Y-8)
	page := m.cur()
	page.SetItems(coreOptionItems(items))
	page.Draw(screen, list)
	m.drawOptionHelp(screen, help, items, shownAt)
}

// drawOptionHelp shows the focused option's description in the band below the list, scrolling a line at a time so long help strings can be read without leaving the page.
func (m *Menu) drawOptionHelp(screen *ebiten.Image, r image.Rectangle, items []CoreOption, shownAt time.Time) {
	cursor := m.cur().Cursor()
	if cursor < 0 || cursor >= len(items) {
		return
	}
	desc := items[cursor].Description
	if desc == "" || r.Dy() < 16 {
		return
	}
	drawAutoScrollText(screen, r, desc, time.Since(shownAt), AutoScrollOptions{Color: theme.menuTextMuted})
}

// cycleChoice returns the choice after (dir 1) or before (dir -1) the current value, wrapping around. A value the core did not declare maps to the first choice (dir 1) or the last one (dir -1).
func cycleChoice(choices []CoreOptionChoice, cur string, dir int) string {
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
func choiceLabel(opt CoreOption, value string) string {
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
