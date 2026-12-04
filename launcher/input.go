package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/hajimehoshi/ebiten/v2"
)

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
	// raise it directly.
	ShortcutSuspend
)

// Shortcut describes one default button chord and the action it performs.
// defaultShortcuts is the single definition of the defaults: chord dispatch,
// the emulation holds in frame.go and the key tester all read this table, so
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
	evKey         = 0x01
	evSw          = 0x05
	keyPower      = 116
	keyVolumeUp   = 115
	keyVolumeDown = 114
	keyMenu       = 316
	keyMenuAlt    = 139
	swLid         = 0x00
)

type inputEvent struct {
	Sec   int64
	Usec  int64
	Type  uint16
	Code  uint16
	Value int32
}

// InputService manages input from both Linux evdev devices and desktop keyboard/gamepad.
type InputService struct {
	buttonMask  atomic.Uint32
	published   atomic.Uint32 // mask the app loop blessed for the emulation goroutine
	menuChorded atomic.Bool   // the current Menu press belongs to a chord
	prevMask    uint32        // desktop poll state, app-goroutine confined
	events      chan ShortcutAction
	stopCh      chan struct{}
	closeOnce   sync.Once
	wg          sync.WaitGroup
}

// NewInputService initializes device input listeners.
func NewInputService() *InputService {
	svc := &InputService{
		events: make(chan ShortcutAction, 16),
		stopCh: make(chan struct{}),
	}

	if runtime.GOOS == "linux" {
		if paths, err := filepath.Glob("/dev/input/event*"); err == nil {
			for _, path := range paths {
				svc.wg.Go(func() {
					svc.listenDevice(path)
				})
			}
		}
	}

	return svc
}

// Events returns the receive-only channel for shortcut notifications.
func (is *InputService) Events() <-chan ShortcutAction {
	return is.events
}

// Close terminates background evdev listeners and waits for them to exit.
func (is *InputService) Close() error {
	is.closeOnce.Do(func() {
		close(is.stopCh)
	})
	is.wg.Wait()
	return nil
}

// RawState returns the full button + virtual action bitmask (including ActionMenu).
func (is *InputService) RawState() uint32 {
	mask := is.buttonMask.Load()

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

// Publish snapshots the effective input mask for the emulation goroutine.
// RawState reaches into Ebiten's input API, which belongs to the game thread,
// so the app loop publishes once per frame and off-thread readers use the
// published value.
func (is *InputService) Publish() { is.published.Store(is.RawState()) }

// Snapshot returns the mask last published by the app loop.
func (is *InputService) Snapshot() uint32 { return is.published.Load() }

// State returns the published 16-bit RetroPad button bitmask.
// Game inputs are suppressed while ActionMenu is held so hotkey combos don't leak to the core.
func (is *InputService) State() uint16 {
	mask := is.Snapshot()
	if (mask & (1 << ActionMenu)) != 0 {
		return 0
	}
	return uint16(mask)
}

// Poll maintains the shortcut chord state on desktop, where Ebiten owns the
// keyboard and gamepad input. On Linux the evdev listeners run the same table
// through processEvent, so Poll is a no-op there.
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

func (is *InputService) listenDevice(path string) {
	file, err := os.Open(path)
	if err != nil {
		// A silent failure here quietly kills every key the device carries —
		// e.g. a udev permission change hiding the volume rocker.
		fmt.Fprintf(os.Stderr, "input: cannot open %s: %v\n", path, err)
		return
	}
	defer func() {
		_ = file.Close()
	}()

	done := make(chan struct{})
	var closeWatcher sync.WaitGroup
	// Wait for the closer goroutine to exit before returning from listenDevice.
	defer closeWatcher.Wait()
	defer close(done)

	closeWatcher.Go(func() {
		select {
		case <-is.stopCh:
			_ = file.Close()
		case <-done:
		}
	})

	var ev inputEvent
	for {
		if err := binary.Read(file, binary.LittleEndian, &ev); err != nil {
			if hotkeyLog() && !errors.Is(err, io.EOF) {
				fmt.Fprintf(os.Stderr, "input: %s stopped: %v\n", path, err)
			}
			return
		}
		is.processEvent(ev)
	}
}

// hotkeyLog reports whether MINIME_HOTKEY_LOG is set; every hotkey stage
// (device events, emissions, handler invocations) logs under it so a dead
// key can be traced to the stage that dropped it.
var hotkeyLog = sync.OnceValue(func() bool {
	return os.Getenv("MINIME_HOTKEY_LOG") != ""
})

func (is *InputService) processEvent(ev inputEvent) {
	if ev.Type == evSw && ev.Code == swLid && ev.Value == 1 {
		is.emit(ShortcutSuspend)
		return
	}
	if ev.Type != evKey {
		return
	}

	if ev.Code == keyPower && ev.Value == 1 {
		is.emit(ShortcutSuspend)
		return
	}

	if ev.Code == keyVolumeUp || ev.Code == keyVolumeDown {
		is.processVolumeKey(ev)
		return
	}

	// Joypad buttons and virtual Menu key (ignore repeat events ev.Value == 2).
	if ev.Value > 1 {
		return
	}
	btn, ok := evdevBinds[ev.Code]
	if !ok {
		return
	}

	prev := is.buttonMask.Load()
	if ev.Value == 1 {
		if btn == ActionMenu {
			// A Menu press starts a fresh chord unless another shortcut key
			// is already held: then it is a chord modifier press.
			is.menuChorded.Store(prev&shortcutKeys != 0)
		} else if prev&(1<<ActionMenu) != 0 {
			// Any button used while Menu is held is a chord, so the menu
			// must not open on release. Matching chords fire their action.
			is.menuChorded.Store(true)
			if s, ok := shortcutForPress(prev, 1<<btn); ok {
				if hotkeyLog() {
					fmt.Fprintf(os.Stderr, "input: ev code=%d value=%d -> %s\n", ev.Code, ev.Value, s.Label)
				}
				is.emit(s.Action)
			}
		}
		is.buttonMask.Or(1 << btn)
		return
	}

	is.buttonMask.And(^(1 << btn))
	if btn == ActionMenu && !is.menuChorded.Swap(false) {
		if hotkeyLog() {
			fmt.Fprintf(os.Stderr, "input: ev code=%d value=%d -> Menu\n", ev.Code, ev.Value)
		}
		is.emit(ShortcutMenu)
	}
}

// processVolumeKey maps the volume rocker to its standalone volume action and
// to its Menu+Volume brightness chord, tracking the virtual volume bit so the
// chord matcher sees the key as held.
func (is *InputService) processVolumeKey(ev inputEvent) {
	bit := uint32(1) << ActionVolumeUp
	action, chord := ShortcutVolumeUp, ShortcutBrightnessUp
	if ev.Code == keyVolumeDown {
		bit = 1 << ActionVolumeDown
		action, chord = ShortcutVolumeDown, ShortcutBrightnessDown
	}

	switch ev.Value {
	case 0:
		is.buttonMask.And(^bit)
	case 1:
		menu := is.buttonMask.Load()&(1<<ActionMenu) != 0
		is.buttonMask.Or(bit)
		fired := action
		if menu {
			is.menuChorded.Store(true)
			fired = chord
		}
		if hotkeyLog() {
			fmt.Fprintf(os.Stderr, "input: ev code=%d value=%d menu=%v -> %s\n",
				ev.Code, ev.Value, menu, shortcutLabel(fired))
		}
		is.emit(fired)
	default:
		// Key repeat keeps a standalone volume hold moving, but never repeats
		// the brightness chord.
		if is.buttonMask.Load()&(1<<ActionMenu) == 0 {
			is.emit(action)
		}
	}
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
	314: DeviceIDJoypadSelect, 14: DeviceIDJoypadSelect, 54: DeviceIDJoypadSelect, // BTN_SELECT, KEY_BACKSPACE, KEY_RIGHTSHIFT
	310: DeviceIDJoypadL, 16: DeviceIDJoypadL, // BTN_TL, KEY_Q
	311: DeviceIDJoypadR, 18: DeviceIDJoypadR, // BTN_TR, KEY_E
	312:     DeviceIDJoypadL2,                   // BTN_TL2
	313:     DeviceIDJoypadR2,                   // BTN_TR2
	keyMenu: ActionMenu, keyMenuAlt: ActionMenu, // BTN_MODE, KEY_MENU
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
