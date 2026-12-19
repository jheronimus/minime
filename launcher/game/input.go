package game

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

// evKey is EV_KEY, the event type button presses arrive on.
const evKey = 0x01

// The buttons a core asks for, as RetroPad ids.
const (
	btnB      uint16 = 0
	btnY      uint16 = 1
	btnSelect uint16 = 2
	btnStart  uint16 = 3
	btnUp     uint16 = 4
	btnDown   uint16 = 5
	btnLeft   uint16 = 6
	btnRight  uint16 = 7
	btnA      uint16 = 8
	btnX      uint16 = 9
	btnL      uint16 = 10
	btnR      uint16 = 11
	btnL2     uint16 = 12
	btnR2     uint16 = 13
	btnL3     uint16 = 14
	btnR3     uint16 = 15
)

// keyBindings maps the evdev codes of the handheld's own controls to RetroPad
// buttons. The board reports the d-pad both as KEY_* and as BTN_DPAD_*, and the
// face buttons both as BTN_* and as keys, so one table covers both spellings.
var keyBindings = map[uint16]uint16{
	103: btnUp, 544: btnUp,
	108: btnDown, 545: btnDown,
	105: btnLeft, 546: btnLeft,
	106: btnRight, 547: btnRight,
	305: btnA, 45: btnA,
	304: btnB, 44: btnB,
	308: btnX, 31: btnX,
	307: btnY, 30: btnY,
	315: btnStart, 28: btnStart,
	314: btnSelect, 14: btnSelect, 54: btnSelect, 278: btnSelect,
	310: btnL, 16: btnL,
	311: btnR, 18: btnR,
	312: btnL2,
	313: btnR2,
}

// inputEvent is one evdev event in the kernel's layout. The timestamp is part
// of the struct and not of the answer, but the kernel will not read the event
// into anything smaller.
type inputEvent struct {
	_     int64
	_     int64
	kind  uint16
	code  uint16
	value int32
}

// input reads the attached evdev nodes and publishes one RetroPad mask.
//
// The core reads the mask once per frame from its own goroutine, and a reader
// only ever replaces the mask, so a slow device can never stall a frame.
type input struct {
	mu    sync.Mutex
	nodes map[string]uint32
	mask  atomic.Uint32
	files []*os.File
}

// openInput starts a reader on every evdev node that carries gamepad buttons.
func openInput() *input {
	in := &input{nodes: make(map[string]uint32)}
	paths, _ := filepath.Glob("/dev/input/event*")
	for _, path := range paths {
		if !isGamepadNode(path) {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		in.files = append(in.files, f)
		in.nodes[path] = 0
		go in.read(f, path)
	}
	return in
}

// read consumes one node's events and merges its held buttons into the mask.
func (in *input) read(f *os.File, path string) {
	var ev inputEvent
	for {
		if err := binary.Read(f, binary.LittleEndian, &ev); err != nil {
			if !errors.Is(err, os.ErrClosed) {
				_ = f.Close()
			}
			in.mu.Lock()
			delete(in.nodes, path)
			in.mu.Unlock()
			return
		}
		if ev.kind != evKey || ev.value > 1 {
			continue
		}
		bit, ok := keyBindings[ev.code]
		if !ok {
			continue
		}
		in.mu.Lock()
		if ev.value == 1 {
			in.nodes[path] |= 1 << bit
		} else {
			in.nodes[path] &^= 1 << bit
		}
		var merged uint32
		for _, held := range in.nodes {
			merged |= held
		}
		in.mask.Store(merged)
		in.mu.Unlock()
	}
}

// poll exists because the ABI requires the callback; the mask is the state.
func (in *input) poll() {}

// state answers one button query. Ports above zero read nothing, because only
// the handheld's own controls drive a game here.
func (in *input) state(port int, id uint16) int16 {
	if port != 0 {
		return 0
	}
	mask := in.mask.Load()
	if id == deviceIDJoypadMask {
		return int16(mask)
	}
	if id > btnR3 {
		return 0
	}
	return int16(mask >> id & 1)
}

// close releases every reader. The close is what ends a blocked read.
func (in *input) close() {
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, f := range in.files {
		_ = f.Close()
	}
	in.files = nil
}

// isGamepadNode reports whether a node exposes gamepad buttons. The handheld's
// own controls are KEY_*-based and carry no unique id, so they must be accepted
// alongside an external pad's BTN_GAMEPAD range.
func isGamepadNode(path string) bool {
	fields := strings.Fields(readNodeAttr(path, "capabilities/key"))
	// sysfs prints the bitmap high word first, so a word's bit base is its
	// distance from the end. BTN_SOUTH (304) opens the gamepad range.
	for i, field := range fields {
		var v uint64
		for _, c := range strings.TrimPrefix(field, "0x") {
			v <<= 4
			if c >= 'a' {
				v |= uint64(c-'a') + 10
			} else {
				v |= uint64(c - '0')
			}
		}
		base := (len(fields) - 1 - i) * 64
		if base <= 304 && 304 < base+64 && v&(1<<(304-base)) != 0 {
			return true
		}
	}
	return false
}

// readNodeAttr reads one sysfs attribute of an evdev node.
func readNodeAttr(path, attr string) string {
	data, err := os.ReadFile(filepath.Join("/sys/class/input", filepath.Base(path), "device", attr))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
