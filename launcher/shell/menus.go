// menus.go owns the system menu: the full-screen list of stack the launcher
// and the paused game navigate. A menu page is a List plus the page's own
// update and draw behaviour, so the Menu itself only routes between stack and
// the one dialog that may be up. The menus map names every page in order.
package shell

import (
	"errors"
	"fmt"
	"image"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/util"

	"github.com/hajimehoshi/ebiten/v2"
)

// Signal reports a menu transition that leaves the overlay: the shell resumes
// the game, quits it, or powers off.
type Signal int

const (
	signalNone Signal = iota
	SignalClose
	SignalQuitGame
	SignalPoweroff
	// SignalDiscSwapped closes the menu after a tray change so the shell can
	// show the swap notice over the resumed game.
	SignalDiscSwapped
)

// menuPage identifies one full-screen menu page.
type menuPage int

const (
	pageMain menuPage = iota
	pageOptions
	pageWiFi
	pageBT
	pageGameSettings
	pageEffects
	pageScreenScraper
	pageInterface
	pageKeyTest
	pageCount
)

// menuPageDef is one entry of the menus map: the page's list and the code that
// runs its input and its drawing.
type menuPageDef struct {
	title string
	// empty is the line a page shows when it has no rows (an unavailable
	// radio, a core exposing no options).
	empty string
	// update routes one input poll through the page and returns the signal
	// that leaves the menu.
	update func(m *Menu, pressed uint32) Signal
	// back reports whether this poll asked to leave the page (B, or the key
	// tester's Start+Select). The menu pops to the parent page when it does.
	// Pages that poll through subpage already handle B themselves.
	back func(m *Menu, pressed uint32) bool
	// items rebuilds the page's rows for the current moment.
	items func(m *Menu) []row
	// draw paints anything the page adds around its rows.
	draw func(m *Menu, dst *ebiten.Image, content image.Rectangle)
	// hints is the footer while the page is focused; nil falls back to Select/Back.
	hints func(m *Menu) []barItem
}

// menus is every menu page, keyed by its id. The order is the page's position
// in the navigation stack, so a page's id is also its stack index.
var menus = [...]menuPageDef{
	pageMain: {
		title:  "System menu",
		update: (*Menu).updateMain,
		items:  (*Menu).mainItems,
		hints:  (*Menu).mainHints,
	},
	pageOptions: {
		title:  "Options",
		update: (*Menu).updateOptions,
		items:  (*Menu).optionsItems,
	},
	pageWiFi: {
		title:  "Wi-Fi",
		empty:  "Wi-Fi unavailable",
		update: (*Menu).updateWiFi,
		items:  (*Menu).wifiPageItems,
		hints: func(*Menu) []barItem {
			return []barItem{{Badge: "A", Text: "Select"}, {Badge: "X", Text: "Forget"}, {Badge: "B", Text: "Back"}}
		},
	},
	pageBT: {
		title:  "Bluetooth",
		empty:  "Bluetooth unavailable",
		update: (*Menu).updateBT,
		items:  (*Menu).btPageItems,
		hints: func(*Menu) []barItem {
			return []barItem{{Badge: "A", Text: "Select"}, {Badge: "X", Text: "Unpair"}, {Badge: "B", Text: "Back"}}
		},
	},
	pageGameSettings: {
		title:  "Emulation",
		empty:  "No core options",
		update: (*Menu).updateGameSettings,
		items:  func(m *Menu) []row { return coreOptionItems(m.opt) },
		hints:  func(*Menu) []barItem { return []barItem{{Badge: "X", Text: "Default"}, {Badge: "B", Text: "Back"}} },
	},
	pageEffects: {
		title:  "Effects",
		empty:  "No effects available",
		update: (*Menu).updateEffects,
		items:  func(m *Menu) []row { return coreOptionItems(m.opt) },
		hints:  func(*Menu) []barItem { return []barItem{{Badge: "B", Text: "Back"}} },
	},
	pageScreenScraper: {
		title:  "ScreenScraper",
		empty:  "ScreenScraper unavailable",
		update: (*Menu).updateScreenScraper,
		items:  (*Menu).screenScraperItems,
		hints:  func(*Menu) []barItem { return []barItem{{Badge: "A", Text: "Edit"}, {Badge: "B", Text: "Back"}} },
	},
	pageInterface: {
		title:  "Interface",
		update: (*Menu).updateInterface,
		items:  (*Menu).interfaceItems,
		hints:  func(*Menu) []barItem { return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Back"}} },
	},
	pageKeyTest: {
		title: "Key tester",
		back: func(_ *Menu, pressed uint32) bool {
			return pressed&(1<<platform.DeviceIDJoypadStart) != 0 && pressed&(1<<platform.DeviceIDJoypadSelect) != 0
		},
		items: func(*Menu) []row { return nil },
		draw:  (*Menu).drawKeyTest,
		hints: func(*Menu) []barItem { return []barItem{{Badge: "START+SELECT", Text: "Quit"}} },
	},
}

// Menu is the single context-aware overlay for both system and in-game
// settings: a full-screen list over the dimmed launcher or paused game frame.
type Menu struct {
	audio *platform.Audio
	input *platform.InputService
	video *platform.Video
	wifi  platform.WiFiBackend
	bt    platform.BluetoothBackend

	// mask is the frame's button state, handed over by the shell's input
	// arbiter in Update. The menu never derives it from the input service: the
	// arbiter owns edge detection and the published masks.
	mask uint32

	// OnRestart restarts the device through the launcher's clean path.
	OnRestart func()

	// run exposes the running session: core options, video effects, savestates
	// and the disc tray. nopRun stands in while no game runs.
	run runBackend

	// The running game drives the savestate strip through its Saves list,
	// refreshed on open and after each edit. ssSlot is the previewed slot.
	ssGame game.Game
	ssImgs map[int]*ebiten.Image
	ssSlot int

	// ssCompact latches a deleted slot: the stack renumbers its survivors only
	// when the user leaves the menu, so the hole stays visible while deleting.
	ssCompact bool

	// settings and scraper back the ScreenScraper account page; nil until bound.
	settings *platform.SettingsStore
	scraper  *game.Scraper
	sfx      *SoundEffects

	open   bool
	inGame bool
	stack

	// wifiScan paces the Wi-Fi page's background scans.
	wifiScan platform.WiFiScanPolicy

	// Async status state
	mu     sync.Mutex
	status string
	busy   bool

	// upd owns the interactive OTA flow; the update page renders it.
	upd Updater

	// dispatch hands results from background workers to the Update goroutine.
	dispatch Dispatcher

	// dlg is the one dialog a menu page may have open above it: the save
	// prompt, the disc tray, the OTA confirmation or a text prompt.
	dlg *Dialog

	// opt is the open core-option page's snapshot and help-scroll clock. Only
	// one option page is ever up, and entering one takes a fresh snapshot.
	opt   []game.CoreOption
	optAt time.Time

	// The Emulation page's staged edits. The Effects page applies live and
	// leaves them zero.
	draft map[string]string

	// discSwapped is the zero-based tray index inserted by the last swap.
	discSwapped int

	// installing locks the menu on the OTA progress dialog until the reboot.
	installing bool
}

// runBackend is everything the menu asks of the game it is paused over: core
// options, video effects, savestates and the disc tray. game.GameSession
// implements all of it; nopRun stands in while the launcher is up.
type runBackend interface {
	Options() []game.CoreOption
	ApplyOptions(values map[string]string, scope game.CoreOptionScope) error
	EffectOptions() []game.CoreOption
	SetEffect(key, value string)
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
	DiskCount() int
	CurrentDisk() int
	SwapDisk(index int) error
}

// BindRun binds the session the menu is paused over; nil restores the no-op backend.
func (m *Menu) BindRun(r runBackend) {
	if r == nil {
		r = nopRun{}
	}
	m.run = r
}

var errNoGameBackend = errors.New("no game running")

// nopRun keeps every game-backed page inert while the launcher is up: no
// options, no slots, an empty tray, and every write refused.
type nopRun struct{}

func (nopRun) Options() []game.CoreOption                                 { return nil }
func (nopRun) ApplyOptions(map[string]string, game.CoreOptionScope) error { return nil }
func (nopRun) EffectOptions() []game.CoreOption                           { return nil }
func (nopRun) SetEffect(string, string)                                   {}
func (nopRun) Game() game.Game                                            { return game.Game{} }
func (nopRun) SaveStateSlot(int) error                                    { return errNoGameBackend }
func (nopRun) ActiveStateSlot() int                                       { return 0 }
func (nopRun) Slots() []game.Save                                         { return nil }
func (nopRun) LoadState(int) error                                        { return errNoGameBackend }
func (nopRun) DeleteState(int) error                                      { return errNoGameBackend }
func (nopRun) CompactSlots() error                                        { return nil }
func (nopRun) DiskCount() int                                             { return 0 }
func (nopRun) CurrentDisk() int                                           { return 0 }
func (nopRun) SwapDisk(int) error                                         { return errNoGameBackend }

// hdmiConnected reports whether the launcher is driving a TV output. The
// volume row is for that case only: on the handheld the rocker is always in
// reach, so a volume row would duplicate it.
func (m *Menu) hdmiConnected() bool {
	return m.video != nil && m.video.HDMI()
}

// NewMenu constructs the unified menu controller.
func NewMenu(audio *platform.Audio, input *platform.InputService, video *platform.Video, wifi platform.WiFiBackend, bt platform.BluetoothBackend, settings *platform.SettingsStore, scraper *game.Scraper, sounds *SoundEffects, newUpdater func(onMain func(fn func()), setStatus func(string), setBusy func(bool)) Updater) *Menu {
	titles := make([]string, pageCount)
	for i := range menus {
		titles[i] = menus[i].title
	}
	m := &Menu{
		audio:    audio,
		input:    input,
		video:    video,
		wifi:     wifi,
		bt:       bt,
		settings: settings,
		scraper:  scraper,
		sfx:      sounds,
		run:      nopRun{},
		stack:    newStack(titles...),
		dispatch: NewDispatcher(),
	}
	if newUpdater != nil {
		m.upd = newUpdater(m.dispatch.Post, m.setStatus, m.setBusy)
	}
	return m
}

// IsOpen reports whether the menu is currently active.
func (m *Menu) IsOpen() bool { return m.open }

// Open activates the menu for the current context.
func (m *Menu) Open(inGame bool, title string) {
	m.open = true
	m.inGame = inGame
	if title == "" {
		title = "System menu"
	}
	m.ResetAll(int(pageMain))
	m.pages[pageMain].title = title
	m.dlg = nil
	m.ssSlot = -1
	m.setStatus("")

	if inGame {
		m.refreshSavestates()
		// The Save entry opens on the shortcut's target slot, the first empty
		// one after the newest state.
		m.ssSlot = m.run.ActiveStateSlot()
	}
	if m.wifi != nil {
		m.wifi.PrewarmScan()
	}
}

// Close deactivates the menu and stops any active Bluetooth discovery.
func (m *Menu) Close() {
	if m.page == int(pageBT) && m.bt != nil {
		m.bt.StopDiscoveryAsync()
	}
	// Deleting a state leaves a hole while the menu is open, so the user sees
	// which state went away. Quitting the menu closes the gap.
	if m.ssCompact {
		if err := m.run.CompactSlots(); err != nil {
			m.setStatus("Renumber failed: " + err.Error())
		}
	}
	m.ssCompact = false
	// Leaving the menu drops staged option edits: the running core only ever
	// receives values the user explicitly saved.
	m.draft = nil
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

// enterPage pushes the current page for B to unwind to.
func (m *Menu) enterPage(p menuPage) {
	m.Enter(int(p))
	m.setStatus("")
}

// backToParent pops to the page that opened the current one.
func (m *Menu) backToParent() {
	m.sfx.PlayBack()
	m.Back(int(pageMain))
	m.setStatus("")
}

// persistSetting saves one settings mutation; the radio backends apply the power toggle themselves.
func (m *Menu) persistSetting(update func(*platform.Settings)) {
	if m.settings == nil {
		return
	}
	_ = m.settings.Update(update)
}

// Update advances menu navigation, background scanning, and async actions.
// pressed is this frame's edge-detected buttons from the shell's input arbiter.
func (m *Menu) Update(pressed uint32) Signal {
	m.dispatch.Drain()
	m.mask = pressed
	if !m.open {
		return signalNone
	}
	if m.page == int(pageWiFi) {
		m.wifiScan.Tick(m.wifi)
	}
	// A dialog owns input before the page underneath.
	if m.dlg != nil {
		return m.updateDialog(pressed)
	}
	if def := menus[m.page]; def.back != nil && def.back(m, pressed) {
		m.backToParent()
		return signalNone
	}
	if def := menus[m.page]; def.update != nil {
		return def.update(m, pressed)
	}
	return signalNone
}

// --- Main page ---

// volumeItem builds the context-aware volume row on the 0-10 scale.
func (m *Menu) volumeItem() row {
	level := 0
	if m.audio != nil {
		level = m.audio.VolumeLevel()
	}
	return row{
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
// list adds game-specific commands; the launcher keeps its system stack.
func (m *Menu) mainItems() []row {
	if m.inGame {
		items := []row{
			{name: "Continue", open: func() Signal { m.sfx.PlayBack(); m.Close(); return SignalClose }},
			{
				name:    "Save",
				open:    func() Signal { m.saveSlot(m.ssSlot); return signalNone },
				cycle:   func(dir int) { m.stepSlot(dir, true) },
				aux:     func() { m.deleteState(m.ssSlot) },
				focus:   func() { m.ssSlot = m.run.ActiveStateSlot() },
				preview: func(dst *ebiten.Image, r image.Rectangle) { m.drawSlotPreview(dst, r, true) },
				hints:   []barItem{{Badge: "A", Text: "Save"}, {Badge: "X", Text: "Delete"}, {Badge: "B", Text: "Resume"}},
			},
			{
				name:    "Load",
				open:    func() Signal { return m.loadSlot(m.ssSlot) },
				cycle:   func(dir int) { m.stepSlot(dir, false) },
				aux:     func() { m.deleteState(m.ssSlot) },
				focus:   m.focusNewestState,
				preview: func(dst *ebiten.Image, r image.Rectangle) { m.drawSlotPreview(dst, r, false) },
				hints:   []barItem{{Badge: "A", Text: "Load"}, {Badge: "X", Text: "Delete"}, {Badge: "B", Text: "Resume"}},
			},
		}
		if m.hdmiConnected() {
			items = append(items, m.volumeItem())
		}
		items = append(items, row{name: "Options", open: func() Signal { m.enterPage(pageOptions); return signalNone }})
		// Multi-disc games get a tray entry before Quit.
		if n := m.diskCount(); n > 1 {
			items = append(items, row{
				name:  "Switch disc",
				value: fmt.Sprintf("%d/%d", m.currentDisk(n)+1, n),
				open:  func() Signal { m.sfx.PlayEnter(); m.openTray(); return signalNone },
			})
		}
		return append(items, row{
			name:        "Quit",
			destructive: true,
			open:        func() Signal { m.sfx.PlayBack(); m.Close(); return SignalQuitGame },
		})
	}

	items := []row{
		{name: "Wi-Fi", value: m.wifiValue(), open: func() Signal { m.openWiFi(); return signalNone }},
		{name: "Bluetooth", value: m.bluetoothValue(), open: func() Signal { m.openBT(); return signalNone }},
		{name: "Interface", open: func() Signal { m.enterPage(pageInterface); return signalNone }},
		{name: "Check for updates", open: func() Signal { m.sfx.PlayEnter(); m.startUpdateCheck(); return signalNone }},
		{name: "Power off", destructive: true, open: func() Signal { m.sfx.PlayBack(); m.Close(); return SignalPoweroff }},
	}
	if m.hdmiConnected() {
		// Keep the TV-only entry next to the other system settings, ahead of
		// the terminal actions.
		items = append(items[:len(items)-1], append([]row{m.volumeItem()}, items[len(items)-1:]...)...)
	}
	return items
}

// mainHints is the main page footer: the focused row's hints in-game, Select/Back otherwise.
func (m *Menu) mainHints() []barItem {
	if m.inGame {
		if h := m.Cur().FocusedHints(); h != nil {
			return h
		}
		return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Resume"}}
	}
	return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Back"}}
}

func (m *Menu) updateMain(pressed uint32) Signal {
	if m.isBusy() {
		return signalNone
	}
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		m.sfx.PlayBack()
		m.Close()
		return SignalClose
	}

	l := m.Cur()
	l.SetItems(m.mainItems())
	ev, moved := l.Update(pressed)
	if moved {
		m.sfx.PlayNav()
		if it := l.Selected(); it.focus != nil {
			it.focus()
		}
	}
	return runRow(l.Selected(), ev)
}

// --- Wi-Fi and Bluetooth stack ---

// openWiFi enters the Wi-Fi page and kicks a scan when the radio is on.
func (m *Menu) openWiFi() {
	m.enterPage(pageWiFi)
	m.wifiScan.Reset()
	if m.wifi != nil && m.wifi.State().Powered {
		m.wifiScan.Kick()
		m.wifi.ScanAsync()
	}
}

func (m *Menu) openBT() {
	m.enterPage(pageBT)
	if m.bt != nil && m.bt.State().Powered {
		m.bt.StartDiscoveryAsync()
	}
}

// powerToggleItem builds the pinned first row of a radio page: the radio's name
// with its power state, noting an active scan.
func powerToggleItem(label string, powered, scanning bool) row {
	value := "Off"
	if powered {
		value = "On"
		if scanning {
			value = "On (scanning...)"
		}
	}
	return row{name: label, value: value, fixed: true}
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
		return st.ConnectedSSID
	case st.Powered:
		return "On"
	}
	return "Off"
}

// wifiPageItems builds the Wi-Fi rows: the power toggle pinned on top, then one
// row per discovered network while powered.
func (m *Menu) wifiPageItems() []row {
	if m.wifi == nil {
		return nil
	}
	st := m.wifi.State()
	items := []row{powerToggleItem("Wi-Fi", st.Powered, st.Scanning)}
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
		items = append(items, row{name: n.SSID, value: right, valueIcons: icons})
	}
	return items
}

func (m *Menu) updateWiFi(pressed uint32) Signal {
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		m.backToParent()
		return signalNone
	}
	if m.wifi == nil {
		return signalNone
	}

	st := m.wifi.State()
	l := m.Cur()
	l.SetItems(m.wifiPageItems())
	ev, moved := l.Update(pressed)
	if moved {
		m.wifiScan.Reset() // moved off the idle window: rescan soon
	}
	cur := l.Cursor()

	if cur == 0 {
		if ev == listConfirm || ev == listLeft || ev == listRight {
			target := !st.Powered
			m.wifiScan.Reset()
			m.wifiScan.Kick()
			m.persistSetting(func(cfg *platform.Settings) { cfg.WiFiEnabled = new(target) })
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
			m.askPassword(net, "")
		}
	}
	return signalNone
}

// askPassword raises the keyboard prompt for joining a Wi-Fi network.
func (m *Menu) askPassword(net platform.WiFiNetwork, status string) {
	m.dlg = NewDialog("", "").WithField(&oskInput{
		heading: "Password: " + net.SSID,
		masked:  true,
		status:  status,
		submit: func(pass string) {
			m.connectWiFi(net, pass)
		},
	})
	m.setStatus(m.dlg.field.status)
}

func (m *Menu) connectWiFi(net platform.WiFiNetwork, passphrase string) {
	m.setStatus("")
	go platform.ConnectNetwork(m.wifi, net, passphrase, func() {
		m.dispatch.Post(func() { m.askPassword(net, "Wrong passphrase") })
	})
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

// btPageItems builds the Bluetooth rows: the power toggle pinned on top, then
// one row per discovered device while powered.
func (m *Menu) btPageItems() []row {
	if m.bt == nil {
		return nil
	}
	st := m.bt.State()
	items := []row{powerToggleItem("Bluetooth", st.Powered, st.Discovering)}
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
		items = append(items, row{name: d.Name, value: right})
	}
	return items
}

func (m *Menu) updateBT(pressed uint32) Signal {
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		if m.bt != nil {
			m.bt.StopDiscoveryAsync()
		}
		m.backToParent()
		return signalNone
	}
	if m.bt == nil {
		return signalNone
	}

	st := m.bt.State()
	l := m.Cur()
	l.SetItems(m.btPageItems())
	ev, _ := l.Update(pressed)
	cur := l.Cursor()

	if cur == 0 {
		if ev == listConfirm || ev == listLeft || ev == listRight {
			target := !st.Powered
			m.persistSetting(func(cfg *platform.Settings) { cfg.BluetoothEnabled = new(target) })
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

// --- Save states ---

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
	idx := max(0, indexOf(positions, m.ssSlot))
	m.ssSlot = positions[(idx+dir+len(positions))%len(positions)]
	m.sfx.PlayNav()
}

// saveSlot writes into the previewed slot, asking before overwriting.
func (m *Menu) saveSlot(slot int) {
	if _, exists := m.ssGame.Save(slot); exists {
		m.askOverwrite(slot)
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
	if err := m.run.LoadState(slot); err != nil {
		m.setStatus("Load failed: " + err.Error())
		return signalNone
	}
	m.Close()
	return SignalClose
}

// saveState writes the current state into the given slot and refreshes the preview so the new thumbnail shows.
func (m *Menu) saveState(slot int) {
	if err := m.run.SaveStateSlot(slot); err != nil {
		m.setStatus("Save failed: " + err.Error())
	} else {
		m.setStatus(fmt.Sprintf("Saved state slot %d", slot+1))
	}
	m.refreshSavestates()
	m.ssSlot = slot
}

// askOverwrite raises the savestate overwrite confirmation.
func (m *Menu) askOverwrite(slot int) {
	m.ssSlot = slot
	m.dlg = NewDialog("Overwrite save?", fmt.Sprintf("Slot %d already has a save state.", slot+1), "Overwrite", "Cancel")
	m.dlg.onAnswer = func(choice int, ev DialogEvent) {
		if ev == DialogConfirmed && choice == 0 {
			m.saveState(slot)
		}
	}
	m.sfx.PlayNav()
}

// PromptOverwriteSave asks whether to overwrite an occupied slot, resuming the
// game once the prompt is answered. Used by the shortcut save action.
func (m *Menu) PromptOverwriteSave(slot int) { m.askOverwrite(slot) }

// PromptLoadState asks whether to restore a slot, warning that the current
// progress is lost, and resumes the game once the prompt is answered.
func (m *Menu) PromptLoadState(slot int) {
	m.ssSlot = slot
	m.dlg = NewDialog("Load save state?",
		fmt.Sprintf("Slot %d will replace the current game.\nProgress since it was saved will be lost.", slot+1),
		"Load", "Cancel")
	m.dlg.onAnswer = func(choice int, ev DialogEvent) {
		if ev != DialogConfirmed || choice != 0 {
			return
		}
		if err := m.run.LoadState(slot); err == nil {
			m.Close()
		} else {
			m.setStatus("Load failed: " + err.Error())
		}
	}
}

// afterDialog runs the behaviour a page's dialog implies once it closes: the
// disc tray swaps on A, the save-scope prompt applies or discards the draft.
func (m *Menu) afterDialog(d *Dialog, choice int, ev DialogEvent) Signal {
	switch d.action {
	case dialogTray:
		return m.finishTray(choice, ev)
	case dialogSaveScope:
		m.finishScope(d, choice, ev)
	}
	return signalNone
}

// finishTray applies the tray dialog's answer: A inserts the focused disc and
// resumes, anything else backs out without changing discs.
func (m *Menu) finishTray(choice int, ev DialogEvent) Signal {
	if ev != DialogConfirmed {
		return signalNone
	}
	n := m.diskCount()
	if n <= 1 {
		return signalNone
	}
	disc := min(max(0, choice), n-1)
	inserted := disc != m.run.CurrentDisk()
	if inserted {
		if err := m.run.SwapDisk(disc); err != nil {
			m.setStatus("Disc change failed: " + err.Error())
			return signalNone
		}
		m.sfx.PlayEnter()
		m.discSwapped = disc
	}
	m.Close()
	if inserted {
		return SignalDiscSwapped
	}
	return SignalClose
}

// finishScope applies the staged core options for the chosen scope, or drops
// them when the prompt is cancelled.
func (m *Menu) finishScope(d *Dialog, choice int, ev DialogEvent) {
	if ev != DialogConfirmed {
		m.draft = nil
		m.sfx.PlayBack()
		m.backToParent()
		m.setStatus("Changes discarded")
		return
	}
	scope := game.CoreOptionsForGame
	status := "Saved for this game"
	if choice == 1 {
		scope = game.CoreOptionsForCore
		status = "Saved for this core"
	}
	if err := m.run.ApplyOptions(m.draft, scope); err != nil {
		// Keep the prompt up so the failure is readable and the draft is not lost.
		m.setStatus("Save failed: " + err.Error())
		d.sel = choice
		m.dlg = d
		return
	}
	m.draft = nil
	m.sfx.PlayEnter()
	m.backToParent()
	m.setStatus(status)
}

// deleteState removes the given savestate slot and refreshes the strip.
func (m *Menu) deleteState(slot int) {
	if _, exists := m.ssGame.Save(slot); !exists {
		m.setStatus("No save to delete")
		return
	}
	if err := m.run.DeleteState(slot); err != nil {
		m.setStatus("Delete failed: " + err.Error())
	} else {
		m.setStatus(fmt.Sprintf("Deleted slot %d", slot+1))
		m.ssCompact = true
	}
	m.refreshSavestates()
	m.ssSlot = game.PreviousSlot(m.ssGame.Saves, slot)
}

// refreshSavestates re-snapshots the slots and clears cached thumbnails.
func (m *Menu) refreshSavestates() {
	m.ssGame.Saves = m.run.Slots()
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

// drawSlotPreview paints the focused save-state slot beside the menu:
// thumbnail (or an empty-slot plaque), caption and slot dots.
func (m *Menu) drawSlotPreview(dst *ebiten.Image, content image.Rectangle, save bool) {
	const (
		thumbW = 256
		thumbH = 176
	)
	r := image.Rect(content.Max.X-thumbW, content.Min.Y, content.Max.X, content.Min.Y+thumbH)

	positions := m.slotPositions(save)
	idx := indexOf(positions, m.ssSlot)
	if idx < 0 {
		DrawText(dst, "No saves found", float64(r.Min.X), float64(vcenterY(r.Min.Y, r.Dy(), textBody, weightRegular)),
			TextOptions{Size: textBody, Color: theme.textMuted})
		return
	}

	caption := fmt.Sprintf("Slot %d · Empty", m.ssSlot+1)
	if info, exists := m.ssGame.Save(m.ssSlot); exists {
		caption = fmt.Sprintf("Slot %d · %s ago", m.ssSlot+1, util.DescribeAge(time.Since(info.ModTime)))
	}
	// A slot with no thumbnail still occupies the card's box, so the preview
	// keeps its geometry and the caption reads as the title.
	drawMedia(dst, r, Media{Image: m.stateThumb(m.ssSlot)}, caption, "", true)
	drawPageDots(dst, (r.Min.X+r.Max.X)/2, r.Max.Y+12, len(positions), idx)
}

// --- Options page ---

// optionsItems is the in-game Options page: the system toggles plus the two
// settings stack the pause menu offers.
func (m *Menu) optionsItems() []row {
	return []row{
		{name: "Wi-Fi", value: m.wifiValue(), open: func() Signal { m.openWiFi(); return signalNone }},
		{name: "Bluetooth", value: m.bluetoothValue(), open: func() Signal { m.openBT(); return signalNone }},
		{name: "Emulation", open: func() Signal { m.enterGameSettings(); return signalNone }},
		{name: "Effects", open: func() Signal { m.enterEffects(); return signalNone }},
	}
}

func (m *Menu) updateOptions(pressed uint32) Signal {
	return m.subpage(pressed, m.optionsItems())
}

// subpage polls a page that only lists rows: B backs out to the page that
// opened it, anything else runs the focused row's behaviour.
func (m *Menu) subpage(pressed uint32, items []row) Signal {
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		m.backToParent()
		return signalNone
	}
	l := m.Cur()
	l.SetItems(items)
	ev, moved := l.Update(pressed)
	if moved {
		m.sfx.PlayNav()
	}
	return runRow(l.Selected(), ev)
}

// --- Interface page ---

func (m *Menu) toggleInterfaceSounds() {
	if m.settings == nil {
		return
	}
	next := !m.settings.Snapshot().SoundsEnabled()
	_ = m.settings.Update(func(cfg *platform.Settings) { cfg.InterfaceSounds = &next })
	m.sfx.PlayNav()
}

// interfaceItems builds the Interface page rows.
func (m *Menu) interfaceItems() []row {
	soundsVal := "On"
	if m.settings != nil && !m.settings.Snapshot().SoundsEnabled() {
		soundsVal = "Off"
	}
	return []row{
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
	return m.subpage(pressed, m.interfaceItems())
}

// --- ScreenScraper account page ---

func (m *Menu) enterScreenScraper() {
	if m.settings == nil {
		m.setStatus("ScreenScraper unavailable")
		return
	}
	m.enterPage(pageScreenScraper)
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
func (m *Menu) screenScraperItems() []row {
	if m.settings == nil {
		return nil
	}
	st := m.settings.Snapshot()
	pass := "Not set"
	if p := util.ValueOr(st.ScreenscraperPassword, ""); p != "" {
		pass = strings.Repeat("*", min(len(p), 20))
	}
	return []row{
		{name: "Login", value: util.ValueOr(st.ScreenscraperUser, "Not set"),
			open: func() Signal { m.askScraperCredential(false); return signalNone }},
		{name: "Password", value: pass,
			open: func() Signal { m.askScraperCredential(true); return signalNone }},
	}
}

func (m *Menu) updateScreenScraper(pressed uint32) Signal {
	return m.subpage(pressed, m.screenScraperItems())
}

// askScraperCredential opens the keyboard for one credential. The field starts
// empty — the stored value is never prefilled — and the prompt reports whether
// something is already stored.
func (m *Menu) askScraperCredential(password bool) {
	st := m.settings.Snapshot()
	field, stored := "Login", st.ScreenscraperUser
	set := func(cfg *platform.Settings, v string) { cfg.ScreenscraperUser = stringPtr(v) }
	if password {
		field, stored = "Password", st.ScreenscraperPassword
		set = func(cfg *platform.Settings, v string) { cfg.ScreenscraperPassword = stringPtr(v) }
	}
	// The keyboard has no masked-field prefill, so it says in words whether a
	// value is stored instead of reproducing it.
	state := "not set"
	if stored != nil && *stored != "" {
		state = "set"
	}
	m.dlg = NewDialog("", "").WithField(&oskInput{
		heading: "ScreenScraper " + strings.ToLower(field),
		hint:    field + " is " + state + " · type to replace it",
		masked:  password,
		submit: func(v string) {
			m.saveScraperSecret(func(cfg *platform.Settings) { set(cfg, v) })
		},
	})
	m.setStatus(m.dlg.field.status)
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

// --- Game.CoreOption stack ---
// The Emulation page (the running core's options, edited as a draft saved
// through the scope prompt) and the Effects page (the session's video effects,
// applied live) share the option mechanics.

// enterOptionList snapshots items and opens page, or reports the empty state
// through the page's status line.
func (m *Menu) enterOptionList(p menuPage, items []game.CoreOption, empty string) {
	if len(items) == 0 {
		m.setStatus(empty)
		return
	}
	m.opt = items
	m.optAt = time.Now()
	m.draft = nil
	m.enterPage(p)
}

func (m *Menu) enterGameSettings() {
	m.enterOptionList(pageGameSettings, m.run.Options(), "No core options")
}

// coreOptionItems converts core-option snapshots into list rows; a value that
// differs from the core default gets the " *" modified marker.
func coreOptionItems(items []game.CoreOption) []row {
	out := make([]row, len(items))
	for i, opt := range items {
		value := choiceLabel(opt, opt.Value)
		if opt.Value != opt.Default {
			value += " *"
		}
		out[i] = row{name: opt.Label, value: value}
	}
	return out
}

// pollOptionList polls the option page's rebuilt rows. A cursor move restarts
// the help scroll.
func (m *Menu) pollOptionList(pressed uint32) (l *Page, ok bool) {
	l = m.Cur()
	l.SetItems(coreOptionItems(m.opt))
	_, moved := l.Update(pressed)
	if pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		m.backToParent()
		return nil, false
	}
	if moved {
		m.optAt = time.Now()
	}
	return l, true
}

// updateGameSettings edits a local draft. Values only reach the running core
// when the user saves them from the scope prompt.
func (m *Menu) updateGameSettings(pressed uint32) Signal {
	if len(m.draft) > 0 && pressed&(1<<platform.DeviceIDJoypadB) != 0 {
		m.dlg = NewDialog("Save settings",
			"Apply these settings to this game only, or always for this core?\nAlways applies to every game and system using this emulator.",
			"This game", "Always")
		m.dlg.action = dialogSaveScope
		m.sfx.PlayEnter()
		return signalNone
	}

	l, ok := m.pollOptionList(pressed)
	if !ok || len(m.opt) == 0 {
		return signalNone
	}

	cur := l.Cursor()
	opt := m.opt[cur]
	if pressed&(1<<platform.DeviceIDJoypadX) != 0 {
		if opt.Value != opt.Default {
			m.setDraftOption(cur, opt.Default)
		}
		return signalNone
	}
	// A cycles forward like ◀▶; Start deliberately does not.
	if next, ok := nextOptionValue(opt, pressed); ok {
		m.setDraftOption(cur, next)
	}
	return signalNone
}

// setDraftOption stages one value without touching the running core.
func (m *Menu) setDraftOption(index int, value string) {
	if index < 0 || index >= len(m.opt) {
		return
	}
	if m.draft == nil {
		m.draft = make(map[string]string)
	}
	m.draft[m.opt[index].Key] = value
	m.opt[index].Value = value
}

func (m *Menu) enterEffects() {
	m.enterOptionList(pageEffects, m.run.EffectOptions(), "No effects available")
}

func (m *Menu) updateEffects(pressed uint32) Signal {
	l, ok := m.pollOptionList(pressed)
	if !ok || len(m.opt) == 0 {
		return signalNone
	}

	cur := l.Cursor()
	opt := m.opt[cur]
	if next, ok := nextOptionValue(opt, pressed); ok {
		m.run.SetEffect(opt.Key, next)
		// The row set changes with the mode, so rebuild the snapshot.
		m.opt = m.run.EffectOptions()
		l.SetItems(coreOptionItems(m.opt))
	}
	return signalNone
}

// optionHelp is the help band an option page reserves under its rows.
func (m *Menu) optionHelp(l *Page) TextBlock {
	desc := ""
	if cur := l.Cursor(); cur >= 0 && cur < len(m.opt) {
		desc = m.opt[cur].Description
	}
	if desc == "" {
		return TextBlock{}
	}
	if desc != l.footer.Text {
		m.optAt = time.Now()
	}
	return TextBlock{Text: desc, AutoScroll: true, Since: m.optAt}
}

// --- Disc tray ---

// diskCount returns the running core's disc count, 0 when it exposes none.
func (m *Menu) diskCount() int { return max(0, m.run.DiskCount()) }

// currentDisk clamps the inserted disc index to the available discs.
func (m *Menu) currentDisk(n int) int {
	if n <= 0 {
		return 0
	}
	return min(max(0, m.run.CurrentDisk()), n-1)
}

// openTray opens the disc tray picker as a dialog over the main page.
func (m *Menu) openTray() {
	n := m.diskCount()
	if n <= 1 {
		m.setStatus("No disc changes available")
		return
	}
	m.dlg = NewDialog("Switch disc", "", diskLabels(m.diskCount(), m.currentDisk(n))...)
	m.dlg.sel = m.currentDisk(n)
	m.dlg.action = dialogTray
}

// diskLabels builds the disc-tray actions, the inserted disc marked.
func diskLabels(n, current int) []string {
	labels := make([]string, n)
	for i := range n {
		labels[i] = fmt.Sprintf("Disc %d", i+1)
		if i == current {
			labels[i] += " · Inserted"
		}
	}
	return labels
}

// SwappedDisc returns the 1-based disc inserted by the last tray change.
func (m *Menu) SwappedDisc() int { return m.discSwapped + 1 }

// --- System update ---

func (m *Menu) startUpdateCheck() {
	if m.upd == nil {
		m.setStatus("Updates unavailable")
		return
	}
	m.setBusy(true)
	m.upd.Check(func() {
		m.dlg = NewDialog("System update", "", "Install & reboot", "Cancel")
		m.dlg.onAnswer = func(choice int, ev DialogEvent) {
			if ev != DialogConfirmed || choice != 0 {
				return
			}
			if m.upd.Pending() == nil {
				return
			}
			m.setBusy(true)
			m.installing = true
			m.dlg = NewDialog("Updating system", "", "")
			m.upd.Apply(
				func() {},
				func(err error) {
					m.installing = false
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
	})
}

// --- Dialog routing ---

// updateDialog routes one input poll through the open dialog and runs its
// answer when it closes. An install in flight locks input until the reboot.
func (m *Menu) updateDialog(pressed uint32) Signal {
	if m.installing {
		return signalNone
	}
	d := m.dlg
	ev := d.Classify(pressed)
	switch ev {
	case DialogMoved:
		m.sfx.PlayNav()
		return signalNone
	case DialogCancelled:
		m.sfx.PlayBack()
	case DialogConfirmed:
		m.sfx.PlayEnter()
	default:
		return signalNone
	}
	m.dlg = nil
	if d.field != nil && ev == DialogConfirmed {
		m.submitField(d)
		return signalNone
	}
	if d.onAnswer != nil {
		d.onAnswer(d.Cursor(), ev)
	}
	return m.afterDialog(d, d.Cursor(), ev)
}

// submitField hands a confirmed text prompt its value.
func (m *Menu) submitField(d *Dialog) {
	text, ok := d.Typed()
	if !ok {
		m.setStatus("Value cannot be empty")
		m.dlg = d
		return
	}
	if d.field.submit != nil {
		d.field.submit(text)
	}
}

// --- Drawing ---

// Draw renders the full-screen menu: the current page and contextual key
// hints. The caller draws the underlying launcher or paused game first.
func (m *Menu) Draw(dst *ebiten.Image) {
	if !m.open {
		return
	}
	h := dst.Bounds().Dy()
	content := drawPageHeader(dst, m.Cur().title, overlay())
	def := menus[m.page]

	if def.draw != nil {
		def.draw(m, dst, content)
	} else {
		// The footer is rebuilt every frame: the option pages carry the focused
		// option's help, the account page its note, every other page nothing.
		l := m.Cur()
		l.empty = def.empty
		l.SetItems(def.items(m))
		switch {
		case m.optionPageOpen():
			l.footer = m.optionHelp(l)
		case m.page == int(pageScreenScraper):
			l.footer = TextBlock{Text: "Game art is scraped automatically while online."}
		default:
			l.footer = TextBlock{}
		}
		l.Draw(dst, content)
	}
	if m.inGame {
		if it := m.Cur().Selected(); it.preview != nil {
			it.preview(dst, content)
		}
	}

	if m.dlg != nil {
		if m.installing {
			m.drawProgress(dst, content)
		} else {
			m.dlg.Draw(dst)
		}
	}
	drawBottomBar(dst, 24, h-52, m.getStatus(), m.footerHints())
}

// drawProgress paints the install screen: the live status line, one bar for
// the whole install and the power-off warning.
func (m *Menu) drawProgress(dst *ebiten.Image, content image.Rectangle) {
	p := m.upd.Progress()
	DrawText(dst, p.Message, float64(content.Min.X), float64(content.Min.Y+2),
		TextOptions{Size: textBody, Weight: weightSemiBold, Color: theme.text})
	// The reboot phase is a message, not more work.
	if p.Phase == "reboot" {
		return
	}
	bar := image.Rect(content.Min.X, content.Min.Y+32, content.Max.X, content.Min.Y+48)
	frac := 0.3 + 0.15*math.Sin(float64(time.Now().UnixMilli()%1600)/1600*2*math.Pi)
	if p.Percent >= 0 {
		frac = float64(p.Percent) / 100
	}
	drawProgressBar(dst, bar, max(0.02, frac))
	DrawText(dst, "Do not power off the device.", float64(content.Min.X), float64(content.Min.Y+62),
		TextOptions{Size: textSmall, Color: theme.textMuted})
}

// footerHints returns the contextual key hints for the current page.
func (m *Menu) footerHints() []barItem {
	if h := menus[m.page].hints; h != nil {
		return h(m)
	}
	return []barItem{{Badge: "A", Text: "Select"}, {Badge: "B", Text: "Back"}}
}

// optionPageOpen reports whether an option page is on screen.
func (m *Menu) optionPageOpen() bool {
	return m.page == int(pageGameSettings) || m.page == int(pageEffects)
}

// runRow runs the focused row's behaviour for one list event: ◀/▶ cycle, A
// opens, X/Y takes the aux action. A row with no closure for the event is
// inert.
func runRow(it row, ev listEventKind) Signal {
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

// indexOf returns the position of v in s, -1 when absent.
func indexOf(s []int, v int) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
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

// cycleChoice returns the choice after (dir 1) or before (dir -1) the current
// value, wrapping around.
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

// choiceLabel returns the display label of the active value, falling back to
// the raw value when the core did not declare it as a choice.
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
