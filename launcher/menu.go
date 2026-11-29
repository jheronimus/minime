package main

import (
	"context"
	"errors"
	"fmt"
	"image"
	"strings"
	"sync"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/ebitenutil"
	"github.com/hajimehoshi/ebiten/v2/vector"
)

// MenuAction communicates menu lifecycle transitions back to the main app loop.
type MenuAction int

const (
	MenuActionNone MenuAction = iota
	MenuActionClose
	MenuActionQuitGame
)

type menuPage int

const (
	menuPageMain menuPage = iota
	menuPageWiFi
	menuPageBT
	menuPageOSK
	menuPageUpdateConfirm
	menuPageGameSettings
	menuPageAccounts
	menuPageSavestates
)

// Menu is the single context-aware full-screen overlay for both system and in-game settings.
type Menu struct {
	platform *PlatformService
	input    *InputService
	wifi     WiFiBackend
	bt       BluetoothBackend

	// coreOpts exposes the running core's options; nil when no game runs.
	coreOpts CoreOptionsBackend

	// savestates exposes the running game's savestate slots; nil when no game runs.
	savestates SavestatesBackend

	// Savestates page snapshot, refreshed on entry and after each edit
	ssSlots []SavestateSlot
	ssImgs  map[int]*ebiten.Image

	// accounts powers the Online accounts page; nil until bound.
	settings *SettingsStore
	scraper  *Scraper

	open   bool
	inGame bool
	title  string
	page   menuPage
	cursor int

	repeater buttonRepeater

	// Wi-Fi adaptive background scan backoff while Wi-Fi page is open
	scanInterval time.Duration
	lastScanTrig time.Time

	// Async status / update state
	mu            sync.Mutex
	status        string
	busy          bool
	pendingUpdate *UpdateInfo

	// Virtual keyboard: widget state lives in ui.go, the request is menu flow.
	oskReq oskRequest
	kb     osk

	// Game settings page snapshot, refreshed on entry and after each edit
	gsItems []CoreOption
}

// CoreOptionsBackend exposes the running core's options to the menu. It is
// implemented by GameSession and nil while no game is running.
type CoreOptionsBackend interface {
	Options() []CoreOption
	SetOption(key, value string)
	ResetOption(key string)
}

// SetCoreOptions binds (or clears) the running core's options backend.
func (m *Menu) SetCoreOptions(b CoreOptionsBackend) {
	m.coreOpts = b
}

// SavestatesBackend exposes the running game's savestate slots to the menu. It
// is implemented by GameSession and nil while no game is running.
type SavestatesBackend interface {
	SaveState() (int, error)
	Slots() []SavestateSlot
	LoadState(slot int) error
	DeleteState(slot int) error
	Thumbnail(slot int) (image.Image, bool)
}

// SetSavestates binds (or clears) the running game's savestate backend.
func (m *Menu) SetSavestates(b SavestatesBackend) {
	m.savestates = b
}

// BindAccounts connects the Online accounts page to persistent settings and
// the background art scraper. Optional; the page is inert until bound.
func (m *Menu) BindAccounts(settings *SettingsStore, scraper *Scraper) {
	m.settings = settings
	m.scraper = scraper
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
func NewMenu(platform *PlatformService, input *InputService, wifi WiFiBackend, bt BluetoothBackend) *Menu {
	return &Menu{
		platform:     platform,
		input:        input,
		wifi:         wifi,
		bt:           bt,
		scanInterval: 5 * time.Second,
	}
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
	m.cursor = 0
	m.repeater.reset(m.currentMask())
	m.setStatus("")

	if m.wifi != nil {
		m.wifi.PrewarmScan()
	}
}

// Close deactivates the menu and stops any active Bluetooth discovery.
func (m *Menu) Close() {
	if m.page == menuPageBT && m.bt != nil {
		go func() { _ = m.bt.StopDiscovery() }()
	}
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

// backToMain resets the cursor and status for the main page.
func (m *Menu) backToMain() {
	m.page = menuPageMain
	m.cursor = 0
	m.setStatus("")
}

func (m *Menu) setBusy(b bool) {
	m.mu.Lock()
	m.busy = b
	m.mu.Unlock()
}

func (m *Menu) getPendingUpdate() *UpdateInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pendingUpdate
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
	return m.repeater.poll(m.currentMask(),
		DeviceIDJoypadUp, DeviceIDJoypadDown, DeviceIDJoypadLeft, DeviceIDJoypadRight)
}

// Update advances menu navigation, background scanning, and async actions.
func (m *Menu) Update() MenuAction {
	if !m.open {
		return MenuActionNone
	}

	if m.page == menuPageWiFi {
		m.tickWiFiScan()
	}

	pressed := m.pollButtons()

	switch m.page {
	case menuPageMain:
		return m.updateMain(pressed)
	case menuPageWiFi:
		return m.updateWiFi(pressed)
	case menuPageBT:
		return m.updateBT(pressed)
	case menuPageOSK:
		return m.updateOSK(pressed)
	case menuPageUpdateConfirm:
		return m.updateConfirm(pressed)
	case menuPageGameSettings:
		return m.updateGameSettings(pressed)
	case menuPageSavestates:
		return m.updateSavestates(pressed)
	case menuPageAccounts:
		return m.updateAccounts(pressed)
	}
	return MenuActionNone
}

type mainItemID int

const (
	mainItemResume mainItemID = iota
	mainItemSavestates
	mainItemGameSettings
	mainItemWiFi
	mainItemBT
	mainItemUpdate
	mainItemQuitGame
	mainItemAccounts
)

type mainItem struct {
	id    mainItemID
	label string
	value string
}

func (m *Menu) mainItems() []mainItem {
	wifiVal := "Off"
	if m.wifi != nil {
		st := m.wifi.State()
		if !st.Available {
			wifiVal = "N/A"
		} else if st.ConnectedSSID != "" {
			wifiVal = st.ConnectedSSID
		} else if st.Powered {
			wifiVal = "On"
		}
	}

	btVal := "Off"
	if m.bt != nil {
		st := m.bt.State()
		if !st.Available {
			btVal = "N/A"
		} else if st.Powered {
			connected := 0
			for _, d := range st.Devices {
				if d.Connected {
					connected++
				}
			}
			if connected > 0 {
				btVal = fmt.Sprintf("%d connected", connected)
			} else {
				btVal = "On"
			}
		}
	}

	if m.inGame {
		return []mainItem{
			{id: mainItemResume, label: "Resume"},
			{id: mainItemSavestates, label: "Savestates"},
			{id: mainItemGameSettings, label: "Game Settings"},
			{id: mainItemWiFi, label: "Wi-Fi", value: wifiVal},
			{id: mainItemBT, label: "Bluetooth", value: btVal},
			{id: mainItemQuitGame, label: "Quit Game"},
		}
	}
	return []mainItem{
		{id: mainItemWiFi, label: "Wi-Fi", value: wifiVal},
		{id: mainItemBT, label: "Bluetooth", value: btVal},
		{id: mainItemUpdate, label: "Update"},
		{id: mainItemAccounts, label: "Online accounts", value: m.accountsValue()},
	}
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

func (m *Menu) updateMain(pressed uint32) MenuAction {
	if m.isBusy() {
		return MenuActionNone
	}
	items := m.mainItems()
	m.cursor = min(m.cursor, max(0, len(items)-1))
	m.cursor = moveCursor(m.cursor, pressed, len(items))
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.Close()
		return MenuActionClose
	}
	if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 && len(items) > 0 {
		switch items[m.cursor].id {
		case mainItemResume:
			m.Close()
			return MenuActionClose
		case mainItemSavestates:
			m.enterSavestates()
		case mainItemGameSettings:
			m.enterGameSettings()
		case mainItemWiFi:
			m.enterWiFi()
		case mainItemBT:
			m.enterBT()
		case mainItemUpdate:
			m.startUpdateCheck()
		case mainItemAccounts:
			m.enterAccounts()
		case mainItemQuitGame:
			m.Close()
			return MenuActionQuitGame
		}
	}
	return MenuActionNone
}

// --- Online Accounts ---

func (m *Menu) enterAccounts() {
	if m.settings == nil {
		m.setStatus("Accounts unavailable")
		return
	}
	m.page = menuPageAccounts
	m.cursor = 0
	m.setStatus("")
}

func (m *Menu) updateAccounts(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToMain()
		return MenuActionNone
	}
	m.cursor = moveCursor(m.cursor, pressed, 2)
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
	if m.settings == nil {
		ebitenutil.DebugPrintAt(screen, "Accounts unavailable", 20, 64)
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

	drawRow(screen, w, 58, m.cursor == 0, "ScreenScraper Login", user)
	drawRow(screen, w, 100, m.cursor == 1, "ScreenScraper Password", pass)
	ebitenutil.DebugPrintAt(screen, "Game art is scraped automatically while online.", 20, 160)
}

func (m *Menu) enterWiFi() {
	m.page = menuPageWiFi
	m.cursor = 0
	m.setStatus("")
	m.scanInterval = 5 * time.Second
	m.lastScanTrig = time.Time{}
	if m.wifi != nil && m.wifi.State().Powered {
		m.lastScanTrig = time.Now()
		m.wifi.ScanAsync()
	}
}

func (m *Menu) tickWiFiScan() {
	if m.wifi == nil {
		return
	}
	st := m.wifi.State()
	if !st.Available || !st.Powered || st.Scanning || st.ConnectingPath != "" {
		return
	}
	if time.Since(m.lastScanTrig) >= m.scanInterval {
		m.lastScanTrig = time.Now()
		m.scanInterval = min(30*time.Second, m.scanInterval*2)
		m.wifi.ScanAsync()
	}
}

func (m *Menu) updateWiFi(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToMain()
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

	if moved := moveCursor(m.cursor, pressed, totalRows); moved != m.cursor {
		m.cursor = moved
		m.scanInterval = 5 * time.Second // moved off the idle window: rescan soon
	}

	if m.cursor == 0 {
		if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
			target := !st.Powered
			m.scanInterval = 5 * time.Second
			m.lastScanTrig = time.Now()
			m.persistWiFiEnabled(target)
			m.wifi.SetPoweredAsync(target)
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
	go func() {
		err := m.wifi.Connect(net, passphrase)
		if err == nil {
			return
		}
		if errors.Is(err, ErrWrongPassphrase) {
			m.openOSK(m.wifiOSK(net, "Wrong passphrase"))
			return
		}
		// Silently drop stale/unavailable network and refresh scan.
		m.wifi.DropNetwork(net.Path)
		_ = m.wifi.Scan()
	}()
}

func (m *Menu) enterBT() {
	m.page = menuPageBT
	m.cursor = 0
	m.setStatus("")
	if m.bt != nil && m.bt.State().Powered {
		m.bt.StartDiscoveryAsync()
	}
}

func (m *Menu) updateBT(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		if m.bt != nil {
			m.bt.StopDiscoveryAsync()
		}
		m.backToMain()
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
	m.cursor = moveCursor(m.cursor, pressed, totalRows)

	if m.cursor == 0 {
		if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
			target := !st.Powered
			m.persistBluetoothEnabled(target)
			m.bt.SetPoweredAsync(target)
		}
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
	m.setStatus("Checking for testing release...")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		info, err := CheckUpdate(ctx, appRoot())
		m.setBusy(false)
		if err != nil {
			m.setStatus("Update check failed: " + err.Error())
			return
		}
		if !info.Available {
			m.setStatus("Already up to date")
			return
		}
		m.mu.Lock()
		m.pendingUpdate = &info
		m.mu.Unlock()
		m.setStatus("")
		m.cursor = 0
		m.page = menuPageUpdateConfirm
	}()
}

func (m *Menu) updateConfirm(pressed uint32) MenuAction {
	if m.isBusy() {
		return MenuActionNone
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToMain()
		return MenuActionNone
	}
	if pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
		m.cursor = 1 - m.cursor
	}
	if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 {
		if m.cursor == 1 {
			m.backToMain()
			return MenuActionNone
		}
		info := m.getPendingUpdate()
		if info == nil {
			m.backToMain()
			return MenuActionNone
		}
		m.setBusy(true)
		m.setStatus("Starting update...")
		go func() {
			err := ApplyUpdate(context.Background(), appRoot(), *info, func(msg string) {
				m.setStatus(msg)
			})
			m.setBusy(false)
			if err != nil {
				m.setStatus("Update failed: " + err.Error())
				return
			}
			if m.platform != nil {
				m.platform.Reboot()
			}
		}()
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
	m.page = menuPageGameSettings
	m.cursor = 0
	m.setStatus("")
}

func (m *Menu) updateGameSettings(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToMain()
		return MenuActionNone
	}
	if len(m.gsItems) == 0 {
		return MenuActionNone
	}
	m.cursor = min(m.cursor, len(m.gsItems)-1)
	m.cursor = moveCursor(m.cursor, pressed, len(m.gsItems))

	opt := m.gsItems[m.cursor]
	if pressed&(1<<DeviceIDJoypadX) != 0 {
		m.coreOpts.ResetOption(opt.Key)
		m.refreshGameSettings()
		return MenuActionNone
	}
	if pressed&(1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight|1<<DeviceIDJoypadA) != 0 && len(opt.Choices) > 1 {
		dir := 1
		if pressed&(1<<DeviceIDJoypadLeft) != 0 {
			dir = -1
		}
		if next := cycleChoice(opt.Choices, opt.Value, dir); next != opt.Value {
			m.coreOpts.SetOption(opt.Key, next)
			m.refreshGameSettings()
		}
	}
	return MenuActionNone
}

// refreshGameSettings re-snapshots the options after an edit, keeping the cursor.
func (m *Menu) refreshGameSettings() {
	if m.coreOpts == nil {
		return
	}
	m.gsItems = m.coreOpts.Options()
	m.cursor = min(m.cursor, max(0, len(m.gsItems)-1))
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

// --- Savestates ---

// enterSavestates snapshots the running game's savestate slots.
func (m *Menu) enterSavestates() {
	if m.savestates == nil {
		m.setStatus("No savestates")
		return
	}
	m.page = menuPageSavestates
	m.cursor = 0
	m.refreshSavestates()
	m.setStatus("")
}

func (m *Menu) updateSavestates(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		m.backToMain()
		return MenuActionNone
	}
	// Row 0 is Save; rows 1..savestateSlotCount are the slots.
	total := savestateSlotCount + 1
	m.cursor = min(m.cursor, total-1)
	m.cursor = moveCursor(m.cursor, pressed, total)

	slot := m.cursor - 1
	if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0 {
		if m.cursor == 0 {
			if saved, err := m.savestates.SaveState(); err != nil {
				m.setStatus("Save failed: " + err.Error())
			} else {
				m.setStatus(fmt.Sprintf("Saved state slot %d", saved+1))
			}
			m.refreshSavestates()
			return MenuActionNone
		}
		if slot < len(m.ssSlots) && m.ssSlots[slot].Exists {
			if err := m.savestates.LoadState(slot); err != nil {
				m.setStatus("Load failed: " + err.Error())
				return MenuActionNone
			}
			m.Close()
			return MenuActionClose
		}
	}
	if pressed&(1<<DeviceIDJoypadX) != 0 && slot >= 0 && slot < len(m.ssSlots) && m.ssSlots[slot].Exists {
		if err := m.savestates.DeleteState(slot); err != nil {
			m.setStatus("Delete failed: " + err.Error())
		} else {
			m.setStatus(fmt.Sprintf("Deleted slot %d", slot+1))
		}
		m.refreshSavestates()
	}
	return MenuActionNone
}

// refreshSavestates re-snapshots the slots and clears cached thumbnails.
func (m *Menu) refreshSavestates() {
	if m.savestates == nil {
		return
	}
	m.ssSlots = m.savestates.Slots()
	m.ssImgs = make(map[int]*ebiten.Image)
}

// ssPreviewSlot returns the slot shown in the preview panel: the auto-rotated
// target slot for the Save row, otherwise the highlighted slot.
func (m *Menu) ssPreviewSlot() int {
	if m.cursor > 0 {
		return m.cursor - 1
	}
	if newest := newestSavestate(m.ssSlots); newest != nil {
		return (newest.Slot + 1) % savestateSlotCount
	}
	return 0
}

// ssPreviewImage decodes and caches the preview slot's thumbnail, returning
// nil when the slot has none.
func (m *Menu) ssPreviewImage() *ebiten.Image {
	if m.savestates == nil {
		return nil
	}
	slot := m.ssPreviewSlot()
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

func (m *Menu) drawSavestates(screen *ebiten.Image, w, h int) {
	if m.savestates == nil {
		ebitenutil.DebugPrintAt(screen, "No savestates", 20, 64)
		return
	}

	// Left column: Save plus one row per slot.
	listW := w * 55 / 100
	drawRow(screen, listW, 58, m.cursor == 0, "Save State", "auto slot")
	for i, s := range m.ssSlots {
		label := fmt.Sprintf("Slot %d", i+1)
		right := "Empty"
		if s.Exists {
			right = s.ModTime.Format("Jan 2 15:04")
		}
		drawRow(screen, listW, 58+(i+1)*40, m.cursor == i+1, label, right)
	}

	// Right: MinUI-style preview panel over the selected slot.
	panelX := listW + 4
	panelY := 58
	panelW := w - panelX - 16
	panelH := min(panelW*3/4, h-52-panelY)
	drawPanel(screen, panelX, panelY, panelW, panelH, 2, colSurface, colBorder)

	slot := m.ssPreviewSlot()
	preview := m.ssPreviewImage()
	if preview != nil {
		drawImageFit(screen, preview, panelX+6, panelY+6, panelW-12, panelH-12, ebiten.FilterNearest, 0)
	} else if slot < len(m.ssSlots) && m.ssSlots[slot].Exists {
		drawTextCentered(screen, "No Preview", panelX+panelW/2, panelY+panelH/2-5)
	} else {
		drawTextCentered(screen, "Empty Slot", panelX+panelW/2, panelY+panelH/2-5)
	}

	// Pagination dots under the preview, MinUI-style.
	drawPageDots(screen, panelX+panelW/2, panelY+panelH+10, savestateSlotCount, slot)
}

// --- Full-Screen MinUI / Allium-Inspired Renderer ---

// Draw renders the full-screen menu UI.
func (m *Menu) Draw(screen *ebiten.Image) {
	if !m.open {
		return
	}

	screen.Fill(colBg)
	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()

	// Header bar
	vector.FillRect(screen, 0, 0, float32(w), 42, colSurface, false)
	vector.FillRect(screen, 0, 42, float32(w), 1, colBorder, false)

	headerTitle := m.title
	switch m.page {
	case menuPageWiFi:
		headerTitle = "Wi-Fi"
	case menuPageBT:
		headerTitle = "Bluetooth"
	case menuPageOSK:
		headerTitle = m.oskReq.heading
	case menuPageUpdateConfirm:
		headerTitle = "System Update"
	case menuPageGameSettings:
		headerTitle = "Game Settings"
	case menuPageSavestates:
		headerTitle = "Savestates"
	case menuPageAccounts:
		headerTitle = "Online Accounts"
	}
	ebitenutil.DebugPrintAt(screen, headerTitle, 18, 14)
	m.drawHeaderStatus(screen, w)

	switch m.page {
	case menuPageMain:
		m.drawMain(screen, w, h)
	case menuPageWiFi:
		m.drawWiFi(screen, w, h)
	case menuPageBT:
		m.drawBT(screen, w, h)
	case menuPageOSK:
		m.drawOSK(screen, w, h)
	case menuPageUpdateConfirm:
		m.drawUpdateConfirm(screen, w, h)
	case menuPageGameSettings:
		m.drawGameSettings(screen, w, h)
	case menuPageSavestates:
		m.drawSavestates(screen, w, h)
	case menuPageAccounts:
		m.drawAccounts(screen, w, h)
	}

	// Footer bar
	vector.FillRect(screen, 0, float32(h-34), float32(w), 34, colSurface, false)
	vector.FillRect(screen, 0, float32(h-35), float32(w), 1, colBorder, false)

	footer := "A: Select   B: Back   Menu: Close"
	switch m.page {
	case menuPageOSK:
		footer = "A: Type   B: Del/Back   Y: Layer   X: Cancel   Start: OK"
	case menuPageUpdateConfirm:
		footer = "A: Confirm   B: Cancel"
	case menuPageGameSettings:
		footer = "L/R: Change   X: Default   B: Back"
	case menuPageSavestates:
		footer = "A: Save/Load   X: Delete   B: Back"
	case menuPageAccounts:
		footer = "A: Edit   B: Back"
	}
	if st := m.getStatus(); st != "" {
		footer = st
	}
	ebitenutil.DebugPrintAt(screen, footer, 18, h-24)
}

func (m *Menu) drawHeaderStatus(screen *ebiten.Image, w int) {
	var parts []string
	if m.wifi != nil {
		if st := m.wifi.State(); st.ConnectedSSID != "" {
			parts = append(parts, "WiFi")
		}
	}
	if m.bt != nil {
		for _, d := range m.bt.State().Devices {
			if d.Connected {
				parts = append(parts, "BT")
				break
			}
		}
	}
	if m.platform != nil {
		bat := m.platform.State().Battery
		if bat.Percent >= 0 {
			chg := ""
			if bat.Charging {
				chg = "+"
			}
			parts = append(parts, fmt.Sprintf("%d%%%s", bat.Percent, chg))
		}
	}
	if len(parts) == 0 {
		return
	}
	drawTextRight(screen, strings.Join(parts, "  "), w-18, 14)
}

func (m *Menu) drawMain(screen *ebiten.Image, w, h int) {
	items := m.mainItems()
	y := 60
	for i, it := range items {
		drawRow(screen, w, y+i*42, i == m.cursor, it.label, it.value)
	}
}

func (m *Menu) drawWiFi(screen *ebiten.Image, w, h int) {
	if m.wifi == nil {
		ebitenutil.DebugPrintAt(screen, "Wi-Fi unavailable", 20, 64)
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
	drawRow(screen, w, 58, m.cursor == 0, "Wi-Fi", toggleVal)

	if !st.Powered {
		return
	}
	start, maxRows := scrollWindow(m.cursor-1, h-145, 40)
	for i := start; i < len(st.Networks) && i-start < maxRows; i++ {
		n := st.Networks[i]
		lock := "[*]"
		if n.Type == "open" {
			lock = "[ ]"
		}
		right := fmt.Sprintf("%s %ddBm", lock, n.Signal/100)
		switch {
		case st.ConnectingPath == n.Path:
			right = "Connecting..."
		case n.Connected:
			right = "Connected"
		case n.Known:
			right = "Saved  " + right
		}
		drawRow(screen, w, 106+(i-start)*40, m.cursor == i+1, n.SSID, right)
	}
}

func (m *Menu) drawBT(screen *ebiten.Image, w, h int) {
	if m.bt == nil {
		ebitenutil.DebugPrintAt(screen, "Bluetooth unavailable", 20, 64)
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
	drawRow(screen, w, 58, m.cursor == 0, "Bluetooth", toggleVal)

	if !st.Powered {
		return
	}
	start, maxRows := scrollWindow(m.cursor-1, h-145, 40)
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
		drawRow(screen, w, 106+(i-start)*40, m.cursor == i+1, d.Name, right)
	}
}

func (m *Menu) drawOSK(screen *ebiten.Image, w, _ int) {
	m.kb.draw(screen, w, m.oskReq.masked)
}

func (m *Menu) drawUpdateConfirm(screen *ebiten.Image, w, _ int) {
	info := m.getPendingUpdate()

	msg := "A new testing release is available."
	if info != nil {
		msg = fmt.Sprintf("Testing build ready for %s (%.1f MB)", info.Board, float64(info.AssetSize)/(1024*1024))
	}
	ebitenutil.DebugPrintAt(screen, msg, 20, 64)
	drawRow(screen, w, 100, m.cursor == 0, "Install & Reboot", "")
	drawRow(screen, w, 142, m.cursor == 1, "Cancel", "")
}

func (m *Menu) drawGameSettings(screen *ebiten.Image, w, h int) {
	if len(m.gsItems) == 0 {
		ebitenutil.DebugPrintAt(screen, "No core options", 20, 64)
		return
	}
	start, maxRows := scrollWindow(m.cursor, h-145, 40)
	for i := start; i < len(m.gsItems) && i-start < maxRows; i++ {
		opt := m.gsItems[i]
		value := choiceLabel(opt, opt.Value)
		if opt.Value != opt.Default {
			value += " *"
		}
		drawRow(screen, w, 58+(i-start)*40, m.cursor == i, opt.Label, value)
	}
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
