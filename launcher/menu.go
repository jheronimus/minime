package main

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"strings"
	"sync"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/ebitenutil"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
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

	prevMask    uint32
	repeatDir   uint32
	repeatStart time.Time
	repeatLast  time.Time

	// Wi-Fi adaptive background scan backoff while Wi-Fi page is open
	scanInterval time.Duration
	lastScanTrig time.Time

	// Async status / update state
	mu            sync.Mutex
	status        string
	busy          bool
	pendingUpdate *UpdateInfo

	// Virtual keyboard state
	oskReq    oskRequest
	oskText   []rune
	oskLayer  int // 0=lower, 1=upper, 2=symbols
	oskRow    int
	oskCol    int
	oskLastAt time.Time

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
	m.prevMask = m.currentMask()
	m.repeatDir = 0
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
	m.repeatDir = 0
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

func (m *Menu) pollButtons() (pressed uint32) {
	mask := m.currentMask()
	justPressed := mask & ^m.prevMask
	m.prevMask = mask

	pressed = justPressed

	now := time.Now()
	var dir uint32
	for _, b := range []uint32{DeviceIDJoypadUp, DeviceIDJoypadDown, DeviceIDJoypadLeft, DeviceIDJoypadRight} {
		if mask&(1<<b) != 0 {
			dir = 1 << b
			break
		}
	}
	if dir == 0 {
		m.repeatDir = 0
		return pressed
	}
	if dir != m.repeatDir {
		m.repeatDir = dir
		m.repeatStart = now
		m.repeatLast = now
		return pressed
	}
	if now.Sub(m.repeatStart) >= 250*time.Millisecond && now.Sub(m.repeatLast) >= 60*time.Millisecond {
		m.repeatLast = now
		pressed |= dir
	}
	return pressed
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

	if pressed&(1<<DeviceIDJoypadUp) != 0 && m.cursor > 0 {
		m.cursor--
	}
	if pressed&(1<<DeviceIDJoypadDown) != 0 && m.cursor < len(items)-1 {
		m.cursor++
	}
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
	if pressed&(1<<DeviceIDJoypadUp) != 0 && m.cursor > 0 {
		m.cursor--
	}
	if pressed&(1<<DeviceIDJoypadDown) != 0 && m.cursor < 1 {
		m.cursor++
	}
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
	m.settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new(v)
	})
	m.setStatus("Saved")
	if m.scraper != nil {
		m.scraper.Nudge()
	}
}

func (m *Menu) saveScreenscraperPassword(v string) {
	m.settings.Update(func(s *Settings) {
		s.ScreenscraperPassword = new(v)
	})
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

	m.drawRow(screen, w, 58, m.cursor == 0, "ScreenScraper Login", user)
	m.drawRow(screen, w, 100, m.cursor == 1, "ScreenScraper Password", pass)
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
		go func() { _ = m.wifi.Scan() }()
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
		go func() { _ = m.wifi.Scan() }()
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

	if pressed&(1<<DeviceIDJoypadUp) != 0 && m.cursor > 0 {
		m.cursor--
		m.scanInterval = 5 * time.Second
	}
	if pressed&(1<<DeviceIDJoypadDown) != 0 && m.cursor < totalRows-1 {
		m.cursor++
		m.scanInterval = 5 * time.Second
	}

	if m.cursor == 0 {
		if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
			target := !st.Powered
			m.scanInterval = 5 * time.Second
			m.lastScanTrig = time.Now()
			go func() {
				if err := m.wifi.SetPowered(target); err == nil && target {
					_ = m.wifi.Scan()
				}
			}()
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
		go func() { _ = m.bt.StartDiscovery() }()
	}
}

func (m *Menu) updateBT(pressed uint32) MenuAction {
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		if m.bt != nil {
			go func() { _ = m.bt.StopDiscovery() }()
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

	if pressed&(1<<DeviceIDJoypadUp) != 0 && m.cursor > 0 {
		m.cursor--
	}
	if pressed&(1<<DeviceIDJoypadDown) != 0 && m.cursor < totalRows-1 {
		m.cursor++
	}

	if m.cursor == 0 {
		if pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
			target := !st.Powered
			go func() {
				if err := m.bt.SetPowered(target); err == nil && target {
					_ = m.bt.StartDiscovery()
				}
			}()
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

// --- Virtual Keyboard (all 95 printable ASCII chars 0x20..0x7E) ---

var oskLayers = [3][][]string{
	// Layer 0: lowercase QWERTY
	{
		{"1", "2", "3", "4", "5", "6", "7", "8", "9", "0"},
		{"q", "w", "e", "r", "t", "y", "u", "i", "o", "p"},
		{"a", "s", "d", "f", "g", "h", "j", "k", "l", "BS"},
		{"SHF", "z", "x", "c", "v", "b", "n", "m", "123", "SPC", "OK"},
	},
	// Layer 1: uppercase QWERTY
	{
		{"1", "2", "3", "4", "5", "6", "7", "8", "9", "0"},
		{"Q", "W", "E", "R", "T", "Y", "U", "I", "O", "P"},
		{"A", "S", "D", "F", "G", "H", "J", "K", "L", "BS"},
		{"shf", "Z", "X", "C", "V", "B", "N", "M", "123", "SPC", "OK"},
	},
	// Layer 2: symbols (covers all remaining printable ASCII symbols)
	{
		{"!", "@", "#", "$", "%", "^", "&", "*", "(", ")"},
		{"-", "_", "=", "+", "[", "]", "{", "}", "\\", "|"},
		{";", ":", "'", "\"", ",", ".", "<", ">", "/", "?"},
		{"`", "~", "abc", "SPC", "BS", "OK"},
	},
}

func (m *Menu) openOSK(req oskRequest) {
	m.oskReq = req
	m.oskText = []rune(req.initial)
	m.oskLayer = 0
	m.oskRow = 1
	m.oskCol = 0
	m.page = menuPageOSK
	m.setStatus(req.status)
}

// clampOSKCursor keeps the row/col within the bounds of the current keyboard layer.
func (m *Menu) clampOSKCursor() {
	rows := oskLayers[m.oskLayer]
	m.oskRow = min(m.oskRow, len(rows)-1)
	m.oskCol = min(m.oskCol, len(rows[m.oskRow])-1)
}

func (m *Menu) updateOSK(pressed uint32) MenuAction {
	// Desktop/simulator physical keyboard support
	for _, r := range ebiten.AppendInputChars(nil) {
		if r >= 0x20 && r <= 0x7E {
			m.oskText = append(m.oskText, r)
			m.oskLastAt = time.Now()
		}
	}
	if inpututil.IsKeyJustPressed(ebiten.KeyBackspace) && len(m.oskText) > 0 {
		m.oskText = m.oskText[:len(m.oskText)-1]
	}

	rows := oskLayers[m.oskLayer]
	if pressed&(1<<DeviceIDJoypadUp) != 0 && m.oskRow > 0 {
		m.oskRow--
	}
	if pressed&(1<<DeviceIDJoypadDown) != 0 && m.oskRow < len(rows)-1 {
		m.oskRow++
	}
	if pressed&(1<<DeviceIDJoypadLeft) != 0 && m.oskCol > 0 {
		m.oskCol--
	}
	if pressed&(1<<DeviceIDJoypadRight) != 0 && m.oskCol < len(rows[m.oskRow])-1 {
		m.oskCol++
	}

	if pressed&(1<<DeviceIDJoypadY) != 0 {
		m.oskLayer = (m.oskLayer + 1) % len(oskLayers)
	}
	m.clampOSKCursor()

	if pressed&(1<<DeviceIDJoypadX) != 0 {
		m.page = m.oskReq.back // X: Cancel
		return MenuActionNone
	}
	if pressed&(1<<DeviceIDJoypadB) != 0 {
		if len(m.oskText) > 0 {
			m.oskText = m.oskText[:len(m.oskText)-1]
		} else {
			m.page = m.oskReq.back
		}
		return MenuActionNone
	}
	if pressed&(1<<DeviceIDJoypadStart) != 0 {
		m.submitOSK()
		return MenuActionNone
	}

	if pressed&(1<<DeviceIDJoypadA) != 0 {
		key := rows[m.oskRow][m.oskCol]
		switch key {
		case "BS":
			if len(m.oskText) > 0 {
				m.oskText = m.oskText[:len(m.oskText)-1]
			}
		case "SPC":
			m.oskText = append(m.oskText, ' ')
			m.oskLastAt = time.Now()
		case "SHF":
			m.oskLayer = 1
		case "shf", "abc":
			m.oskLayer = 0
		case "123":
			m.oskLayer = 2
		case "OK":
			m.submitOSK()
		default:
			for _, r := range key {
				m.oskText = append(m.oskText, r)
				m.oskLastAt = time.Now()
			}
		}
		m.clampOSKCursor()
	}
	return MenuActionNone
}

func (m *Menu) submitOSK() {
	text := string(m.oskText)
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

	if pressed&(1<<DeviceIDJoypadUp) != 0 && m.cursor > 0 {
		m.cursor--
	}
	if pressed&(1<<DeviceIDJoypadDown) != 0 && m.cursor < len(m.gsItems)-1 {
		m.cursor++
	}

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

	if pressed&(1<<DeviceIDJoypadUp) != 0 && m.cursor > 0 {
		m.cursor--
	}
	if pressed&(1<<DeviceIDJoypadDown) != 0 && m.cursor < total-1 {
		m.cursor++
	}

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
	m.drawRow(screen, listW, 58, m.cursor == 0, "Save State", "auto slot")
	for i, s := range m.ssSlots {
		label := fmt.Sprintf("Slot %d", i+1)
		right := "Empty"
		if s.Exists {
			right = s.ModTime.Format("Jan 2 15:04")
		}
		m.drawRow(screen, listW, 58+(i+1)*40, m.cursor == i+1, label, right)
	}

	// Right: MinUI-style preview panel over the selected slot.
	panelX := listW + 4
	panelY := 58
	panelW := w - panelX - 16
	panelH := min(panelW*3/4, h-52-panelY)
	vector.FillRect(screen, float32(panelX), float32(panelY), float32(panelW), float32(panelH), colSurface, false)
	vector.StrokeRect(screen, float32(panelX), float32(panelY), float32(panelW), float32(panelH), 2, colBorder, false)

	slot := m.ssPreviewSlot()
	preview := m.ssPreviewImage()
	if preview != nil {
		b := preview.Bounds()
		scale := min(float64(panelW-12)/float64(b.Dx()), float64(panelH-12)/float64(b.Dy()))
		scaledW := float64(b.Dx()) * scale
		scaledH := float64(b.Dy()) * scale
		opts := &ebiten.DrawImageOptions{}
		opts.Filter = ebiten.FilterNearest
		opts.GeoM.Scale(scale, scale)
		opts.GeoM.Translate(float64(panelX)+(float64(panelW)-scaledW)/2, float64(panelY)+(float64(panelH)-scaledH)/2)
		screen.DrawImage(preview, opts)
	} else if slot < len(m.ssSlots) && m.ssSlots[slot].Exists {
		ebitenutil.DebugPrintAt(screen, "No Preview", panelX+panelW/2-30, panelY+panelH/2-5)
	} else {
		ebitenutil.DebugPrintAt(screen, "Empty Slot", panelX+panelW/2-30, panelY+panelH/2-5)
	}

	// Pagination dots under the preview, MinUI-style.
	dotsY := panelY + panelH + 10
	startX := panelX + panelW/2 - savestateSlotCount*15/2
	for i := range savestateSlotCount {
		c := colBorder
		if i == slot {
			c = colAccent
		}
		vector.FillRect(screen, float32(startX+i*15), float32(dotsY), 6, 6, c, false)
	}
}

// --- Full-Screen MinUI / Allium-Inspired Renderer ---

var (
	colBg       = color.RGBA{16, 16, 20, 255}
	colSurface  = color.RGBA{28, 29, 36, 255}
	colSelected = color.RGBA{48, 72, 112, 255}
	colAccent   = color.RGBA{96, 180, 255, 255}
	colBorder   = color.RGBA{50, 52, 62, 255}
)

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
	txt := strings.Join(parts, "  ")
	ebitenutil.DebugPrintAt(screen, txt, w-len(txt)*6-18, 14)
}

func (m *Menu) drawRow(screen *ebiten.Image, w, y int, selected bool, left, right string) {
	const rowH = 34
	const padX = 16
	bg := colSurface
	if selected {
		bg = colSelected
	}
	vector.FillRect(screen, float32(padX), float32(y), float32(w-padX*2), rowH, bg, false)
	if selected {
		vector.FillRect(screen, float32(padX), float32(y), 4, rowH, colAccent, false)
	}
	ebitenutil.DebugPrintAt(screen, left, padX+12, y+10)
	if right != "" {
		ebitenutil.DebugPrintAt(screen, right, w-padX-12-len(right)*6, y+10)
	}
}

func (m *Menu) drawMain(screen *ebiten.Image, w, h int) {
	items := m.mainItems()
	y := 60
	for i, it := range items {
		m.drawRow(screen, w, y+i*42, i == m.cursor, it.label, it.value)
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
	m.drawRow(screen, w, 58, m.cursor == 0, "Wi-Fi", toggleVal)

	if !st.Powered {
		return
	}
	maxRows := max(1, (h-145)/40)
	start := max(0, m.cursor-maxRows)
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
		m.drawRow(screen, w, 106+(i-start)*40, m.cursor == i+1, n.SSID, right)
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
	m.drawRow(screen, w, 58, m.cursor == 0, "Bluetooth", toggleVal)

	if !st.Powered {
		return
	}
	maxRows := max(1, (h-145)/40)
	start := max(0, m.cursor-maxRows)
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
		m.drawRow(screen, w, 106+(i-start)*40, m.cursor == i+1, d.Name, right)
	}
}

func (m *Menu) drawOSK(screen *ebiten.Image, w, _ int) {
	// Input box: masked prompts hide characters, revealing only the last
	// typed one for 700ms.
	vector.FillRect(screen, 20, 56, float32(w-40), 34, colSurface, false)
	vector.StrokeRect(screen, 20, 56, float32(w-40), 34, 1, colBorder, false)

	var input strings.Builder
	showLast := time.Since(m.oskLastAt) < 700*time.Millisecond
	for i, r := range m.oskText {
		if !m.oskReq.masked || (showLast && i == len(m.oskText)-1) {
			input.WriteRune(r)
		} else {
			input.WriteByte('*')
		}
	}
	input.WriteByte('_')
	ebitenutil.DebugPrintAt(screen, input.String(), 30, 66)

	rows := oskLayers[m.oskLayer]
	startY := 106
	rowH := 42
	for rIdx, row := range rows {
		cols := len(row)
		keyW := (w - 40 - (cols-1)*6) / cols
		for cIdx, label := range row {
			x := 20 + cIdx*(keyW+6)
			y := startY + rIdx*(rowH+6)
			bg := colSurface
			if rIdx == m.oskRow && cIdx == m.oskCol {
				bg = colSelected
			}
			vector.FillRect(screen, float32(x), float32(y), float32(keyW), float32(rowH), bg, false)
			if rIdx == m.oskRow && cIdx == m.oskCol {
				vector.StrokeRect(screen, float32(x), float32(y), float32(keyW), float32(rowH), 2, colAccent, false)
			}
			tx := x + (keyW-len(label)*6)/2
			ebitenutil.DebugPrintAt(screen, label, tx, y+13)
		}
	}
}

func (m *Menu) drawUpdateConfirm(screen *ebiten.Image, w, _ int) {
	info := m.getPendingUpdate()

	msg := "A new testing release is available."
	if info != nil {
		msg = fmt.Sprintf("Testing build ready for %s (%.1f MB)", info.Board, float64(info.AssetSize)/(1024*1024))
	}
	ebitenutil.DebugPrintAt(screen, msg, 20, 64)
	m.drawRow(screen, w, 100, m.cursor == 0, "Install & Reboot", "")
	m.drawRow(screen, w, 142, m.cursor == 1, "Cancel", "")
}

func (m *Menu) drawGameSettings(screen *ebiten.Image, w, h int) {
	if len(m.gsItems) == 0 {
		ebitenutil.DebugPrintAt(screen, "No core options", 20, 64)
		return
	}
	maxRows := max(1, (h-145)/40)
	start := max(0, m.cursor-maxRows)
	for i := start; i < len(m.gsItems) && i-start < maxRows; i++ {
		opt := m.gsItems[i]
		value := choiceLabel(opt, opt.Value)
		if opt.Value != opt.Default {
			value += " *"
		}
		m.drawRow(screen, w, 58+(i-start)*40, m.cursor == i, opt.Label, value)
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
