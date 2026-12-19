// frame.go carries a converted core frame to the presenter: the pixel-format
// conversion, the lookup tables, and the scratch slots the producer and the
// UI thread exchange through.
package game

import (
	"sync"
	"unsafe"
)

type Frame struct {
	Width  int
	Height int
	RGBA   []byte
	// FlipY marks the rows as stored bottom-up, which is what a GL readback
	// hands back. The presenter folds it into the draw transform, so nothing on
	// the CPU ever has to reverse them; the consumers that need a top-down image
	// (screenshots, thumbnails) call orientedRGBA instead.
	FlipY bool
}

// orientedRGBA returns pixels in top-down row order. A frame the presenter took
// straight from the GPU is only flipped by the geometry, so the copy is owed to
// whoever needs real rows. Frames already top-down are returned as-is.
func (f Frame) orientedRGBA() []byte {
	if !f.FlipY {
		return f.RGBA
	}
	stride := f.Width * 4
	out := make([]byte, f.Width*f.Height*4)
	for y := range f.Height {
		copy(out[y*stride:(y+1)*stride], f.RGBA[(f.Height-1-y)*stride:(f.Height-y)*stride])
	}
	return out
}

// convertFrame expands a raw Libretro framebuffer into an RGBA frame in dst,
// which must hold width*height*4 bytes.
//
// Cores hand us 16-bit or 32-bit pixels; Ebiten only accepts 8-bit RGBA, so a
// conversion is unavoidable (minarch and Ludo avoid it by uploading the native
// format to GL). The tables turn the 16-bit expand into one lookup and one
// 32-bit store per pixel; the previous per-channel bit-twiddling cost ~2.3 ms
// per frame on the handheld, which was a sixth of the frame budget.
func convertFrame(dest []byte, frameData unsafe.Pointer, width, height, pitch int, pixelFormat uint32) Frame {
	if frameData == nil || width <= 0 || height <= 0 || pitch <= 0 {
		return Frame{}
	}

	sourceBytes := unsafe.Slice((*byte)(frameData), height*pitch)

	switch pixelFormat {
	case PixelFormatRGB565:
		lutOnce.Do(buildRGBATables)
		convert16Bit(dest, sourceBytes, width, height, pitch, &rgba565)
	case PixelFormatXRGB8888:
		convertXRGB8888(dest, sourceBytes, width, height, pitch)
	case PixelFormat0RGB1555:
		lutOnce.Do(buildRGBATables)
		convert16Bit(dest, sourceBytes, width, height, pitch, &rgba1555)
	}

	return Frame{Width: width, Height: height, RGBA: dest[:width*height*4]}
}

var (
	lutOnce  sync.Once
	rgba565  [65536]uint32 // RGB565 -> RGBA8
	rgba1555 [65536]uint32 // 0RGB1555 -> RGBA8
)

func expand5(v uint32) uint32 { return v<<3 | v>>2 }
func expand6(v uint32) uint32 { return v<<2 | v>>4 }

func buildRGBATables() {
	for v := range 65536 {
		r := uint32(v>>11) & 0x1F
		g := uint32(v>>5) & 0x3F
		b := uint32(v) & 0x1F
		rgba565[v] = expand5(r) | expand6(g)<<8 | expand5(b)<<16 | 0xFF000000

		r = uint32(v>>10) & 0x1F
		g = uint32(v>>5) & 0x1F
		b = uint32(v) & 0x1F
		rgba1555[v] = expand5(r) | expand5(g)<<8 | expand5(b)<<16 | 0xFF000000
	}
}

// convert16Bit expands 16-bit pixels through a precomputed RGBA table. The tight row path reads and writes 32 bits at a time, so each pixel is one load, one table lookup and one store.
func convert16Bit(dest, sourceBytes []byte, width, height, pitch int, table *[65536]uint32) {
	out := unsafe.Slice((*uint32)(unsafe.Pointer(&dest[0])), width*height)
	if pitch == width*2 {
		in := unsafe.Slice((*uint16)(unsafe.Pointer(&sourceBytes[0])), width*height)
		for i, v := range in {
			out[i] = table[v]
		}
		return
	}
	for y := range height {
		row := sourceBytes[y*pitch:]
		base := y * width
		for x := range width {
			o := x * 2
			out[base+x] = table[uint16(row[o])|uint16(row[o+1])<<8]
		}
	}
}

// convertXRGB8888 rotates each XRGB word into RGBA in place: the core writes B,G,R,X and Ebiten wants R,G,B,A.
func convertXRGB8888(dest, sourceBytes []byte, width, height, pitch int) {
	out := unsafe.Slice((*uint32)(unsafe.Pointer(&dest[0])), width*height)
	for y := range height {
		row := sourceBytes[y*pitch:]
		base := y * width
		if pitch == width*4 {
			in := unsafe.Slice((*uint32)(unsafe.Pointer(&row[0])), width)
			for x, v := range in {
				out[base+x] = 0xFF000000 | (v&0xFF)<<16 | (v & 0xFF00) | (v>>16)&0xFF
			}
			continue
		}
		for x := range width {
			v := *(*uint32)(unsafe.Pointer(&row[x*4]))
			out[base+x] = 0xFF000000 | (v&0xFF)<<16 | (v & 0xFF00) | (v>>16)&0xFF
		}
	}
}

// frameBuffer takes converted frames from the emulation goroutine to the
// presenter. Three scratch slots cover the three states a frame can be in:
// being filled, waiting for the presenter, and referenced by the frame the
// presenter shows. begin never hands out a slot pending or frame still
// references, so a conversion can never tear a thumbnail or screenshot taken
// from them.
//
// The producer never waits: a frame the display has not collected yet is
// overwritten, so the presenter always shows the newest image and one slow core
// frame costs a repeated picture instead of a stall.
type frameBuffer struct {
	mu          sync.Mutex
	pending     Frame // newest complete frame, waiting for the presenter
	frame       Frame // the frame the presenter currently shows
	pendingSlot int   // scratch index pending aliases, 0 = none (slots are 1-based)
	frameSlot   int   // scratch index frame aliases, 0 = none
	writeSlot   int   // scratch index the producer is filling, 0 = none
	scratch     [3]Frame
	next        int // next scratch candidate, 0-based
}

// begin returns the producer's buffer for a width×height frame. The slot it
// picks is recorded so end can publish the right one; only the producer calls
// begin/end, always paired on the emulation goroutine.
func (b *frameBuffer) begin(width, height int) []byte {
	need := width * height * 4
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.scratch {
		idx := (b.next + i) % len(b.scratch)
		slot := idx + 1
		if slot == b.pendingSlot || slot == b.frameSlot {
			continue
		}
		b.writeSlot = slot
		b.next = (idx + 1) % len(b.scratch)
		if cap(b.scratch[idx].RGBA) < need {
			b.scratch[idx].RGBA = make([]byte, need)
		}
		return b.scratch[idx].RGBA[:need]
	}
	// Unreachable: three slots, at most two referenced. Fall back to the next
	// candidate rather than stall the core.
	idx := b.next
	b.writeSlot = idx + 1
	b.next = (idx + 1) % len(b.scratch)
	if cap(b.scratch[idx].RGBA) < need {
		b.scratch[idx].RGBA = make([]byte, need)
	}
	return b.scratch[idx].RGBA[:need]
}

// end publishes the frame the producer just converted.
func (b *frameBuffer) end(f Frame) {
	b.mu.Lock()
	b.pending = f
	b.pendingSlot = b.writeSlot
	b.writeSlot = 0
	b.mu.Unlock()
}

// take hands the newest frame to the presenter and releases the previous one.
func (b *frameBuffer) take() (Frame, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending.RGBA == nil {
		return Frame{}, false
	}
	b.frame, b.frameSlot = b.pending, b.pendingSlot
	b.pending, b.pendingSlot = Frame{}, 0
	return b.frame, true
}

// shown returns the frame the presenter is showing.
func (b *frameBuffer) shown() Frame {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.frame
}
