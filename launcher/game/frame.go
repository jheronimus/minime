package game

import (
	"sync"
	"unsafe"
)

// frame is one converted picture in 32-bit RGBA.
type frame struct {
	width  int
	height int
	rgba   []byte
}

// converter turns a core's buffer into RGBA and carries the scratch slots the
// presenter reads.
//
// Three slots cover the three states a picture can be in: being converted,
// waiting for the presenter, and referenced by the frame the presenter shows.
// The producer never waits: a frame the presenter has not collected is
// replaced, so a slow frame costs one repeated picture instead of a stall.
type converter struct {
	format uint32

	mu      sync.Mutex
	pending frame
	shown   frame
	slots   [3]frame
	next    int
}

// publish converts one callback frame into the next scratch slot.
func (c *converter) publish(data unsafe.Pointer, width, height, pitch int) {
	if data == nil || width <= 0 || height <= 0 || pitch <= 0 {
		return
	}
	if uintptr(data) == hwFrameBufferValid {
		// Only a hardware-rendered core sends this, and no such core runs here.
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	dst := c.slot(width, height)
	src := unsafe.Slice((*byte)(data), height*pitch)

	switch c.format {
	case pixelFormatRGB565:
		convert16Bit(dst, src, width, height, pitch, &rgba565)
	case pixelFormatXRGB8888:
		convertXRGB8888(dst, src, width, height, pitch)
	default:
		convert16Bit(dst, src, width, height, pitch, &rgba1555)
	}
	c.pending = frame{width: width, height: height, rgba: dst}
}

// slot returns a scratch buffer no reader references.
func (c *converter) slot(width, height int) []byte {
	need := width * height * 4
	for i := range c.slots {
		idx := (c.next + i) % len(c.slots)
		s := &c.slots[idx]
		if sameBytes(s.rgba, c.pending.rgba) || sameBytes(s.rgba, c.shown.rgba) {
			continue
		}
		c.next = (idx + 1) % len(c.slots)
		if cap(s.rgba) < need {
			s.rgba = make([]byte, need)
		}
		return s.rgba[:need]
	}
	// Three slots and at most two references make this unreachable; reusing
	// one is better than stalling the core.
	idx := c.next
	c.next = (idx + 1) % len(c.slots)
	s := &c.slots[idx]
	if cap(s.rgba) < need {
		s.rgba = make([]byte, need)
	}
	return s.rgba[:need]
}

// take hands the newest frame to the presenter.
func (c *converter) take() (frame, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending.rgba == nil {
		return frame{}, false
	}
	c.shown, c.pending = c.pending, frame{}
	return c.shown, true
}

// sameBytes reports whether two slices address the same buffer.
func sameBytes(a, b []byte) bool {
	return len(a) > 0 && len(b) > 0 && &a[0] == &b[0]
}
