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

// Virtual action bits above RetroPad (DeviceIDJoypadR3 = 15).
const (
	ActionMenu uint32 = DeviceIDJoypadR3 + 1
)

// HotkeyEvent represents an intercepted action combination (e.g. Menu + Volume).
type HotkeyEvent int

const (
	HotkeyNone HotkeyEvent = iota
	HotkeyMenu
	HotkeyVolumeUp
	HotkeyVolumeDown
	HotkeyBrightnessUp
	HotkeyBrightnessDown
	HotkeyPowerSuspend
	HotkeyToggleFPS
)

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
	buttonMask   atomic.Uint32
	published    atomic.Uint32 // mask the app loop blessed for the emulation goroutine
	menuChorded  atomic.Bool
	prevMenuHeld bool // desktop-only chord state, app-goroutine confined
	prevXHeld    bool // desktop-only chord state, app-goroutine confined
	events       chan HotkeyEvent
	stopCh       chan struct{}
	closeOnce    sync.Once
	wg           sync.WaitGroup
}

// NewInputService initializes device input listeners.
func NewInputService() *InputService {
	svc := &InputService{
		events: make(chan HotkeyEvent, 16),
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

// Events returns the receive-only channel for hotkey notifications.
func (is *InputService) Events() <-chan HotkeyEvent {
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

// Poll maintains the desktop Menu-chord state machine and emits hotkey
// events. Call once per frame from the app loop; on Linux the evdev listeners
// run the same machine in processEvent, so Poll is a no-op there.
func (is *InputService) Poll() {
	if runtime.GOOS == "linux" {
		return
	}
	raw := is.RawState()
	held := raw&(1<<ActionMenu) != 0
	xHeld := raw&(1<<DeviceIDJoypadX) != 0
	if held && xHeld && !is.prevXHeld {
		is.menuChorded.Store(true)
		is.emit(HotkeyToggleFPS)
	}
	if !is.prevMenuHeld && held {
		is.menuChorded.Store(false)
	}
	if held && (raw&(1<<DeviceIDJoypadL) != 0 || raw&(1<<DeviceIDJoypadR) != 0) {
		// Menu+L1/R1 drive the fast-forward/rewind holds, never the menu.
		is.menuChorded.Store(true)
	}
	if is.prevMenuHeld && !held && !is.menuChorded.Swap(false) {
		is.emit(HotkeyMenu)
	}
	is.prevMenuHeld = held
	is.prevXHeld = xHeld
}

func (is *InputService) emit(ev HotkeyEvent) {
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

var hotkeyNames = map[HotkeyEvent]string{
	HotkeyMenu:           "Menu",
	HotkeyVolumeUp:       "VolumeUp",
	HotkeyVolumeDown:     "VolumeDown",
	HotkeyBrightnessUp:   "BrightnessUp",
	HotkeyBrightnessDown: "BrightnessDown",
	HotkeyPowerSuspend:   "Suspend",
	HotkeyToggleFPS:      "ToggleFPS",
}

func (is *InputService) processEvent(ev inputEvent) {
	if ev.Type == evSw && ev.Code == swLid && ev.Value == 1 {
		is.emit(HotkeyPowerSuspend)
		return
	}
	if ev.Type != evKey {
		return
	}

	if ev.Code == keyPower && ev.Value == 1 {
		is.emit(HotkeyPowerSuspend)
		return
	}

	if (ev.Code == keyVolumeUp || ev.Code == keyVolumeDown) && (ev.Value == 1 || ev.Value == 2) {
		menu := (is.buttonMask.Load() & (1 << ActionMenu)) != 0
		var action HotkeyEvent
		switch {
		case menu && ev.Code == keyVolumeUp:
			is.menuChorded.Store(true)
			action = HotkeyBrightnessUp
		case menu:
			is.menuChorded.Store(true)
			action = HotkeyBrightnessDown
		case ev.Code == keyVolumeUp:
			action = HotkeyVolumeUp
		default:
			action = HotkeyVolumeDown
		}
		if hotkeyLog() {
			fmt.Fprintf(os.Stderr, "input: ev code=%d value=%d menu=%v -> %s\n",
				ev.Code, ev.Value, menu, hotkeyNames[action])
		}
		is.emit(action)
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
	if ev.Value == 1 {
		if btn == ActionMenu {
			// Menu press starts a fresh chord detection unless L1/R1 are
			// already held: those are the fast-forward/rewind holds.
			if is.buttonMask.Load()&((1<<DeviceIDJoypadL)|(1<<DeviceIDJoypadR)) == 0 {
				is.menuChorded.Store(false)
			}
		} else if (is.buttonMask.Load() & (1 << ActionMenu)) != 0 {
			// Menu chords never open the menu on release: Menu+X toggles FPS,
			// Menu+L1/R1 are the fast-forward/rewind holds.
			is.menuChorded.Store(true)
			if btn == DeviceIDJoypadX {
				is.emit(HotkeyToggleFPS)
			}
		}
		is.buttonMask.Or(1 << btn)
	} else {
		is.buttonMask.And(^(1 << btn))
		if btn == ActionMenu && !is.menuChorded.Swap(false) {
			if hotkeyLog() {
				fmt.Fprintf(os.Stderr, "input: ev code=%d value=%d -> Menu\n", ev.Code, ev.Value)
			}
			is.emit(HotkeyMenu)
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
