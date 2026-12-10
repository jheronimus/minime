package main

import (
	"fmt"
	"image"
	"strings"
	"sync"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
)

// MenuAction communicates menu lifecycle transitions back to the main app loop.
type MenuAction int

const (
	MenuActionNone MenuAction = iota
	MenuActionClose
	MenuActionQuitGame
	MenuActionPoweroff
	// MenuActionDiscSwapped closes the menu after a tray change so the app
	// can show the swap notice over the resumed game.
	MenuActionDiscSwapped
)

type menuPage int

const (
	menuPageMain menuPage = iota
	menuPageOptions
	menuPageWiFi
	menuPageBT
	menuPageOSK
	menuPageUpdateConfirm
	menuPageUpdateProgress
	menuPageGameSettings
	menuPageEffects
	menuPageAccounts
	menuPageInterface
	menuPageKeyTest
	menuPageDisks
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

	// coreOpts exposes the running core's options; nil when no game runs.
	coreOpts CoreOptionsBackend

	// effects exposes the running session's video effects; nil when no game runs.
	effects *Effects

	// savestates exposes the running game's savestate slots; nil when no game runs.
	savestates SavestatesBackend

	// Savestates strip snapshot, refreshed on open and after each edit
	ssSlots []SavestateSlot
	ssImgs  map[int]*ebiten.Image
	ssSlot  int // strip slot cursor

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

	open        bool
	inGame      bool
	title       string
	page        menuPage
	parents     []menuPage // pages B unwinds through; empty at the top level
	cursor      int        // 0.. the rows
	suppressInp bool       // drop one poll's buttons (the B in Menu+B screenshot)

	repeater buttonRepeater

	// Transient stub notices drawn over the card.
	osd osd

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

	// Virtual keyboard: widget state lives in ui.go, the request is menu flow.
	oskReq oskRequest
	kb     osk

	// Game settings page snapshot and its unsaved edits
	gsItems      []CoreOption
	gsShownAt    time.Time         // when the focused option's help text appeared
	gsDraft      map[string]string // staged option changes, key → value
	gsSavePrompt bool              // the save-scope dialog is up
	gsSaveCursor int               // 0 = this game, 1 = always

	// Effects page snapshot, refreshed on entry and after each edit
	fxItems   []CoreOption
	fxShownAt time.Time

	// discs exposes the running core's disc tray; nil when no game runs.
	discs DiscsBackend

	// discSwapped is the zero-based tray index inserted by the last swap.
	discSwapped int
}

// CoreOptionsBackend exposes the running core's options to the menu. It is
// implemented by GameSession and nil while no game is running. The page edits
// a local draft; ApplyOptions is the only call that reaches the core, so
// abandoning an edit never changes the running game.
type CoreOptionsBackend interface {
	Options() []CoreOption
	ApplyOptions(values map[string]string, scope CoreOptionScope) error
}

// SetCoreOptions binds (or clears) the running core's options backend.
func (m *Menu) SetCoreOptions(b CoreOptionsBackend) {
	m.coreOpts = b
}

// SetEffects binds (or clears) the running session's video effects.
func (m *Menu) SetEffects(e *Effects) {
	m.effects = e
}

// SavestatesBackend exposes the running game's savestate slots to the menu. It
// is implemented by GameSession and nil while no game is running.
type SavestatesBackend interface {
	SaveStateSlot(slot int) error
	ActiveStateSlot() int
	Slots() []SavestateSlot
	LoadState(slot int) error
	DeleteState(slot int) error
	Thumbnail(slot int) (image.Image, bool)
}

// SetSavestates binds (or clears) the running game's savestate backend.
func (m *Menu) SetSavestates(b SavestatesBackend) {
	m.savestates = b
}

// DiscsBackend exposes a running multi-disc game's tray to the menu. It is
// implemented by GameSession and nil while no game is running.
type DiscsBackend interface {
	DiskCount() int
	CurrentDisk() int
	SwapDisk(index int) error
}

// SetDiscs binds (or clears) the running game's disc tray backend.
func (m *Menu) SetDiscs(b DiscsBackend) {
	m.discs = b
}

// BindAccounts connects the Online accounts page to persistent settings and
// the background art scraper. Optional; the page is inert until bound.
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

// volumeItem builds the context-aware volume row on the 0-10 scale.
func (m *Menu) volumeItem() mainItem {
	level := 0
	if m.audio != nil {
		level = m.audio.VolumeLevel()
	}
	return mainItem{id: mainItemVolume, label: "Sound Volume", value: fmt.Sprintf("%d", level), stepper: true}
}

// changeVolume steps the menu volume and shows the usual volume pill.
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
	m.osd.show(NoticeOptions{
		Icon:      IconVolume,
		Title:     "Volume",
		Value:     level,
		Max:       10,
		Placement: noticeTopLeft,
	})
}

// oskRequest describes one prompt shown on the on-screen keyboard page.
type oskRequest struct {
	heading string   // shown in the header bar
	initial string   // prefilled text; OK without edits keeps it
	masked  bool     // hide typed characters (passwords)
	status  string   // status message shown on entry
	back    menuPage // page returned to on cancel
	submit  func(value string)
}

// NewMenu constructs the unified menu controller.
func NewMenu(audio *Audio, input *InputService, wifi WiFiBackend, bt BluetoothBackend) *Menu {
	m := &Menu{
		audio:    audio,
		input:    input,
		wifi:     wifi,
		bt:       bt,
		dispatch: make(chan func(), 16),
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
	m.title = title
	m.page = menuPageMain
	m.parents = m.parents[:0]
	m.cursor = 0
	m.ssConfirmSlot = -1
	m.repeater.reset(m.currentMask())
	m.setStatus("")

	if inGame {
		m.refreshSavestates()
		// The Save entry opens on the shortcut's target slot, the first empty
		// one after the newest state.
		if m.savestates != nil {
			m.ssSlot = m.savestates.ActiveStateSlot()
		}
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
	// Leaving the menu drops staged option edits: the running core only ever
	// receives values the user explicitly saved.
	m.gsDraft = nil
	m.gsSavePrompt = false
	m.open = false
	m.repeater.reset(0)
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

// enterPage pushes the current page for B to unwind to.
func (m *Menu) enterPage(p menuPage) {
	m.parents = append(m.parents, m.page)
	m.page = p
	m.cursor = 0
	m.setStatus("")
}

// backToParent pops to the page that opened the current one (the main page at
// the top level).
func (m *Menu) backToParent() {
	m.sfx.PlayBack()
	if n := len(m.parents); n > 0 {
		m.page = m.parents[n-1]
		m.parents = m.parents[:n-1]
	} else {
		m.page = menuPageMain
	}
	m.cursor = 0
	m.setStatus("")
}

func (m *Menu) setBusy(b bool) {
	m.mu.Lock()
	m.busy = b
	m.mu.Unlock()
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

func (m *Menu) pollButtons() (pressed uint32) {
	mask := m.currentMask()
	if m.suppressInp {
		m.suppressInp = false
		m.repeater.reset(mask)
		return 0
	}
	return m.repeater.poll(mask,
		DeviceIDJoypadUp, DeviceIDJoypadDown, DeviceIDJoypadLeft, DeviceIDJoypadRight)
}

// SuppressNextInput swallows the next input poll. Menu+B takes a system
// screenshot; the B must not also reach the open menu as a Back/close.
func (m *Menu) SuppressNextInput() { m.suppressInp = true }

// onMain schedules fn to run on the next Update. Background workers report
// results this way instead of mutating navigation state that Update and Draw
// read on the main goroutine.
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
func (m *Menu) Update() MenuAction {
	m.runDispatched()
	if !m.open {
		return MenuActionNone
	}

	if m.page == menuPageWiFi {
		m.wifiScan.Tick(m.wifi)
	}

	pressed := m.pollButtons()

	switch m.page {
	case menuPageMain:
		return m.updateMain(pressed)
	case menuPageOptions:
		return m.updateOptions(pressed)
	case menuPageWiFi:
		return m.updateWiFi(pressed)
	case menuPageBT:
		return m.updateBT(pressed)
	case menuPageOSK:
		return m.updateOSK(pressed)
	case menuPageUpdateConfirm:
		return m.updateConfirm(pressed)
	case menuPageUpdateProgress:
		return MenuActionNone // install in flight: input locked until reboot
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
	case menuPageDisks:
		return m.updateDisks(pressed)
	}
	return MenuActionNone
}

type mainItemID int

const (
	mainItemContinue mainItemID = iota
	mainItemSave
	mainItemLoad
	mainItemOptions
	mainItemVideo
	mainItemInterface
	mainItemGameSettings
	mainItemWiFi
	mainItemBT
	mainItemUpdate
	mainItemAccounts
	mainItemKeyTest
	mainItemVolume
	mainItemDisks
	mainItemQuitGame
	mainItemPoweroff
)

type mainItem struct {
	id      mainItemID
	label   string
	value   string
	stepper bool
}

// mainItems builds the full-screen menu rows for the current context. In-game
// the list follows MinUI and Allium (Continue, Save, Load, Options, ... Quit);
// the launcher keeps its flat list of system pages.
func (m *Menu) mainItems() []mainItem {
	if m.inGame {
		items := []mainItem{
			{id: mainItemContinue, label: "Continue"},
			{id: mainItemSave, label: "Save"},
			{id: mainItemLoad, label: "Load"},
		}
		if m.controllersConnected() {
			items = append(items, m.volumeItem())
		}
		items = append(items, mainItem{id: mainItemOptions, label: "Options"})
		// Multi-disc games get a tray entry before Quit; single-disc cores
		// never show it.
		if n := m.diskCount(); n > 1 {
			items = append(items, mainItem{id: mainItemDisks, label: "Switch Disc", value: fmt.Sprintf("%d/%d", m.currentDisk(n)+1, n)})
		}
		return append(items, mainItem{id: mainItemQuitGame, label: "Quit"})
	}

	themeVal := interfaceThemes[themeIndexByName(m.settingTheme())].name
	updateVal := "Check for updates"
	if m.upd.Pending() != nil {
		updateVal = "Update ready to install"
	}
	items := []mainItem{
		{id: mainItemWiFi, label: "Wi-Fi", value: m.wifiValue()},
		{id: mainItemBT, label: "Bluetooth", value: m.bluetoothValue()},
		{id: mainItemAccounts, label: "Online Accounts", value: m.accountsValue()},
		{id: mainItemInterface, label: "Interface", value: themeVal, stepper: true},
		{id: mainItemKeyTest, label: "Key Tester"},
		{id: mainItemUpdate, label: "System Update", value: updateVal},
		{id: mainItemPoweroff, label: "Power Off"},
	}
	if m.controllersConnected() {
		// Keep the controller-only entry next to the other system settings,
		// ahead of the terminal actions.
		items = append(items[:len(items)-1], append([]mainItem{m.volumeItem()}, items[len(items)-1:]...)...)
	}
	return items
}

// optionsItems is the in-game Options page: the system toggles plus the two
// settings pages the pause menu offers. A connected controller also gets the
// volume entry here in the launcher context.
func (m *Menu) optionsItems() []mainItem {
	return []mainItem{
		{id: mainItemWiFi, label: "Wi-Fi", value: m.wifiValue()},
		{id: mainItemBT, label: "Bluetooth", value: m.bluetoothValue()},
		{id: mainItemGameSettings, label: "Emulation"},
		{id: mainItemVideo, label: "Effects"},
	}
}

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
		return st.ConnectedSSID + " · Connected"
	case st.Powered:
		return "On"
	}
	return "Off"
}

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

// diskCount returns the running core's disc count, 0 when it exposes none.
func (m *Menu) diskCount() int {
	if m.discs == nil {
		return 0
	}
	return max(0, m.discs.DiskCount())
}

// currentDisk clamps the inserted disc index to the available discs.
func (m *Menu) currentDisk(n int) int {
	if m.discs == nil {
		return 0
	}
	return min(max(0, m.discs.CurrentDisk()), n-1)
}

// accountsValue summarizes the stored ScreenScraper account for the main menu.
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

// settingTheme returns the persisted Interface theme name ("" = default).
func (m *Menu) settingTheme() string {
	if m.settings == nil {
		return ""
	}
	return m.settings.Snapshot().InterfaceTheme
}

// cycleInterface switches to the next (dir 1) or previous (dir -1) Interface
// palette, applying it immediately and persisting the choice.
func (m *Menu) cycleInterface(dir int) {
	next := (themeIndexByName(m.settingTheme()) + dir + len(interfaceThemes)) % len(interfaceThemes)
	t := interfaceThemes[next]
	useTheme(t.theme)
	if m.settings != nil {
		_ = m.settings.Update(func(s *Settings) { s.InterfaceTheme = t.name })
	}
}

func (m *Menu) enterInterface() {
	m.enterPage(menuPageInterface)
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

func (m *Menu) updateInterface(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuActionNone
	}
	prev := m.cursor
	m.cursor = moveCursor(m.cursor, pressed, 2, DeviceIDJoypadUp, DeviceIDJoypadDown)
	if m.cursor != prev {
		m.sfx.PlayNav()
	}

	switch {
	case pressed&(1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0:
		dir := 1
		if pressed&(1<<DeviceIDJoypadLeft) != 0 {
			dir = -1
		}
		if m.cursor == 0 {
			m.cycleInterface(dir)
			m.sfx.PlayNav()
		} else {
			m.toggleInterfaceSounds()
		}
	case pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0:
		if m.cursor == 0 {
			m.cycleInterface(1)
			m.sfx.PlayNav()
		} else {
			m.toggleInterfaceSounds()
		}
	}
	return MenuActionNone
}

func (m *Menu) drawInterface(screen *ebiten.Image, w, h int) {
	themeVal := interfaceThemes[themeIndexByName(m.settingTheme())].name
	soundsVal := "On"
	if m.settings != nil && !m.settings.Snapshot().SoundsEnabled() {
		soundsVal = "Off"
	}

	content := m.drawScreen(screen, w, h)
	drawRow(screen, rowRect(content, 0), RowOptions{Label: "Theme", Value: themeVal, Stepper: true, Selected: m.cursor == 0, OnScrim: true})
	drawRow(screen, rowRect(content, 1), RowOptions{Label: "Interface Sounds", Value: soundsVal, Stepper: true, Selected: m.cursor == 1, OnScrim: true})
}

func (m *Menu) updateMain(pressed uint32) MenuAction {
	if m.isBusy() {
		return MenuActionNone
	}
	if m.ssConfirmSlot >= 0 {
		return m.updateSaveConfirm(pressed)
	}
	items := m.mainItems()

	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.sfx.PlayBack()
		m.Close()
		return MenuActionClose
	}

	m.cursor = min(m.cursor, max(0, len(items)-1))
	prev := m.cursor
	m.cursor = moveCursor(m.cursor, pressed, len(items), DeviceIDJoypadUp, DeviceIDJoypadDown)
	if m.cursor != prev {
		m.sfx.PlayNav()
		m.focusSlot(items[m.cursor])
	}

	it := items[m.cursor]
	switch {
	case pressed&(1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0:
		switch it.id {
		case mainItemSave, mainItemLoad:
			m.stepSlot(pressed, it.id == mainItemSave)
		case mainItemVolume:
			dir := 1
			if pressed&(1<<DeviceIDJoypadLeft) != 0 {
				dir = -1
			}
			m.changeVolume(dir)
		case mainItemInterface:
			dir := 1
			if pressed&(1<<DeviceIDJoypadLeft) != 0 {
				dir = -1
			}
			m.cycleInterface(dir)
			m.sfx.PlayNav()
		}
	case pressed&(1<<DeviceIDJoypadX|1<<DeviceIDJoypadY) != 0 && (it.id == mainItemSave || it.id == mainItemLoad):
		// Some handhelds label the north/west face button differently;
		// accept either so the footer's Delete key always works.
		m.deleteState(m.ssSlot)
	case pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0:
		switch it.id {
		case mainItemContinue:
			m.sfx.PlayBack()
			m.Close()
			return MenuActionClose
		case mainItemSave:
			m.saveSlot(m.ssSlot)
		case mainItemLoad:
			return m.loadSlot(m.ssSlot)
		case mainItemOptions:
			m.sfx.PlayEnter()
			m.enterOptions()
		case mainItemVideo:
			m.sfx.PlayEnter()
			m.enterEffects()
		case mainItemGameSettings:
			m.sfx.PlayEnter()
			m.enterGameSettings()
		case mainItemDisks:
			m.sfx.PlayEnter()
			m.enterDisks()
		case mainItemWiFi:
			m.sfx.PlayEnter()
			m.enterWiFi()
		case mainItemBT:
			m.sfx.PlayEnter()
			m.enterBT()
		case mainItemUpdate:
			m.sfx.PlayEnter()
			m.startUpdateCheck()
		case mainItemAccounts:
			m.sfx.PlayEnter()
			m.enterAccounts()
		case mainItemInterface:
			m.sfx.PlayEnter()
			m.enterInterface()
		case mainItemKeyTest:
			m.sfx.PlayEnter()
			m.enterKeyTest()
		case mainItemVolume:
			m.changeVolume(1)
		case mainItemQuitGame:
			m.sfx.PlayBack()
			m.Close()
			return MenuActionQuitGame
		case mainItemPoweroff:
			m.sfx.PlayBack()
			m.Close()
			return MenuActionPoweroff
		}
	}
	return MenuActionNone
}

// enterOptions opens the in-game Options page.
func (m *Menu) enterOptions() {
	m.enterPage(menuPageOptions)
}

// updateOptions routes the Options page to the service and settings pages.
func (m *Menu) updateOptions(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuActionNone
	}
	items := m.optionsItems()
	m.cursor = min(m.cursor, max(0, len(items)-1))
	prev := m.cursor
	m.cursor = moveCursor(m.cursor, pressed, len(items), DeviceIDJoypadUp, DeviceIDJoypadDown)
	if m.cursor != prev {
		m.sfx.PlayNav()
	}
	if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) == 0 {
		return MenuActionNone
	}
	switch items[m.cursor].id {
	case mainItemWiFi:
		m.sfx.PlayEnter()
		m.enterWiFi()
	case mainItemBT:
		m.sfx.PlayEnter()
		m.enterBT()
	case mainItemGameSettings:
		m.sfx.PlayEnter()
		m.enterGameSettings()
	case mainItemVideo:
		m.sfx.PlayEnter()
		m.enterEffects()
	}
	return MenuActionNone
}

// slotCount is the number of preview positions for Save or Load. Save always
// offers one extra empty slot at the end; Load lists only existing slots.
func (m *Menu) slotCount(save bool) int {
	n := len(m.ssSlots)
	if save {
		n++
	}
	return n
}

// focusSlot seeds the slot preview when Save or Load takes focus: Save opens
// on the shortcut's target slot, Load on the newest state.
func (m *Menu) focusSlot(it mainItem) {
	if m.savestates == nil {
		return
	}
	switch it.id {
	case mainItemSave:
		m.ssSlot = min(m.savestates.ActiveStateSlot(), m.slotCount(true)-1)
	case mainItemLoad:
		if newest := newestSavestate(m.ssSlots); newest != nil {
			m.ssSlot = newest.Slot
		} else {
			m.ssSlot = 0
		}
	}
}

// stepSlot moves the Save/Load preview by one slot, wrapping over the used
// slots (plus the spare Save slot).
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
	if m.savestates == nil {
		m.setStatus("Save states unavailable")
		return
	}
	if slot >= 0 && slot < len(m.ssSlots) && m.ssSlots[slot].Exists {
		m.requestOverwrite(slot, false)
		return
	}
	m.saveState(slot)
}

// loadSlot restores the previewed slot and resumes the game.
func (m *Menu) loadSlot(slot int) MenuAction {
	if m.savestates == nil {
		return MenuActionNone
	}
	if len(m.ssSlots) == 0 {
		m.setStatus("No saves found")
		return MenuActionNone
	}
	if slot < 0 || slot >= len(m.ssSlots) || !m.ssSlots[slot].Exists {
		m.setStatus(fmt.Sprintf("Slot %d is empty", slot+1))
		return MenuActionNone
	}
	if err := m.savestates.LoadState(slot); err != nil {
		m.setStatus("Load failed: " + err.Error())
		return MenuActionNone
	}
	m.Close()
	return MenuActionClose
}

// saveState writes the current state into the given slot and refreshes the
// preview so the new thumbnail shows.
func (m *Menu) saveState(slot int) {
	if m.savestates == nil {
		return
	}
	if err := m.savestates.SaveStateSlot(slot); err != nil {
		m.setStatus("Save failed: " + err.Error())
	} else {
		m.setStatus(fmt.Sprintf("Saved state slot %d", slot+1))
	}
	m.refreshSavestates()
	m.ssSlot = slot
}

// requestConfirm raises the savestate confirmation dialog. load selects the
// load warning over the overwrite one; resumeAfter is set when the prompt came
// from a shortcut outside the menu.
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

// PromptOverwriteSave asks whether to overwrite an occupied slot, resuming the
// game once the prompt is answered. Used by the shortcut save action, where
// the menu is opened solely to host the confirmation.
func (m *Menu) PromptOverwriteSave(slot int) {
	m.requestOverwrite(slot, true)
}

// PromptLoadState asks whether to restore a slot, warning that the current
// progress is lost, and resumes the game once the prompt is answered. Used by
// the shortcut load action.
func (m *Menu) PromptLoadState(slot int) {
	m.requestConfirm(slot, true, true)
}

// updateSaveConfirm routes the overwrite dialog: A overwrites, B cancels.
func (m *Menu) updateSaveConfirm(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
		m.ssConfirmCursor = 1 - m.ssConfirmCursor
		m.sfx.PlayNav()
	}

	confirmed := pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 && m.ssConfirmCursor == 0
	cancelled := pressed&(1<<DeviceIDJoypadB) != 0 ||
		(pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 && m.ssConfirmCursor == 1)
	if !confirmed && !cancelled {
		return MenuActionNone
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
				return MenuActionNone
			}
		} else {
			m.saveState(slot)
		}
	} else {
		m.sfx.PlayBack()
	}
	if resume {
		m.Close()
		return MenuActionClose
	}
	return MenuActionNone
}

// deleteState removes the given savestate slot and refreshes the strip. The
// preview falls back to the preceding slot (or the newest survivor), so it
// never lands on the hole the delete just left.
func (m *Menu) deleteState(slot int) {
	if slot < 0 || slot >= len(m.ssSlots) || !m.ssSlots[slot].Exists {
		m.setStatus("No save to delete")
		return
	}
	if err := m.savestates.DeleteState(slot); err != nil {
		m.setStatus("Delete failed: " + err.Error())
	} else {
		m.setStatus(fmt.Sprintf("Deleted slot %d", slot+1))
	}
	m.refreshSavestates()
	m.ssSlot = previousStateSlot(m.ssSlots, slot)
}

// restoreState loads a confirmed slot, reporting failures in the menu.
func (m *Menu) restoreState(slot int) bool {
	if m.savestates == nil {
		m.setStatus("Save states unavailable")
		return false
	}
	if err := m.savestates.LoadState(slot); err != nil {
		m.setStatus("Load failed: " + err.Error())
		return false
	}
	return true
}

// --- Online Accounts ---

func (m *Menu) enterAccounts() {
	if m.settings == nil {
		m.setStatus("Accounts unavailable")
		return
	}
	m.enterPage(menuPageAccounts)
}

func (m *Menu) updateAccounts(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuActionNone
	}
	m.cursor = moveCursor(m.cursor, pressed, 2, DeviceIDJoypadUp, DeviceIDJoypadDown)
	if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 {
		st := m.settings.Snapshot()
		if m.cursor == 0 {
			m.openOSK(oskRequest{
				heading: "ScreenScraper Login",
				initial: stringDeref(st.ScreenscraperUser),
				back:    menuPageAccounts,
				submit:  m.saveScreenscraperUser,
			})
		} else {
			m.openOSK(oskRequest{
				heading: "ScreenScraper Password",
				initial: stringDeref(st.ScreenscraperPassword),
				masked:  true,
				back:    menuPageAccounts,
				submit:  m.saveScreenscraperPassword,
			})
		}
	}
	return MenuActionNone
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
	st := m.settings.Snapshot()

	user := "Not set"
	if u := stringDeref(st.ScreenscraperUser); u != "" {
		user = u
	}
	pass := "Not set"
	if p := stringDeref(st.ScreenscraperPassword); p != "" {
		pass = strings.Repeat("*", min(len(p), 20))
	}

	drawRow(screen, rowRect(content, 0), RowOptions{Label: "ScreenScraper Login", Value: user, Selected: m.cursor == 0, OnScrim: true})
	drawRow(screen, rowRect(content, 1), RowOptions{Label: "ScreenScraper Password", Value: pass, Selected: m.cursor == 1, OnScrim: true})
	drawText(screen, "Game art is scraped automatically while online.", float64(content.Min.X), float64(content.Min.Y+2*pitchRow+6),
		TextOptions{Size: textSmall, Color: theme.menuTextMuted})
}

func (m *Menu) enterWiFi() {
	m.enterPage(menuPageWiFi)
	m.wifiScan.Reset()
	if m.wifi != nil && m.wifi.State().Powered {
		m.wifiScan.Kick()
		m.wifi.ScanAsync()
	}
}

func (m *Menu) updateWiFi(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuActionNone
	}
	if m.wifi == nil {
		return MenuActionNone
	}

	st := m.wifi.State()
	totalRows := 1
	if st.Powered {
		totalRows += len(st.Networks)
	}
	m.cursor = min(m.cursor, max(0, totalRows-1))

	if moved := moveCursor(m.cursor, pressed, totalRows, DeviceIDJoypadUp, DeviceIDJoypadDown); moved != m.cursor {
		m.cursor = moved
		m.wifiScan.Reset() // moved off the idle window: rescan soon
	}

	if m.cursor == 0 {
		if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
			target := !st.Powered
			m.wifiScan.Reset()
			m.wifiScan.Kick()
			m.persistWiFiEnabled(target)
			m.wifi.SetPoweredAsync(target)
		}
		return MenuActionNone
	}

	if pressed&(1<<DeviceIDJoypadX) != 0 && st.Powered && m.cursor > 0 {
		net := st.Networks[m.cursor-1]
		if net.Known || net.Connected {
			go func() { _ = m.wifi.ForgetNetwork(net.Path) }()
		}
		return MenuActionNone
	}

	if pressed&(1<<DeviceIDJoypadA) != 0 && st.Powered && st.ConnectingPath == "" {
		net := st.Networks[m.cursor-1]
		if net.Connected {
			return MenuActionNone
		}
		if net.Known || net.Type == "open" {
			m.connectWiFi(net, "")
		} else {
			m.openOSK(m.wifiOSK(net, ""))
		}
	}
	return MenuActionNone
}

// wifiOSK builds the keyboard prompt for joining a Wi-Fi network.
func (m *Menu) wifiOSK(net WiFiNetwork, status string) oskRequest {
	return oskRequest{
		heading: "Password: " + net.SSID,
		masked:  true,
		status:  status,
		back:    menuPageWiFi,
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

func (m *Menu) enterBT() {
	m.enterPage(menuPageBT)
	if m.bt != nil && m.bt.State().Powered {
		m.bt.StartDiscoveryAsync()
	}
}

func (m *Menu) updateBT(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		if m.bt != nil {
			m.bt.StopDiscoveryAsync()
		}
		m.backToParent()
		return MenuActionNone
	}
	if m.bt == nil {
		return MenuActionNone
	}

	st := m.bt.State()
	totalRows := 1
	if st.Powered {
		totalRows += len(st.Devices)
	}
	m.cursor = min(m.cursor, max(0, totalRows-1))
	m.cursor = moveCursor(m.cursor, pressed, totalRows, DeviceIDJoypadUp, DeviceIDJoypadDown)

	if m.cursor == 0 {
		if pressed&(1<<DeviceIDJoypadA) != 0 {
			target := !st.Powered
			m.persistBluetoothEnabled(target)
			m.bt.SetPoweredAsync(target)
		}
		return MenuActionNone
	}

	if pressed&(1<<DeviceIDJoypadX) != 0 && st.Powered {
		dev := st.Devices[m.cursor-1]
		go func() { _ = m.bt.Unpair(dev.Path) }()
		return MenuActionNone
	}

	if pressed&(1<<DeviceIDJoypadA) != 0 && st.Powered {
		dev := st.Devices[m.cursor-1]
		if dev.Connecting {
			return MenuActionNone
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
	return MenuActionNone
}

// --- Virtual Keyboard ---

func (m *Menu) openOSK(req oskRequest) {
	m.oskReq = req
	m.kb.open(req.initial)
	m.page = menuPageOSK
	m.setStatus(req.status)
}

func (m *Menu) updateOSK(pressed uint32) MenuAction {
	switch m.kb.update(pressed) {
	case oskCancel:
		m.page = m.oskReq.back
	case oskSubmit:
		m.submitOSK()
	}
	return MenuActionNone
}

func (m *Menu) submitOSK() {
	text := m.kb.text()
	if text == "" {
		if m.oskReq.initial == "" {
			m.setStatus("Value cannot be empty")
			return
		}
		// OK without edits keeps the prefilled value.
		text = m.oskReq.initial
	}
	m.page = m.oskReq.back
	if submit := m.oskReq.submit; submit != nil {
		submit(text)
	}
}

// --- System Update Flow ---

func (m *Menu) startUpdateCheck() {
	m.setBusy(true)
	m.upd.Check(func() {
		m.cursor = 0
		m.page = menuPageUpdateConfirm
	})
}

func (m *Menu) updateConfirm(pressed uint32) MenuAction {
	if m.isBusy() {
		return MenuActionNone
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuActionNone
	}
	if pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
		m.cursor = 1 - m.cursor
	}
	if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 {
		if m.cursor == 1 {
			m.backToParent()
			return MenuActionNone
		}
		if m.upd.Pending() == nil {
			m.backToParent()
			return MenuActionNone
		}
		m.setBusy(true)
		m.upd.Apply(
			func() { m.page = menuPageUpdateProgress },
			func(err error) {
				m.page = menuPageUpdateConfirm
				m.cursor = 0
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
	return MenuActionNone
}

// enterGameSettings snapshots the running core's options for the settings page.
func (m *Menu) enterGameSettings() {
	if m.coreOpts == nil {
		m.setStatus("No core options")
		return
	}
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

// updateGameSettings edits a local draft. Values only reach the running core
// when the user saves them from the scope prompt.
func (m *Menu) updateGameSettings(pressed uint32) MenuAction {
	if m.gsSavePrompt {
		return m.updateSaveScope(pressed)
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		if len(m.gsDraft) > 0 {
			m.gsSavePrompt = true
			m.gsSaveCursor = 0
			m.sfx.PlayEnter()
			return MenuActionNone
		}
		m.backToParent()
		return MenuActionNone
	}
	if len(m.gsItems) == 0 || m.coreOpts == nil {
		return MenuActionNone
	}
	m.cursor = min(m.cursor, len(m.gsItems)-1)
	prev := m.cursor
	m.cursor = moveCursor(m.cursor, pressed, len(m.gsItems), DeviceIDJoypadUp, DeviceIDJoypadDown)
	if m.cursor != prev {
		m.gsShownAt = time.Now() // restart the help scroll for the new option
	}

	opt := m.gsItems[m.cursor]
	if pressed&(1<<DeviceIDJoypadX) != 0 {
		if opt.Value != opt.Default {
			m.setDraftOption(m.cursor, opt.Default)
		}
		return MenuActionNone
	}
	if pressed&(1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight|1<<DeviceIDJoypadA) != 0 && len(opt.Choices) > 1 {
		dir := 1
		if pressed&(1<<DeviceIDJoypadLeft) != 0 {
			dir = -1
		}
		if next := cycleChoice(opt.Choices, opt.Value, dir); next != opt.Value {
			m.setDraftOption(m.cursor, next)
		}
	}
	return MenuActionNone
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

// updateSaveScope routes the save-scope dialog: A saves, B returns to the
// option list, X discards the staged changes.
func (m *Menu) updateSaveScope(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
		m.gsSaveCursor = 1 - m.gsSaveCursor
		m.sfx.PlayNav()
		return MenuActionNone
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
			return MenuActionNone
		}
		m.gsDraft = nil
		m.gsSavePrompt = false
		m.sfx.PlayEnter()
		m.backToParent()
		m.setStatus(status)
	}
	return MenuActionNone
}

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

func (m *Menu) updateEffects(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuActionNone
	}
	if len(m.fxItems) == 0 || m.effects == nil {
		return MenuActionNone
	}
	m.cursor = min(m.cursor, len(m.fxItems)-1)
	prev := m.cursor
	m.cursor = moveCursor(m.cursor, pressed, len(m.fxItems), DeviceIDJoypadUp, DeviceIDJoypadDown)
	if m.cursor != prev {
		m.fxShownAt = time.Now() // restart the help scroll for the new option
	}

	opt := m.fxItems[m.cursor]
	if pressed&(1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight|1<<DeviceIDJoypadA) != 0 && len(opt.Choices) > 1 {
		dir := 1
		if pressed&(1<<DeviceIDJoypadLeft) != 0 {
			dir = -1
		}
		if next := cycleChoice(opt.Choices, opt.Value, dir); next != opt.Value {
			m.effects.SetOption(opt.Key, next)
			// The row set changes with the mode (Scale Factor only exists for
			// Native, Bezel only when art exists), so rebuild the snapshot.
			m.fxItems = m.effects.Options()
			m.cursor = min(m.cursor, max(0, len(m.fxItems)-1))
		}
	}
	return MenuActionNone
}

// --- Disc tray ---

// enterDisks opens the disc list for the running multi-disc game.
func (m *Menu) enterDisks() {
	n := m.diskCount()
	if n <= 1 {
		m.setStatus("No disc changes available")
		return
	}
	m.enterPage(menuPageDisks)
	m.cursor = m.currentDisk(n)
}

// updateDisks routes the tray: A inserts the focused disc and resumes, B backs
// out without changing anything.
func (m *Menu) updateDisks(pressed uint32) MenuAction {
	n := m.diskCount()
	if n <= 1 {
		m.backToParent()
		return MenuActionNone
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToParent()
		return MenuActionNone
	}
	m.cursor = min(m.cursor, n-1)
	prev := m.cursor
	m.cursor = moveCursor(m.cursor, pressed, n, DeviceIDJoypadUp, DeviceIDJoypadDown)
	if m.cursor != prev {
		m.sfx.PlayNav()
	}
	if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) == 0 {
		return MenuActionNone
	}

	// Inserting the disc that is already in the tray just resumes.
	inserted := m.cursor != m.discs.CurrentDisk()
	if inserted {
		if err := m.discs.SwapDisk(m.cursor); err != nil {
			m.setStatus("Disc change failed: " + err.Error())
			return MenuActionNone
		}
		m.sfx.PlayEnter()
		m.discSwapped = m.cursor
	}
	m.Close()
	if inserted {
		return MenuActionDiscSwapped
	}
	return MenuActionClose
}

// SwappedDisc returns the 1-based disc inserted by the last tray change.
func (m *Menu) SwappedDisc() int {
	return m.discSwapped + 1
}

func (m *Menu) drawDisks(screen *ebiten.Image, w, h int) {
	content := m.drawScreen(screen, w, h)
	n := m.diskCount()
	if n <= 1 {
		drawText(screen, "No disc changes available", float64(content.Min.X), float64(vcenterY(content.Min.Y, content.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.menuTextMuted})
		return
	}
	start, maxRows := scrollWindow(m.cursor, content.Dy(), pitchRow)
	current := m.currentDisk(n)
	for i := start; i < n && i-start < maxRows; i++ {
		on := i == current
		value := ""
		if on {
			value = "Inserted"
		}
		drawRow(screen, image.Rect(content.Min.X, content.Min.Y+(i-start)*pitchRow, content.Max.X, content.Min.Y+(i-start)*pitchRow+40), RowOptions{
			Label: fmt.Sprintf("Disc %d", i+1), Value: value, Checked: &on, Selected: m.cursor == i, OnScrim: true,
		})
	}
}

// cycleChoice returns the choice after (dir 1) or before (dir -1) the current
// value, wrapping around. A value the core did not declare maps to the first
// choice (dir 1) or the last one (dir -1).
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

// --- Savestates preview ---

// refreshSavestates re-snapshots the slots and clears cached thumbnails.
func (m *Menu) refreshSavestates() {
	if m.savestates == nil {
		return
	}
	m.ssSlots = m.savestates.Slots()
	m.ssImgs = make(map[int]*ebiten.Image)
	if m.ssSlot > len(m.ssSlots) {
		m.ssSlot = len(m.ssSlots)
	}
}

// stateThumb decodes and caches the preview thumbnail of a slot, returning
// nil when the slot has none.
func (m *Menu) stateThumb(slot int) *ebiten.Image {
	if m.savestates == nil || slot >= len(m.ssSlots) || !m.ssSlots[slot].HasThumbnail {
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

// --- Full-Screen MinUI / Allium-Inspired Renderer ---

// Draw renders the full-screen menu: the dimmed frame, the current page and
// contextual key hints. The caller draws the underlying launcher or paused
// game first.
func (m *Menu) Draw(screen *ebiten.Image) {
	if !m.open {
		return
	}

	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()

	if m.page == menuPageUpdateConfirm {
		// Blocking confirmation: its own centered dialog, no card behind. A
		// transient status (e.g. the install failure) renders in the hints'
		// place, mirroring the other pages.
		m.drawUpdateConfirm(screen)
		if st := m.getStatus(); st != "" {
			drawText(screen, st, 24, float64(h-48), TextOptions{Size: textSmall, Color: theme.menuText})
		}
		m.osd.draw(screen)
		return
	}

	if m.page == menuPageUpdateProgress {
		// Install in flight: a dedicated screen, input locked.
		m.drawUpdateProgress(screen, w, h)
		return
	}

	switch m.page {
	case menuPageMain:
		m.drawMain(screen, w, h)
	case menuPageOptions:
		m.drawOptions(screen, w, h)
	case menuPageWiFi:
		m.drawWiFi(screen, w, h)
	case menuPageBT:
		m.drawBT(screen, w, h)
	case menuPageOSK:
		m.drawOSK(screen, w, h)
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
	case menuPageDisks:
		m.drawDisks(screen, w, h)
	}

	if m.page == menuPageMain && m.ssConfirmSlot >= 0 {
		m.drawSaveConfirm(screen)
	}

	// Contextual key hints along the bottom; a transient status message takes
	// their place while set.
	if st := m.getStatus(); st != "" {
		drawText(screen, st, 24, float64(h-48), TextOptions{Size: textSmall, Color: theme.menuText})
	} else {
		drawKeyHints(screen, 24, h-52, m.footerHints(), true)
	}

	m.osd.draw(screen)
}

// cardTitle is the heading drawn at the top-left of the menu.
func (m *Menu) cardTitle() string {
	switch m.page {
	case menuPageOptions:
		return "Options"
	case menuPageWiFi:
		return "Wi-Fi"
	case menuPageBT:
		return "Bluetooth"
	case menuPageOSK:
		return m.oskReq.heading
	case menuPageUpdateProgress:
		return "Updating System"
	case menuPageGameSettings:
		return "Emulation"
	case menuPageEffects:
		return "Effects"
	case menuPageAccounts:
		return "Online Accounts"
	case menuPageInterface:
		return "Interface"
	case menuPageKeyTest:
		return "Key Tester"
	case menuPageDisks:
		return "Switch Disc"
	}
	return m.title
}

// footerHints returns the contextual key hints for the current context.
func (m *Menu) footerHints() []KeyHint {
	if m.ssConfirmSlot >= 0 {
		return []KeyHint{{"A", "Select"}, {"B", "Cancel"}}
	}
	if m.gsSavePrompt {
		return []KeyHint{{"A", "Save"}, {"B", "Back"}, {"X", "Discard"}}
	}
	switch m.page {
	case menuPageOSK:
		return []KeyHint{{"A", "Type"}, {"B", "Cancel"}}
	case menuPageGameSettings:
		return []KeyHint{{"◀▶", "Change"}, {"X", "Default"}, {"B", "Back"}}
	case menuPageEffects:
		return []KeyHint{{"◀▶", "Change"}, {"B", "Back"}}
	case menuPageAccounts:
		return []KeyHint{{"A", "Edit"}, {"B", "Back"}}
	case menuPageWiFi:
		return []KeyHint{{"A", "Select"}, {"◀▶", "Toggle"}, {"X", "Forget"}, {"B", "Back"}}
	case menuPageBT:
		return []KeyHint{{"A", "Select"}, {"X", "Unpair"}, {"B", "Back"}}
	case menuPageInterface:
		return []KeyHint{{"A", "Select"}, {"B", "Back"}, {"◀▶", "Toggle"}}
	case menuPageKeyTest:
		return []KeyHint{{"START+SELECT", "Quit"}}
	case menuPageDisks:
		return []KeyHint{{"A", "Insert"}, {"B", "Back"}}
	case menuPageOptions:
		return []KeyHint{{"A", "Select"}, {"B", "Back"}}
	}
	// Main page: the save-state entries advertise their slot controls.
	if m.inGame {
		items := m.mainItems()
		if m.cursor >= 0 && m.cursor < len(items) {
			switch items[m.cursor].id {
			case mainItemSave:
				return []KeyHint{{"A", "Save"}, {"◀▶", "Slot"}, {"X", "Delete"}, {"B", "Resume"}}
			case mainItemLoad:
				return []KeyHint{{"A", "Load"}, {"◀▶", "Slot"}, {"X", "Delete"}, {"B", "Resume"}}
			case mainItemVolume:
				return []KeyHint{{"◀▶", "Volume"}, {"B", "Resume"}}
			}
		}
		return []KeyHint{{"A", "Select"}, {"B", "Resume"}}
	}
	return []KeyHint{{"A", "Select"}, {"B", "Back"}, {"◀▶", "Change"}}
}

// menuMarginX is the left inset of the full-screen heading and rows.
const menuMarginX = 28

// menuEntryPitch is the row pitch of the main and Options pages.
const menuEntryPitch = 46

// menuTrayReserve is the right-edge room kept clear of the heading for the
// status tray (clock, battery, Bluetooth, Wi-Fi), so long titles ellipsize
// instead of running underneath it.
const menuTrayReserve = 190

// drawScreen paints the full-screen menu shell over the frozen frame — the
// backdrop scrim and the page heading — and returns the content column pages
// render into. Like MinUI and Allium there is no panel: entries sit directly
// on the dimmed frame.
func (m *Menu) drawScreen(screen *ebiten.Image, w, h int) image.Rectangle {
	screen.Fill(theme.menuScrim)
	const titleSize, titleWeight = textTitle + 6, weightBold
	title := ellipsizeText(m.cardTitle(), float64(w-menuMarginX-menuTrayReserve), titleSize, titleWeight)
	drawText(screen, title, float64(menuMarginX), 20,
		TextOptions{Size: titleSize, Weight: titleWeight, Color: theme.menuText})
	return image.Rect(menuMarginX, 64, w-menuMarginX, h-64)
}

// pitchRow is the row pitch of full-width list pages; rows are 40 tall.
const pitchRow = 46

// rowRect returns the rect of full-width row i.
func rowRect(content image.Rectangle, i int) image.Rectangle {
	return image.Rect(content.Min.X, content.Min.Y+i*pitchRow, content.Max.X, content.Min.Y+i*pitchRow+40)
}

// drawEntry draws one main-page or Options-page entry: a pill that hugs its
// label, MinUI-style, instead of a bar spanning the screen.
func (m *Menu) drawEntry(screen *ebiten.Image, content image.Rectangle, row, index int, it mainItem) {
	r := image.Rect(content.Min.X, content.Min.Y+row*menuEntryPitch, content.Max.X, content.Min.Y+row*menuEntryPitch+40)
	w := int(textWidth(it.label, textBody+2, weightSemiBold)) + 48
	if it.value != "" {
		w += int(textWidth(it.value, textSmall, weightRegular)) + 26
	}
	r.Max.X = min(r.Max.X, r.Min.X+max(w, 168))
	drawRow(screen, r, RowOptions{
		Label:       it.label,
		Value:       it.value,
		Stepper:     it.stepper,
		Selected:    m.cursor == index,
		Large:       true,
		OnScrim:     true,
		Destructive: it.id == mainItemQuitGame || it.id == mainItemPoweroff,
	})
}

// drawEntryList renders a scrolling entry list on the full-screen shell.
func (m *Menu) drawEntryList(screen *ebiten.Image, w, h int, items []mainItem) image.Rectangle {
	content := m.drawScreen(screen, w, h)
	start, maxRows := scrollWindow(m.cursor, content.Dy(), menuEntryPitch)
	for i := start; i < start+min(maxRows, len(items)-start); i++ {
		m.drawEntry(screen, content, i-start, i, items[i])
	}
	return content
}

func (m *Menu) drawMain(screen *ebiten.Image, w, h int) {
	items := m.mainItems()
	content := m.drawEntryList(screen, w, h, items)
	// Save and Load carry the slot preview; every other entry leaves the right
	// side of the screen to the game frame.
	if m.inGame && m.cursor >= 0 && m.cursor < len(items) {
		switch items[m.cursor].id {
		case mainItemSave:
			m.drawSlotPreview(screen, content, true)
		case mainItemLoad:
			m.drawSlotPreview(screen, content, false)
		}
	}
}

func (m *Menu) drawOptions(screen *ebiten.Image, w, h int) {
	m.drawEntryList(screen, w, h, m.optionsItems())
}

// drawSlotPreview paints the focused save-state slot beside the menu:
// thumbnail (or an empty-slot plaque), caption and slot dots.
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

func (m *Menu) drawWiFi(screen *ebiten.Image, w, h int) {
	content := m.drawScreen(screen, w, h)
	if m.wifi == nil {
		drawText(screen, "Wi-Fi unavailable", float64(content.Min.X), float64(vcenterY(content.Min.Y, content.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.menuTextMuted})
		return
	}
	st := m.wifi.State()

	toggleVal := "Off"
	if st.Powered {
		toggleVal = "On"
	}
	if st.Scanning {
		toggleVal = "On (Scanning...)"
	}
	drawRow(screen, rowRect(content, 0), RowOptions{Label: "Wi-Fi", Value: toggleVal, Selected: m.cursor == 0, OnScrim: true})

	if !st.Powered {
		return
	}
	start, maxRows := scrollWindow(m.cursor-1, content.Dy()-pitchRow, pitchRow)
	for i := start; i < len(st.Networks) && i-start < maxRows; i++ {
		n := st.Networks[i]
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
		drawRow(screen, rowRect(content, 1+i-start), RowOptions{
			Label: n.SSID, Value: right, ValueIcons: icons, Selected: m.cursor == i+1, OnScrim: true,
		})
	}
}

func (m *Menu) drawBT(screen *ebiten.Image, w, h int) {
	content := m.drawScreen(screen, w, h)
	if m.bt == nil {
		drawText(screen, "Bluetooth unavailable", float64(content.Min.X), float64(vcenterY(content.Min.Y, content.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.menuTextMuted})
		return
	}
	st := m.bt.State()

	toggleVal := "Off"
	if st.Powered {
		toggleVal = "On"
		if st.Discovering {
			toggleVal = "On (Scanning...)"
		}
	}
	drawRow(screen, rowRect(content, 0), RowOptions{Label: "Bluetooth", Value: toggleVal, Selected: m.cursor == 0, OnScrim: true})

	if !st.Powered {
		return
	}
	start, maxRows := scrollWindow(m.cursor-1, content.Dy()-pitchRow, pitchRow)
	for i := start; i < len(st.Devices) && i-start < maxRows; i++ {
		d := st.Devices[i]
		right := d.Kind.String()
		switch {
		case d.Connecting:
			right = "Connecting..."
		case d.Connected:
			right = d.Kind.String() + " | Connected"
		case d.Paired:
			right = d.Kind.String() + " | Paired"
		}
		drawRow(screen, rowRect(content, 1+i-start), RowOptions{
			Label: d.Name, Value: right, Selected: m.cursor == i+1, OnScrim: true,
		})
	}
}

func (m *Menu) drawOSK(screen *ebiten.Image, w, h int) {
	content := m.drawScreen(screen, w, h)
	// The keycap grid is sized for a comfortable width and centered in the
	// full-screen content column.
	const kbH = 40 + 14 + 4*42 + 3*8 // field + gap + keycap grid
	kbW := min(content.Dx(), 560)
	r := image.Rect(
		(content.Min.X+content.Max.X-kbW)/2, content.Min.Y+max(0, (content.Dy()-kbH)/2),
		(content.Min.X+content.Max.X+kbW)/2, content.Min.Y+max(0, (content.Dy()-kbH)/2)+kbH)
	m.kb.draw(screen, r, m.oskReq.masked)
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
		Selected: m.cursor,
	}
	d.draw(screen)
}

// drawUpdateProgress renders the OTA install screen: status line, progress
// bar and a no-power-off note. Input is locked until the reboot.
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

func (m *Menu) drawEffects(screen *ebiten.Image, w, h int) {
	m.drawChoicePage(screen, w, h, m.fxItems, m.fxShownAt, "No effects available")
}

// drawChoicePage renders a scrolling option list with the focused option's
// help text in the bottom band. Core options and Effects share the shape.
func (m *Menu) drawChoicePage(screen *ebiten.Image, w, h int, items []CoreOption, shownAt time.Time, empty string) {
	content := m.drawScreen(screen, w, h)
	if len(items) == 0 {
		drawText(screen, empty, float64(content.Min.X), float64(vcenterY(content.Min.Y, content.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.menuTextMuted})
		return
	}
	help := image.Rect(content.Min.X, content.Max.Y-46, content.Max.X, content.Max.Y)
	list := image.Rect(content.Min.X, content.Min.Y, content.Max.X, help.Min.Y-8)
	start, maxRows := scrollWindow(m.cursor, list.Dy(), pitchRow)
	for i := start; i < len(items) && i-start < maxRows; i++ {
		opt := items[i]
		value := choiceLabel(opt, opt.Value)
		if opt.Value != opt.Default {
			value += " *"
		}
		drawRow(screen, image.Rect(list.Min.X, list.Min.Y+(i-start)*pitchRow, list.Max.X, list.Min.Y+(i-start)*pitchRow+40), RowOptions{
			Label: opt.Label, Value: value, Selected: m.cursor == i, OnScrim: true,
		})
	}
	m.drawOptionHelp(screen, help, items, shownAt)
}

// drawOptionHelp shows the focused option's description in the band below the
// list, scrolling a line at a time so long help strings can be read without
// leaving the page.
func (m *Menu) drawOptionHelp(screen *ebiten.Image, r image.Rectangle, items []CoreOption, shownAt time.Time) {
	if m.cursor < 0 || m.cursor >= len(items) {
		return
	}
	desc := items[m.cursor].Description
	if desc == "" || r.Dy() < 16 {
		return
	}
	drawAutoScrollText(screen, r, desc, time.Since(shownAt), AutoScrollOptions{Color: theme.menuTextMuted})
}

// choiceLabel returns the display label of the active value, falling back to
// the raw value when the core did not declare it as a choice.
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
