package platform

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/jheronimus/minime/launcher/util"

	"golang.org/x/sys/unix"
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

// ShortcutHeld reports whether a hold shortcut is engaged.
func ShortcutHeld(mask uint32, action ShortcutAction) bool {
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

// shortcutForPress returns the chord action that pressing btn completes, given prev, the mask before the press. Menu must already be held so pressing Menu last never triggers a chord action.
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
	evSyn      = 0x00
	evKey      = 0x01
	evAbs      = 0x03
	evSw       = 0x05
	synDropped = 0x03
	// Bluetooth HID pads describe the d-pad as a hat axis instead of four
	// BTN_DPAD keys, so it arrives as an EV_ABS pair.
	absHat0X              = 0x10
	absHat0Y              = 0x11
	keyMax                = 0x2ff // KEY_MAX: the highest key code of the bitset
	keyPower              = 116
	keyVolumeUp           = 115
	keyVolumeDown         = 114
	keyMenu               = 316
	keyMenuAlt            = 139
	btnThumbL             = 317 // BTN_THUMBL, left stick click
	btnThumbR             = 318 // BTN_THUMBR, right stick click
	SwitchLid             = 0x00
	SwitchHeadphoneInsert = 0x02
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
	// dpad holds the directions of an analog hat d-pad (EV_ABS), separate
	// from mask because that one is only ever written by EV_KEY events.
	dpad atomic.Uint32
	// volChord marks the held volume keys whose press fired the brightness
	// chord, so their repeats keep that action. Touched only by the node's
	// own listener goroutine.
	volChord atomic.Uint32
	// xboxModifier is set while Select is held on an Xbox-style pad.
	xboxModifier atomic.Bool

	// dev is the open evdev node, used to re-read the held keys after the
	// kernel drops events. Written once by the node's own listener.
	dev *os.File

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

// InputService manages input from Linux evdev devices. The handheld's own
// nodes feed player port 0; each external Bluetooth gamepad is assigned its
// own port (1-3).
type InputService struct {
	mu    sync.Mutex
	nodes map[string]*inputNode
	// fallback is a synthetic node with no evdev source: tests feed events
	// through it, and its mask stays zero in production.
	fallback *inputNode
	// uniqlock maps a controller's unique id to its sticky player port while
	// it stays connected.
	ports map[string]int

	// published holds the per-port RetroPad mask for the emulation goroutine.
	published [4]atomic.Uint32
	// suppressPort0 mirrors the handheld's own Menu button while its controls
	// own port 0, so a hotkey chord does not also reach the core. It is a flag
	// rather than a bit in the mask: the mask carries RetroPad buttons only, and
	// a Menu bit left there by an external pad used to silence the whole port.
	suppressPort0 atomic.Bool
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
	notify            func(Notice)
	controllersSynced bool
	lastControllers   []Controller

	events    chan ShortcutAction
	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewInputService initializes device input listeners. notify words the external-pad connect/disconnect toasts.
func NewInputService(notify func(Notice)) *InputService {
	svc := &InputService{
		notify:   notify,
		nodes:    make(map[string]*inputNode),
		ports:    make(map[string]int),
		events:   make(chan ShortcutAction, 16),
		stopCh:   make(chan struct{}),
		fallback: &inputNode{scheme: SchemeAnbernic},
	}
	svc.Rescan()
	svc.wg.Go(svc.loop)
	return svc
}

// loop rescans for new evdev nodes once a second: controllers paired after boot appear as new nodes without any other notification.
func (is *InputService) loop() {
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

// SetSwitchHandler installs the lid/headphone switch consumer. main.go wires it to the power and audio domains; the input layer only reports the raw switch.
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

// Rescan opens input nodes that appeared since the last call. The loop runs it once a second, so a controller paired after boot becomes usable without a restart. Nodes that disappear are removed by their reader when it exits.
func (is *InputService) Rescan() {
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

// addNode inspects a device node, assigns its player port and starts its listener.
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

// claimPortLocked returns the controller's existing port or the lowest free external port, and records it. External pads start at player 1 (port 0): the first connected controller takes over from the built-in controls. Must hold is.mu.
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

// buttons returns every held button on the node, including an analog hat d-pad.
func (n *inputNode) buttons() uint32 { return n.mask.Load() | n.dpad.Load() }

// setHat applies one EV_ABS hat axis event to the node's d-pad directions and
// returns the directions it newly pressed, so the caller can run its chord
// matcher. A negative value is the low end of the axis, a positive one the high
// end, and zero centres it, so a diagonal is just both events of one frame.
func (n *inputNode) setHat(code uint16, value int32) uint32 {
	neg, pos := uint32(DeviceIDJoypadLeft), uint32(DeviceIDJoypadRight)
	if code == absHat0Y {
		// Hat Y grows downward, while RetroPad Down is the positive direction.
		neg, pos = uint32(DeviceIDJoypadUp), uint32(DeviceIDJoypadDown)
	} else if code != absHat0X {
		return 0
	}
	old := n.dpad.Load()
	next := old
	switch {
	case value < 0:
		next = old&^(1<<pos) | 1<<neg
	case value > 0:
		next = old&^(1<<neg) | 1<<pos
	default:
		next &^= 1<<neg | 1<<pos
	}
	n.dpad.Store(next)
	return next &^ old
}

// dropNode forgets a node whose device disappeared and clears its port when it was that controller's last node.
func (is *InputService) dropNode(n *inputNode) {
	n.mask.Store(0)
	n.dpad.Store(0)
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

// notifyControllers diffs the external pad list against the last observation and words the connect/disconnect toasts. The first observation only primes the snapshot, so pads already attached at boot stay quiet.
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
		is.notify(Notice{
			Icon: IconBluetoothConnected, Tint: TintNeutral, Title: "Controller connected",
			Subtitle: fmt.Sprintf("%s · Player %d", c.Name, c.Port+1), Placement: PlacementTopLeft,
		})
	}
	for _, c := range disconnected {
		is.notify(Notice{
			Icon: IconBluetoothOff, Tint: TintNeutral, Title: "Controller disconnected",
			Subtitle: c.Name, Placement: PlacementTopLeft,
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

// ExternalControllers returns the connected external gamepads grouped by port, ordered by port.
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

// hasKeyCode reports whether the node's key capability bitset includes any of codes. The bitset is a list of 64-bit words printed high-word first.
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

// hasGamepadCapability reports whether the node exposes BTN_GAMEPAD (0x130) or BTN_JOYSTICK (0x120). The key capability bitset is a list of 64-bit words; the gamepad range lives in word 4 (bits 256-319).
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

// RawState returns the full button + virtual action bitmask (including ActionMenu) across every controller. UI navigation uses the union so any connected pad can drive the launcher.
func (is *InputService) RawState() uint32 {
	mask := is.fallback.mask.Load()
	is.mu.Lock()
	for _, n := range is.nodes {
		mask |= n.buttons()
	}
	is.mu.Unlock()
	return mask
}

// Publish snapshots the per-port RetroPad masks for the emulation goroutine: external pads take their assigned player ports, the handheld's own controls take port 0. The first external controller takes over player 1 from the built-in controls; with no external pad the handheld keeps port 0.
func (is *InputService) Publish() {
	var ports [4]uint32
	var internal uint32
	is.mu.Lock()
	hasExternal := false
	for _, n := range is.nodes {
		if n.external {
			hasExternal = true
			ports[n.port] |= n.buttons()
		} else {
			internal |= n.buttons()
		}
	}
	is.mu.Unlock()
	if !hasExternal {
		ports[0] = internal | is.fallback.mask.Load()
	}
	for i := range ports {
		is.published[i].Store(ports[i])
	}
	// The handheld's Menu suppresses gameplay only while its own controls are
	// the ones driving port 0; an external pad owns that port otherwise. This
	// is a flag rather than a test on the published mask: the mask also carries
	// ActionMenu, which hold-shortcut detection needs, and checking it silenced
	// the entire port whenever any pad's menu key was down.
	is.suppressPort0.Store(!hasExternal && ports[0]&(1<<ActionMenu) != 0)
}

// HasSticks reports whether the built-in controls expose clickable sticks (L3/R3). Stickless handhelds hide those keys from the key tester.
func (is *InputService) HasSticks() bool {
	is.mu.Lock()
	defer is.mu.Unlock()
	return is.sticks
}

// Snapshot returns the port-0 mask last published by the app loop.
func (is *InputService) Snapshot() uint32 { return is.published[0].Load() }

// StateForPort returns the published 16-bit RetroPad bitmask for a player port. The handheld's own port suppresses game input while its Menu button is held so hotkey combos don't leak to the core.
func (is *InputService) StateForPort(port int) uint16 {
	if port < 0 || port >= len(is.published) {
		return 0
	}
	if port == 0 && is.suppressPort0.Load() {
		return 0
	}
	// The core only understands RetroPad buttons; the virtual action bits
	// above that range do not belong in its mask.
	return uint16(is.published[port].Load())
}

// State returns the published 16-bit RetroPad button bitmask of player 1.
func (is *InputService) State() uint16 { return is.StateForPort(0) }

func (is *InputService) emit(ev ShortcutAction) {
	select {
	case is.events <- ev:
	default:
	}
}

// menuHeld reports whether the Menu modifier is held on any input node. The volume rocker is its own evdev device, so the modifier can be held on a different node than the key completing the chord.
func (is *InputService) menuHeld() bool {
	if is.fallback.mask.Load()&(1<<ActionMenu) != 0 {
		return true
	}
	is.mu.Lock()
	defer is.mu.Unlock()
	for _, n := range is.nodes {
		if n.buttons()&(1<<ActionMenu) != 0 {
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
	n.dev = file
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
			if HotkeyLog() && !errors.Is(err, io.EOF) {
				fmt.Fprintf(os.Stderr, "input: %s stopped: %v\n", n.path, err)
			}
			return
		}
		is.processNodeEvent(n, ev)
	}
}

// resyncNode rebuilds a node's button mask from the keys the device currently
// reports as held, clearing any bit whose release was lost with dropped events.
// When the state cannot be read, every bit is dropped: the next press re-arms
// the button, while a stale held bit would keep its action firing.
func (is *InputService) resyncNode(n *inputNode) {
	keys, err := evdevKeyState(n.dev)
	if err != nil {
		keys = nil
	}
	mask := maskFromKeyState(n, keys)
	n.mask.Store(mask)
	// A volume key whose press fired the brightness chord keeps that choice
	// only while it is still down; the rest of the chord state is re-derived.
	n.volChord.Store(n.volChord.Load() & mask)
	n.xboxModifier.Store(n.scheme == SchemeXbox && mask&(1<<DeviceIDJoypadSelect) != 0)
}

// evdevKeyState reads the device's held-key bitset (EVIOCGKEY). A nil device
// (tests, or a listener that never opened) reports no held keys.
func evdevKeyState(dev *os.File) ([]byte, error) {
	if dev == nil {
		return nil, nil
	}
	keys := make([]byte, (keyMax+7)/8)
	// EVIOCGKEY(len) = _IOC(_IOC_READ, 'E', 0x18, len)
	req := uint(0x80000000 | len(keys)<<16 | 0x45<<8 | 0x18)
	for {
		// IoctlSetInt forwards its argument verbatim to ioctl(2), so the
		// pointer's bit pattern is the buffer argument the request expects.
		err := unix.IoctlSetInt(int(dev.Fd()), req, int(uintptr(unsafe.Pointer(&keys[0]))))
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil {
			return nil, err
		}
		return keys, nil
	}
}

// maskFromKeyState maps a held-key bitset to one node's button mask, including
// the virtual volume bits of the handheld's own controls.
func maskFromKeyState(n *inputNode, keys []byte) uint32 {
	binds := evdevBinds
	if n.scheme == SchemeXbox {
		binds = evdevBindsXbox
	}
	var mask uint32
	for code, btn := range binds {
		if keyHeld(keys, code) {
			mask |= 1 << btn
		}
	}
	if !n.external {
		if keyHeld(keys, keyVolumeUp) {
			mask |= 1 << ActionVolumeUp
		}
		if keyHeld(keys, keyVolumeDown) {
			mask |= 1 << ActionVolumeDown
		}
	}
	return mask
}

// keyHeld reports whether code is set in an evdev key bitset.
func keyHeld(keys []byte, code uint16) bool {
	i := int(code) / 8
	return i < len(keys) && keys[i]&(1<<(code%8)) != 0
}

// HotkeyLog reports whether MINIME_HOTKEY_LOG is set; every hotkey stage
// (device events, emissions, handler invocations) logs under it so a dead
// key can be traced to the stage that dropped it.
var HotkeyLog = sync.OnceValue(func() bool {
	return os.Getenv("MINIME_HOTKEY_LOG") != ""
})

func (is *InputService) processNodeEvent(n *inputNode, ev inputEvent) {
	if ev.Type == evSyn {
		// When its queue overflows the kernel drops the events it could not
		// keep and marks the gap with SYN_DROPPED. A key-up may be in the lost
		// batch, which would leave that button held in the mask forever: the
		// UI's auto-repeat would then never stop. Re-read the device state.
		if ev.Code == synDropped {
			is.resyncNode(n)
		}
		return
	}
	if ev.Type == evAbs {
		// A hat direction is a button press like any other: while Menu is
		// held it completes a chord (Menu+direction steps save slots)
		// instead of moving the cursor.
		if pressed := n.setHat(ev.Code, ev.Value); pressed != 0 && is.menuHeld() {
			is.menuChorded.Store(true)
			if s, ok := shortcutForPress(n.buttons(), pressed); ok {
				is.emit(s.Action)
			}
		}
		return
	}
	if ev.Type == evSw {
		if ev.Code == SwitchLid || ev.Code == SwitchHeadphoneInsert {
			if fn := is.switchHandler(); fn != nil {
				fn(ev.Code, ev.Value)
			} else if ev.Code == SwitchLid && ev.Value == 1 {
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

	prev := n.buttons()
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
				if HotkeyLog() {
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
		if HotkeyLog() {
			fmt.Fprintf(os.Stderr, "input: ev code=%d value=%d -> Menu\n", ev.Code, ev.Value)
		}
		is.emit(ShortcutMenu)
	}
}

// processVolumeKey maps the volume rocker to its standalone volume action and to its Menu+Volume brightness chord, tracking the virtual volume bit so the chord matcher sees the key as held. Repeats keep the action the key's press chose, so releasing Menu mid-hold never turns a brightness hold into a volume hold (or the reverse).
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
		if HotkeyLog() {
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

// evdevBind maps an evdev key code to a RetroPad bit for the controller's scheme. The built-in Anbernic controls, like the original handhelds, label face buttons by letter; external pads are treated as Xbox-style with SNES labels, where the left face button is Y and the top one is X.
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
// pad with SNES ABXY labels. Only the face buttons move — the physical X on an
// Xbox-labelled pad is the left face button, which a positional RetroPad mapping
// calls Y, and vice versa. Both BTN_MODE (the guide button) and KEY_MENU open the
// menu; pads that expose neither keep Select+X and Select+Start as their path.
var evdevBindsXbox = func() map[uint16]uint32 {
	binds := maps.Clone(evdevBinds)
	for _, code := range []uint16{307, 308} {
		binds[code] = map[uint32]uint32{
			DeviceIDJoypadX: DeviceIDJoypadY,
			DeviceIDJoypadY: DeviceIDJoypadX,
		}[binds[code]]
	}
	return binds
}()

// WaitForPowerKey reports whether the power button is pressed on any evdev node before timeout. The charger-idle screen runs from the initramfs, before the input service exists, so it needs its own short listener: the power key is the only input it cares about.
func WaitForPowerKey(timeout time.Duration) bool {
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
					util.Kick(pressed)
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

// --- UI input ---

// PadState edge-detects the UI's button mask and auto-repeats a held direction.
//
// It is the one place button edges are derived: shortcuts read the raw per-node
// masks, the UI reads this, and both sample the same device state, so a button
// held through any handoff (menu, dialog, game edit, session end) never
// re-fires as a fresh press.
type PadState struct {
	prevMask    uint32
	repeatDir   uint32
	repeatStart time.Time
	repeatLast  time.Time
	now         func() time.Time // nil: time.Now
}

// poll returns this frame's presses and releases, injecting auto-repeat presses
// for the first held button in dirs — the standard list-scroll feel, a 250ms
// delay then every 60ms.
func (p *PadState) Poll(mask uint32, dirs uint32) (pressed, released uint32) {
	pressed = mask &^ p.prevMask
	released = p.prevMask &^ mask
	p.prevMask = mask

	now := time.Now()
	if p.now != nil {
		now = p.now()
	}
	var dir uint32
	for b := range 32 {
		if dirs&(1<<b) != 0 && mask&(1<<b) != 0 {
			dir = 1 << b
			break
		}
	}
	if dir == 0 {
		p.repeatDir = 0
		return pressed, released
	}
	if dir != p.repeatDir {
		p.repeatDir = dir
		p.repeatStart = now
		p.repeatLast = now
		return pressed, released
	}
	if now.Sub(p.repeatStart) >= 250*time.Millisecond && now.Sub(p.repeatLast) >= 60*time.Millisecond {
		p.repeatLast = now
		pressed |= dir
	}
	return pressed, released
}

// Presses releases any button PadState still holds down. The UI drops its input
// state whenever it is suppressed or unmounted, because the surface that acted
// on a press may be gone when the button comes back up; without this, the next
// surface would see a phantom release.
func (p *PadState) Presses(mask uint32) uint32 {
	pressed, _ := p.Poll(mask, 0)
	return pressed
}

// UIRepeatDirs is the direction set a scrolling list auto-repeats. Device input
// is the only place that knows about repeat timings; nothing else may assume a
// frame rate.
const UIRepeatDirs uint32 = 1<<DeviceIDJoypadUp | 1<<DeviceIDJoypadDown | 1<<DeviceIDJoypadLeft | 1<<DeviceIDJoypadRight
