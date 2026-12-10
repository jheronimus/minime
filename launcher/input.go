package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
)

// InputScheme selects the button layout and menu modifier of a controller.
// The handheld's own controls are Anbernic-style (SNES/PSX labels with a
// dedicated Menu button). External Bluetooth pads are treated as Xbox-style,
// but with SNES ABXY labels and no usable Menu button, so Select is the menu
// modifier and Select+X opens the menu.
type InputScheme int

const (
	SchemeAnbernic InputScheme = iota
	SchemeXbox
)

// String returns a short label for logs and the menu.
func (s InputScheme) String() string {
	if s == SchemeXbox {
		return "Xbox"
	}
	return "Anbernic"
}

// Virtual action bits above RetroPad (DeviceIDJoypadR3 = 15). ActionMenu is
// the Menu button; volume keys are not RetroPad buttons (the Linux listener
// intercepts them), so they get their own bits to take part in chords such as
// Menu+Volume for brightness.
const (
	ActionMenu       uint32 = DeviceIDJoypadR3 + 1
	ActionVolumeUp   uint32 = ActionMenu + 1
	ActionVolumeDown uint32 = ActionVolumeUp + 1
)

// ShortcutAction identifies the action a shortcut chord performs.
type ShortcutAction int

const (
	ShortcutMenu ShortcutAction = iota
	ShortcutFastForward
	ShortcutSaveState
	ShortcutLoadState
	ShortcutRewind
	ShortcutNextSaveSlot
	ShortcutPrevSaveSlot
	ShortcutToggleFPS
	ShortcutPause
	ShortcutScreenshot
	ShortcutVolumeUp
	ShortcutVolumeDown
	ShortcutBrightnessUp
	ShortcutBrightnessDown

	// ShortcutSuspend is not a user chord: the power key and the lid switch
	// raise it directly. The lid switch is handled by monitor.go, which
	// suppresses it while HDMI is active.
	ShortcutSuspend
)

// Shortcut describes one default button chord and the action it performs.
// defaultShortcuts is the single definition of the defaults: chord dispatch,
// the emulation holds in saves.go and the key tester all read this table, so
// a future rebind UI only needs to replace the table (and persist it).
type Shortcut struct {
	Action ShortcutAction
	Label  string // human-readable name for the key tester / rebind UI
	Chord  uint32 // the button bits that must all be held
	Hold   bool   // performs its action continuously while held
}

var defaultShortcuts = []Shortcut{
	{ShortcutMenu, "Open menu", 1 << ActionMenu, false},
	// Hold shortcuts first: when both are held, rewind wins.
	{ShortcutRewind, "Rewind", 1<<ActionMenu | 1<<DeviceIDJoypadL, true},
	{ShortcutFastForward, "Fast forward", 1<<ActionMenu | 1<<DeviceIDJoypadR, true},
	{ShortcutSaveState, "Save state", 1<<ActionMenu | 1<<DeviceIDJoypadR2, false},
	{ShortcutLoadState, "Load state", 1<<ActionMenu | 1<<DeviceIDJoypadL2, false},
	{ShortcutNextSaveSlot, "Next save slot", 1<<ActionMenu | 1<<DeviceIDJoypadDown, false},
	{ShortcutPrevSaveSlot, "Previous save slot", 1<<ActionMenu | 1<<DeviceIDJoypadUp, false},
	{ShortcutToggleFPS, "Show FPS", 1<<ActionMenu | 1<<DeviceIDJoypadY, false},
	{ShortcutPause, "Toggle pause", 1<<ActionMenu | 1<<DeviceIDJoypadA, false},
	{ShortcutScreenshot, "Take screenshot", 1<<ActionMenu | 1<<DeviceIDJoypadB, false},
	{ShortcutVolumeUp, "Volume up", 1 << ActionVolumeUp, false},
	{ShortcutVolumeDown, "Volume down", 1 << ActionVolumeDown, false},
	{ShortcutBrightnessUp, "Brightness up", 1<<ActionMenu | 1<<ActionVolumeUp, false},
	{ShortcutBrightnessDown, "Brightness down", 1<<ActionMenu | 1<<ActionVolumeDown, false},
}

// shortcutKeys is the union of the non-Menu chord keys. Pressing Menu while
// one of these is held starts a chord, so releasing Menu must not open the
// menu.
var shortcutKeys = func() uint32 {
	var keys uint32
	for _, s := range defaultShortcuts {
		keys |= s.Chord &^ (1 << ActionMenu)
	}
	return keys
}()

// shortcutHeld reports whether a hold shortcut is engaged.
func shortcutHeld(mask uint32, action ShortcutAction) bool {
	for _, s := range defaultShortcuts {
		if s.Action == action {
			return s.Hold && mask&s.Chord == s.Chord
		}
	}
	return false
}

// shortcutLabel names an action for logs and the future rebind UI.
func shortcutLabel(action ShortcutAction) string {
	if action == ShortcutSuspend {
		return "Suspend"
	}
	for _, s := range defaultShortcuts {
		if s.Action == action {
			return s.Label
		}
	}
	return "Unknown"
}

// shortcutForPress returns the chord action that pressing btn completes, given
// prev, the mask before the press. Menu must already be held so pressing Menu
// last never triggers a chord action.
func shortcutForPress(prev, btn uint32) (Shortcut, bool) {
	if prev&(1<<ActionMenu) == 0 || btn == 1<<ActionMenu {
		return Shortcut{}, false
	}
	mask := prev | btn
	for _, s := range defaultShortcuts {
		if s.Hold || s.Action == ShortcutMenu || s.Chord&(1<<ActionMenu) == 0 {
			continue
		}
		if s.Chord&btn != 0 && mask&s.Chord == s.Chord {
			return s, true
		}
	}
	return Shortcut{}, false
}

// Linux evdev constants.
const (
	evKey             = 0x01
	evSw              = 0x05
	keyPower          = 116
	keyVolumeUp       = 115
	keyVolumeDown     = 114
	keyMenu           = 316
	keyMenuAlt        = 139
	btnThumbL         = 317 // BTN_THUMBL, left stick click
	btnThumbR         = 318 // BTN_THUMBR, right stick click
	swLid             = 0x00
	swHeadphoneInsert = 0x02
)

type inputEvent struct {
	Sec   int64
	Usec  int64
	Type  uint16
	Code  uint16
	Value int32
}

// inputNode is one open evdev node. Nodes belonging to the same external
// controller share a port, so its buttons, sticks and menu combine into one
// player.
type inputNode struct {
	path     string
	name     string
	uniq     string
	external bool
	scheme   InputScheme
	port     int

	mask atomic.Uint32
	// volChord marks the held volume keys whose press fired the brightness
	// chord, so their repeats keep that action. Touched only by the node's
	// own listener goroutine.
	volChord atomic.Uint32
	// xboxModifier is set while Select is held on an Xbox-style pad.
	xboxModifier atomic.Bool

	stop      chan struct{}
	closeOnce sync.Once
}

// Controller describes one externally connected gamepad. Port is the libretro
// player port: external pads fill ports from 0 upward and displace the built-in
// handheld controls, which only supply port 0 when no pad is connected.
type Controller struct {
	Name     string
	Port     int
	Scheme   InputScheme
	Wireless bool
}

// InputService manages input from Linux evdev devices and the desktop
// keyboard/gamepad. The handheld's own nodes feed player port 0; each external
// Bluetooth gamepad is assigned its own port (1-3).
type InputService struct {
	mu       sync.Mutex
	nodes    map[string]*inputNode
	fallback *inputNode
	// uniqlock maps a controller's unique id to its sticky player port while
	// it stays connected.
	ports map[string]int

	// published holds the per-port RetroPad mask for the emulation goroutine.
	published [4]atomic.Uint32
	prevMask  uint32 // desktop poll state, app-goroutine confined
	// menuChorded is set while a Menu chord is in progress, so releasing Menu
	// does not open the menu. It lives on the service, not the node, because
	// chords span nodes: the volume rocker is its own evdev device.
	menuChorded atomic.Bool
	// sticks reports whether the built-in controls expose clickable sticks.
	// The key tester hides L3/R3 on stickless boards.
	sticks bool

	onSwitch func(code uint16, value int32)

	// notify words the external-pad toasts; lastControllers is the snapshot
	// they diff against, primed silently on the first observation so pads
	// already attached at boot stay quiet. Guarded by mu.
	notify            func(NoticeOptions)
	controllersSynced bool
	lastControllers   []Controller

	events    chan ShortcutAction
	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewInputService initializes device input listeners. notify words the
// external-pad connect/disconnect toasts.
func NewInputService(notify func(NoticeOptions)) *InputService {
	svc := &InputService{
		notify:   notify,
		nodes:    make(map[string]*inputNode),
		ports:    make(map[string]int),
		events:   make(chan ShortcutAction, 16),
		stopCh:   make(chan struct{}),
		fallback: &inputNode{scheme: SchemeAnbernic},
	}
	if runtime.GOOS == "linux" {
		svc.Rescan()
		svc.wg.Go(svc.watchLoop)
	}
	return svc
}

// watchLoop rescans for new evdev nodes once a second: controllers paired
// after boot appear as new nodes without any other notification.
func (is *InputService) watchLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-is.stopCh:
			return
		case <-ticker.C:
		}
		is.Rescan()
	}
}

// SetSwitchHandler installs the lid/headphone switch consumer. main.go wires
// it to the power and audio domains; the input layer only reports the raw
// switch.
func (is *InputService) SetSwitchHandler(fn func(code uint16, value int32)) {
	is.mu.Lock()
	is.onSwitch = fn
	is.mu.Unlock()
}

func (is *InputService) switchHandler() func(uint16, int32) {
	is.mu.Lock()
	defer is.mu.Unlock()
	return is.onSwitch
}

// Events returns the receive-only channel for shortcut notifications.
func (is *InputService) Events() <-chan ShortcutAction {
	return is.events
}

// Close terminates background evdev listeners and waits for them to exit.
func (is *InputService) Close() error {
	is.closeOnce.Do(func() {
		close(is.stopCh)
		is.mu.Lock()
		for _, n := range is.nodes {
			n.closeOnce.Do(func() { close(n.stop) })
		}
		is.mu.Unlock()
	})
	is.wg.Wait()
	return nil
}

// Rescan opens input nodes that appeared since the last call. The watch loop
// runs it once a second, so a controller paired after boot becomes usable
// without a restart. Nodes that disappear are removed by their reader when it
// exits.
func (is *InputService) Rescan() {
	if runtime.GOOS != "linux" {
		return
	}
	paths, err := filepath.Glob("/dev/input/event*")
	if err != nil {
		return
	}
	for _, path := range paths {
		is.mu.Lock()
		_, known := is.nodes[path]
		is.mu.Unlock()
		if known {
			continue
		}
		is.addNode(path)
	}
	is.notifyControllers()
}

// addNode inspects a device node, assigns its player port and starts its
// listener.
func (is *InputService) addNode(path string) {
	name := readSysInput(path, "name")
	uniq := readSysInput(path, "uniq")

	is.mu.Lock()
	if _, known := is.nodes[path]; known {
		is.mu.Unlock()
		return
	}
	n := &inputNode{
		path: path,
		name: name,
		uniq: strings.ToLower(strings.TrimSpace(uniq)),
		stop: make(chan struct{}),
	}
	// External pads are Bluetooth HID devices with a unique MAC and gamepad
	// capabilities. Everything else (the internal gpio-keys nodes, power and
	// volume rockers, the lid switch) belongs to the handheld, port 0.
	if n.uniq != "" && hasGamepadCapability(path) {
		n.external = true
		n.scheme = SchemeXbox
		n.port = is.claimPortLocked(n.uniq)
	} else if hasKeyCode(path, btnThumbL, btnThumbR) {
		// Stick-click buttons identify a handheld with analog sticks even
		// when no gamepad is attached.
		is.sticks = true
	}
	is.nodes[path] = n
	is.mu.Unlock()

	is.wg.Go(func() {
		is.listenNode(n)
	})
}

// claimPortLocked returns the controller's existing port or the lowest free
// external port, and records it. External pads start at player 1 (port 0):
// the first connected controller takes over from the built-in controls.
// Must hold is.mu.
func (is *InputService) claimPortLocked(uniq string) int {
	if p, ok := is.ports[uniq]; ok {
		return p
	}
	used := make(map[int]bool)
	for _, other := range is.nodes {
		if other.external {
			used[other.port] = true
		}
	}
	for p := range len(is.published) {
		if !used[p] {
			is.ports[uniq] = p
			return p
		}
	}
	// Fifth pad: fold it into the last port rather than dropping it.
	return len(is.published) - 1
}

// dropNode forgets a node whose device disappeared and clears its port when it
// was that controller's last node.
func (is *InputService) dropNode(n *inputNode) {
	n.mask.Store(0)
	is.mu.Lock()
	if is.nodes[n.path] == n {
		delete(is.nodes, n.path)
	}
	if n.external {
		alive := false
		for _, other := range is.nodes {
			if other.external && other.uniq == n.uniq {
				alive = true
				break
			}
		}
		if !alive {
			delete(is.ports, n.uniq)
		}
	}
	is.mu.Unlock()
	is.notifyControllers()
}

// notifyControllers diffs the external pad list against the last observation
// and words the connect/disconnect toasts. The first observation only primes
// the snapshot, so pads already attached at boot stay quiet.
func (is *InputService) notifyControllers() {
	if is.notify == nil {
		return
	}
	cur := is.ExternalControllers()
	is.mu.Lock()
	var connected, disconnected []Controller
	if !is.controllersSynced {
		is.controllersSynced = true
	} else {
		for _, c := range cur {
			if !containsController(is.lastControllers, c) {
				connected = append(connected, c)
			}
		}
		for _, c := range is.lastControllers {
			if !containsController(cur, c) {
				disconnected = append(disconnected, c)
			}
		}
	}
	is.lastControllers = cur
	is.mu.Unlock()
	for _, c := range connected {
		is.notify(NoticeOptions{
			Icon: IconBluetoothConnected, Tint: noticeNeutral, Title: "Controller Connected",
			Subtitle: fmt.Sprintf("%s · Player %d", c.Name, c.Port+1), Placement: noticeTopLeft,
		})
	}
	for _, c := range disconnected {
		is.notify(NoticeOptions{
			Icon: IconBluetoothOff, Tint: noticeNeutral, Title: "Controller Disconnected",
			Subtitle: c.Name, Placement: noticeTopLeft,
		})
	}
}

func containsController(list []Controller, c Controller) bool {
	for _, other := range list {
		if other.Port == c.Port && other.Name == c.Name {
			return true
		}
	}
	return false
}

// ExternalControllers returns the connected external gamepads grouped by port,
// ordered by port.
func (is *InputService) ExternalControllers() []Controller {
	is.mu.Lock()
	defer is.mu.Unlock()
	byPort := make(map[int]Controller)
	for _, n := range is.nodes {
		if !n.external {
			continue
		}
		c, ok := byPort[n.port]
		if !ok {
			c = Controller{Name: n.name, Port: n.port, Scheme: n.scheme, Wireless: n.uniq != ""}
		}
		if c.Name == "" {
			c.Name = n.name
		}
		byPort[n.port] = c
	}
	out := make([]Controller, 0, len(byPort))
	for _, c := range byPort {
		out = append(out, c)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].Port > out[j].Port; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// readSysInput returns one sysfs attribute of an evdev node.
func readSysInput(path, attr string) string {
	data, err := os.ReadFile(filepath.Join("/sys/class/input", filepath.Base(path), "device", attr))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// hasKeyCode reports whether the node's key capability bitset includes any of
// codes. The bitset is a list of 64-bit words printed high-word first.
func hasKeyCode(path string, codes ...uint16) bool {
	fields := strings.Fields(readSysInput(path, filepath.Join("capabilities", "key")))
	for i, f := range fields {
		v, err := strconv.ParseUint(strings.TrimPrefix(f, "0x"), 16, 64)
		if err != nil {
			continue
		}
		base := (len(fields) - 1 - i) * 64
		for _, code := range codes {
			c := int(code)
			if c >= base && c < base+64 && v&(1<<(c-base)) != 0 {
				return true
			}
		}
	}
	return false
}

// hasGamepadCapability reports whether the node exposes BTN_GAMEPAD (0x130) or
// BTN_JOYSTICK (0x120). The key capability bitset is a list of 64-bit words;
// the gamepad range lives in word 4 (bits 256-319).
func hasGamepadCapability(path string) bool {
	raw := readSysInput(path, filepath.Join("capabilities", "key"))
	fields := strings.Fields(raw)
	// sysfs prints high words first; find the word covering bits 288-319.
	for i, f := range fields {
		v, err := strconv.ParseUint(strings.TrimPrefix(f, "0x"), 16, 64)
		if err != nil {
			continue
		}
		// words printed high-to-low; the number of words tells the base.
		base := (len(fields) - 1 - i) * 64
		if base > 319 {
			continue
		}
		if base <= 0x120 && 0x120 < base+64 && v&(1<<(0x120-base)) != 0 {
			return true
		}
		if base <= 0x130 && 0x130 < base+64 {
			// Any BTN_GAMEPAD bit marks the node as a pad.
			gamepadMask := uint64(0xFFFF) << (0x130 - base)
			if v&gamepadMask != 0 {
				return true
			}
		}
	}
	return false
}

// RawState returns the full button + virtual action bitmask (including
// ActionMenu) across every controller. UI navigation uses the union so any
// connected pad can drive the launcher.
func (is *InputService) RawState() uint32 {
	mask := is.desktopMask() | is.fallback.mask.Load()
	is.mu.Lock()
	for _, n := range is.nodes {
		mask |= n.mask.Load()
	}
	is.mu.Unlock()
	return mask
}

// desktopMask reads the simulator keyboard and Ebiten gamepads.
func (is *InputService) desktopMask() uint32 {
	var mask uint32
	for key, btn := range keyBinds {
		if ebiten.IsKeyPressed(key) {
			mask |= 1 << btn
		}
	}
	for _, id := range ebiten.AppendGamepadIDs(nil) {
		for padBtn, btn := range padBinds {
			if ebiten.IsStandardGamepadButtonPressed(id, padBtn) {
				mask |= 1 << btn
			}
		}
	}
	return mask
}

// Publish snapshots the effective input masks for the emulation goroutine.
// RawState reaches into Ebiten's input API, which belongs to the game thread,
// so the app loop publishes once per frame and off-thread readers use the
// published value. The first external controller takes over player 1 from the
// built-in controls; with no external pad the handheld keeps port 0.
func (is *InputService) Publish() {
	var ports [4]uint32
	var internal uint32
	is.mu.Lock()
	hasExternal := false
	for _, n := range is.nodes {
		if n.external {
			hasExternal = true
			ports[n.port] |= n.mask.Load()
		} else {
			internal |= n.mask.Load()
		}
	}
	is.mu.Unlock()
	if !hasExternal {
		ports[0] = internal | is.desktopMask() | is.fallback.mask.Load()
	}
	for i := range ports {
		is.published[i].Store(ports[i])
	}
}

// HasSticks reports whether the built-in controls expose clickable sticks
// (L3/R3). Stickless handhelds hide those keys from the key tester.
func (is *InputService) HasSticks() bool {
	is.mu.Lock()
	defer is.mu.Unlock()
	return is.sticks
}

// Snapshot returns the port-0 mask last published by the app loop.
func (is *InputService) Snapshot() uint32 { return is.published[0].Load() }

// StateForPort returns the published 16-bit RetroPad bitmask for a player
// port. The handheld's own port suppresses game input while its Menu button is
// held so hotkey combos don't leak to the core.
func (is *InputService) StateForPort(port int) uint16 {
	if port < 0 || port >= len(is.published) {
		return 0
	}
	mask := is.published[port].Load()
	if port == 0 && (mask&(1<<ActionMenu)) != 0 {
		return 0
	}
	return uint16(mask)
}

// State returns the published 16-bit RetroPad button bitmask of player 1.
func (is *InputService) State() uint16 { return is.StateForPort(0) }

// Poll maintains the shortcut chord state on desktop, where Ebiten owns the
// keyboard and gamepad input. On Linux the evdev listeners run the same table
// through processNodeEvent, so Poll is a no-op there.
func (is *InputService) Poll() {
	if runtime.GOOS == "linux" {
		return
	}
	is.prevMask = is.pollMask(is.prevMask, is.RawState())
}

// pollMask applies one mask transition to the shortcut state machine and
// returns the new previous mask. Split from Poll so the desktop path is
// testable without Ebiten's global input state.
func (is *InputService) pollMask(prev, raw uint32) uint32 {
	menuBefore := prev&(1<<ActionMenu) != 0
	menuNow := raw&(1<<ActionMenu) != 0
	if menuNow && !menuBefore {
		// Menu pressed while another shortcut key is held is a chord
		// modifier press, never "open the menu".
		is.menuChorded.Store(raw&shortcutKeys != 0)
	}

	newly := raw &^ prev
	for btn := uint32(1); btn != 0 && btn <= 1<<ActionVolumeDown; btn <<= 1 {
		if newly&btn == 0 || btn == 1<<ActionMenu {
			continue
		}
		if menuBefore {
			// Using any button while Menu is held is a chord, so the menu
			// must not open on release.
			is.menuChorded.Store(true)
		}
		// A chord needs Menu to be held from a previous poll; keys pressed
		// in the same poll as Menu never fire it.
		if s, ok := shortcutForPress(prev, btn); ok {
			is.emit(s.Action)
		}
	}

	if menuBefore && !menuNow && !is.menuChorded.Swap(false) {
		is.emit(ShortcutMenu)
	}
	return raw
}

func (is *InputService) emit(ev ShortcutAction) {
	select {
	case is.events <- ev:
	default:
	}
}

// menuHeld reports whether the Menu modifier is held on any input node. The
// volume rocker is its own evdev device, so the modifier can be held on a
// different node than the key completing the chord.
func (is *InputService) menuHeld() bool {
	if is.fallback.mask.Load()&(1<<ActionMenu) != 0 {
		return true
	}
	is.mu.Lock()
	defer is.mu.Unlock()
	for _, n := range is.nodes {
		if n.mask.Load()&(1<<ActionMenu) != 0 {
			return true
		}
	}
	return false
}

func (is *InputService) listenNode(n *inputNode) {
	file, err := os.Open(n.path)
	if err != nil {
		// A silent failure here quietly kills every key the device carries —
		// e.g. a udev permission change hiding the volume rocker. Forget the
		// node so the next Rescan retries it instead of treating it as known.
		fmt.Fprintf(os.Stderr, "input: cannot open %s: %v\n", n.path, err)
		is.dropNode(n)
		return
	}
	defer func() {
		_ = file.Close()
		is.dropNode(n)
	}()

	done := make(chan struct{})
	var closeWatcher sync.WaitGroup
	// Wait for the closer goroutine to exit before returning from listenNode.
	defer closeWatcher.Wait()
	defer close(done)

	closeWatcher.Go(func() {
		select {
		case <-is.stopCh:
			_ = file.Close()
		case <-n.stop:
			_ = file.Close()
		case <-done:
		}
	})

	var ev inputEvent
	for {
		if err := binary.Read(file, binary.LittleEndian, &ev); err != nil {
			if hotkeyLog() && !errors.Is(err, io.EOF) {
				fmt.Fprintf(os.Stderr, "input: %s stopped: %v\n", n.path, err)
			}
			return
		}
		is.processNodeEvent(n, ev)
	}
}

// hotkeyLog reports whether MINIME_HOTKEY_LOG is set; every hotkey stage
// (device events, emissions, handler invocations) logs under it so a dead
// key can be traced to the stage that dropped it.
var hotkeyLog = sync.OnceValue(func() bool {
	return os.Getenv("MINIME_HOTKEY_LOG") != ""
})

func (is *InputService) processNodeEvent(n *inputNode, ev inputEvent) {
	if ev.Type == evSw {
		if ev.Code == swLid || ev.Code == swHeadphoneInsert {
			if fn := is.switchHandler(); fn != nil {
				fn(ev.Code, ev.Value)
			} else if ev.Code == swLid && ev.Value == 1 {
				is.emit(ShortcutSuspend)
			}
		}
		return
	}
	if ev.Type != evKey {
		return
	}

	// Player-0-only system keys.
	if !n.external {
		if ev.Code == keyPower && ev.Value == 1 {
			is.emit(ShortcutSuspend)
			return
		}
		if ev.Code == keyVolumeUp || ev.Code == keyVolumeDown {
			is.processVolumeKey(n, ev)
			return
		}
	}

	// Joypad buttons and virtual Menu key (ignore repeat events ev.Value == 2).
	if ev.Value > 1 {
		return
	}
	btn, ok := evdevBind(n.scheme, ev.Code)
	if !ok {
		return
	}

	if n.external && n.scheme == SchemeXbox {
		if btn == DeviceIDJoypadSelect {
			// Select never opens the menu by itself: it is the modifier that
			// replaces the missing Menu button.
			if ev.Value == 1 {
				n.xboxModifier.Store(true)
				n.mask.Or(1 << btn)
			} else {
				n.xboxModifier.Store(false)
				n.mask.And(^(1 << btn))
			}
			return
		}
		if n.xboxModifier.Load() && ev.Value == 1 {
			// The physical X on an Xbox-labelled pad is the left face button
			// (BTN_WEST), which positional RetroPad mapping calls Y; accept
			// both so Select+X works by label and by position. Select+Start is
			// the other guaranteed menu chord.
			switch btn {
			case DeviceIDJoypadX, DeviceIDJoypadY, DeviceIDJoypadStart:
				is.emit(ShortcutMenu)
			default:
				if s, ok := shortcutForPress(1<<ActionMenu, 1<<btn); ok {
					is.emit(s.Action)
				}
			}
		}
	}

	prev := n.mask.Load()
	if ev.Value == 1 {
		if btn == ActionMenu {
			// A Menu press starts a fresh chord unless another shortcut key
			// is already held on any node: then it is a chord modifier press.
			is.menuChorded.Store(is.RawState()&shortcutKeys != 0)
		} else if is.menuHeld() {
			// Any button used while Menu is held is a chord, so the menu
			// must not open on release. Matching chords fire their action.
			is.menuChorded.Store(true)
			if s, ok := shortcutForPress(prev|(1<<ActionMenu), 1<<btn); ok {
				if hotkeyLog() {
					fmt.Fprintf(os.Stderr, "input: ev code=%d value=%d -> %s\n", ev.Code, ev.Value, s.Label)
				}
				is.emit(s.Action)
			}
		}
		n.mask.Or(1 << btn)
		return
	}

	n.mask.And(^(1 << btn))
	if btn == ActionMenu && !is.menuChorded.Swap(false) {
		if hotkeyLog() {
			fmt.Fprintf(os.Stderr, "input: ev code=%d value=%d -> Menu\n", ev.Code, ev.Value)
		}
		is.emit(ShortcutMenu)
	}
}

// processVolumeKey maps the volume rocker to its standalone volume action and
// to its Menu+Volume brightness chord, tracking the virtual volume bit so the
// chord matcher sees the key as held. Repeats keep the action the key's press
// chose, so releasing Menu mid-hold never turns a brightness hold into a
// volume hold (or the reverse).
func (is *InputService) processVolumeKey(n *inputNode, ev inputEvent) {
	bit := uint32(1) << ActionVolumeUp
	action, chord := ShortcutVolumeUp, ShortcutBrightnessUp
	if ev.Code == keyVolumeDown {
		bit = 1 << ActionVolumeDown
		action, chord = ShortcutVolumeDown, ShortcutBrightnessDown
	}

	switch ev.Value {
	case 0:
		n.mask.And(^bit)
		n.volChord.And(^bit)
	case 1:
		menu := is.menuHeld()
		n.mask.Or(bit)
		fired := action
		if menu {
			is.menuChorded.Store(true)
			fired = chord
			n.volChord.Or(bit)
		}
		if hotkeyLog() {
			fmt.Fprintf(os.Stderr, "input: ev code=%d value=%d menu=%v -> %s\n",
				ev.Code, ev.Value, menu, shortcutLabel(fired))
		}
		is.emit(fired)
	default:
		// Key repeat keeps a held volume key moving at evdev's repeat rate,
		// whichever action its press started.
		fired := action
		if n.volChord.Load()&bit != 0 {
			fired = chord
		}
		is.emit(fired)
	}
}

// evdevBind maps an evdev key code to a RetroPad bit for the controller's
// scheme. The built-in Anbernic controls, like the original handhelds, label
// face buttons by letter; external pads are treated as Xbox-style with SNES
// labels, where the left face button is Y and the top one is X.
func evdevBind(scheme InputScheme, code uint16) (uint32, bool) {
	if scheme == SchemeXbox {
		if btn, ok := evdevBindsXbox[code]; ok {
			return btn, true
		}
		return 0, false
	}
	btn, ok := evdevBinds[code]
	return btn, ok
}

var evdevBinds = map[uint16]uint32{
	103: DeviceIDJoypadUp, 544: DeviceIDJoypadUp, // KEY_UP, BTN_DPAD_UP
	108: DeviceIDJoypadDown, 545: DeviceIDJoypadDown, // KEY_DOWN, BTN_DPAD_DOWN
	105: DeviceIDJoypadLeft, 546: DeviceIDJoypadLeft, // KEY_LEFT, BTN_DPAD_LEFT
	106: DeviceIDJoypadRight, 547: DeviceIDJoypadRight, // KEY_RIGHT, BTN_DPAD_RIGHT
	305: DeviceIDJoypadA, 45: DeviceIDJoypadA, // BTN_EAST, KEY_X
	304: DeviceIDJoypadB, 44: DeviceIDJoypadB, // BTN_SOUTH, KEY_Z
	308: DeviceIDJoypadX, 31: DeviceIDJoypadX, // BTN_WEST (physical X on Nintendo layout), KEY_S
	307: DeviceIDJoypadY, 30: DeviceIDJoypadY, // BTN_NORTH (physical Y on Nintendo layout), KEY_A
	315: DeviceIDJoypadStart, 28: DeviceIDJoypadStart, // BTN_START, KEY_ENTER
	314: DeviceIDJoypadSelect, 14: DeviceIDJoypadSelect, 54: DeviceIDJoypadSelect, 158: DeviceIDJoypadSelect, 278: DeviceIDJoypadSelect, // BTN_SELECT, KEY_BACKSPACE, KEY_RIGHTSHIFT, KEY_BACK, BTN_BACK
	310: DeviceIDJoypadL, 16: DeviceIDJoypadL, // BTN_TL, KEY_Q
	311: DeviceIDJoypadR, 18: DeviceIDJoypadR, // BTN_TR, KEY_E
	312:     DeviceIDJoypadL2,                   // BTN_TL2
	313:     DeviceIDJoypadR2,                   // BTN_TR2
	keyMenu: ActionMenu, keyMenuAlt: ActionMenu, // BTN_MODE, KEY_MENU
}

// evdevBindsXbox is the external-pad table: positional RetroPad mapping for a
// pad with SNES ABXY labels. BTN_MODE (the guide button) still opens the menu
// when the pad has one, but Select+X is the guaranteed path.
var evdevBindsXbox = map[uint16]uint32{
	544: DeviceIDJoypadUp, 103: DeviceIDJoypadUp,
	545: DeviceIDJoypadDown, 108: DeviceIDJoypadDown,
	546: DeviceIDJoypadLeft, 105: DeviceIDJoypadLeft,
	547: DeviceIDJoypadRight, 106: DeviceIDJoypadRight,
	305: DeviceIDJoypadA, 45: DeviceIDJoypadA, // right face, label A
	304: DeviceIDJoypadB, 44: DeviceIDJoypadB, // bottom face, label B
	307: DeviceIDJoypadX, 31: DeviceIDJoypadX, // top face, label X
	308: DeviceIDJoypadY, 30: DeviceIDJoypadY, // left face, label Y
	315: DeviceIDJoypadStart, 28: DeviceIDJoypadStart,
	314: DeviceIDJoypadSelect, 14: DeviceIDJoypadSelect, 54: DeviceIDJoypadSelect, 158: DeviceIDJoypadSelect, 278: DeviceIDJoypadSelect,
	310: DeviceIDJoypadL, 16: DeviceIDJoypadL,
	311: DeviceIDJoypadR, 18: DeviceIDJoypadR,
	312:     DeviceIDJoypadL2,
	313:     DeviceIDJoypadR2,
	keyMenu: ActionMenu,
}

var keyBinds = map[ebiten.Key]uint32{
	ebiten.KeyArrowUp:    DeviceIDJoypadUp,
	ebiten.KeyArrowDown:  DeviceIDJoypadDown,
	ebiten.KeyArrowLeft:  DeviceIDJoypadLeft,
	ebiten.KeyArrowRight: DeviceIDJoypadRight,
	ebiten.KeyX:          DeviceIDJoypadA,
	ebiten.KeyZ:          DeviceIDJoypadB,
	ebiten.KeyS:          DeviceIDJoypadX,
	ebiten.KeyA:          DeviceIDJoypadY,
	ebiten.KeyEnter:      DeviceIDJoypadStart,
	ebiten.KeyShiftRight: DeviceIDJoypadSelect,
	ebiten.KeyBackspace:  DeviceIDJoypadSelect,
	ebiten.KeyQ:          DeviceIDJoypadL,
	ebiten.KeyE:          DeviceIDJoypadR,
	ebiten.KeyTab:        ActionMenu,
}

var padBinds = map[ebiten.StandardGamepadButton]uint32{
	ebiten.StandardGamepadButtonLeftTop:          DeviceIDJoypadUp,
	ebiten.StandardGamepadButtonLeftBottom:       DeviceIDJoypadDown,
	ebiten.StandardGamepadButtonLeftLeft:         DeviceIDJoypadLeft,
	ebiten.StandardGamepadButtonLeftRight:        DeviceIDJoypadRight,
	ebiten.StandardGamepadButtonRightRight:       DeviceIDJoypadA,
	ebiten.StandardGamepadButtonRightBottom:      DeviceIDJoypadB,
	ebiten.StandardGamepadButtonRightTop:         DeviceIDJoypadX,
	ebiten.StandardGamepadButtonRightLeft:        DeviceIDJoypadY,
	ebiten.StandardGamepadButtonCenterRight:      DeviceIDJoypadStart,
	ebiten.StandardGamepadButtonCenterLeft:       DeviceIDJoypadSelect,
	ebiten.StandardGamepadButtonCenterCenter:     ActionMenu,
	ebiten.StandardGamepadButtonFrontTopLeft:     DeviceIDJoypadL,
	ebiten.StandardGamepadButtonFrontTopRight:    DeviceIDJoypadR,
	ebiten.StandardGamepadButtonFrontBottomLeft:  DeviceIDJoypadL2,
	ebiten.StandardGamepadButtonFrontBottomRight: DeviceIDJoypadR2,
	ebiten.StandardGamepadButtonLeftStick:        DeviceIDJoypadL3,
	ebiten.StandardGamepadButtonRightStick:       DeviceIDJoypadR3,
}

// WaitForPowerKey reports whether the power button is pressed on any evdev node
// before timeout. The charger-idle screen runs from the initramfs, before the
// input service exists, so it needs its own short listener: the power key is
// the only input it cares about.
func WaitForPowerKey(timeout time.Duration) bool {
	if runtime.GOOS != "linux" {
		time.Sleep(timeout)
		return false
	}
	paths, _ := filepath.Glob("/dev/input/event*")
	readers := make([]*os.File, 0, len(paths))
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		readers = append(readers, f)
	}

	pressed := make(chan struct{}, 1)
	timedOut := make(chan struct{})
	timer := time.AfterFunc(timeout, func() {
		close(timedOut)
		// Closing unblocks the readers; the process exits right after either
		// outcome, so no further event is consumed.
		for _, f := range readers {
			_ = f.Close()
		}
	})
	defer timer.Stop()
	defer func() {
		for _, f := range readers {
			_ = f.Close()
		}
	}()

	for _, f := range readers {
		go func(f *os.File) {
			var ev inputEvent
			for {
				if err := binary.Read(f, binary.LittleEndian, &ev); err != nil {
					return
				}
				if ev.Type == evKey && ev.Code == keyPower && ev.Value == 1 {
					select {
					case pressed <- struct{}{}:
					default:
					}
					return
				}
			}
		}(f)
	}

	select {
	case <-pressed:
		return true
	case <-timedOut:
		return false
	}
}
