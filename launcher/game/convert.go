package game

import "unsafe"

// convert16Bit expands 16-bit pixels through a table that holds the finished
// RGBA word, so each pixel costs one load, one lookup and one store. The
// previous per-channel bit maths cost about a sixth of the frame budget.
func convert16Bit(dst, src []byte, width, height, pitch int, table *[65536]uint32) {
	out := unsafe.Slice((*uint32)(unsafe.Pointer(&dst[0])), width*height)
	if pitch == width*2 {
		in := unsafe.Slice((*uint16)(unsafe.Pointer(&src[0])), width*height)
		for i, v := range in {
			out[i] = table[v]
		}
		return
	}
	for y := range height {
		row := src[y*pitch:]
		base := y * width
		for x := range width {
			o := x * 2
			out[base+x] = table[uint16(row[o])|uint16(row[o+1])<<8]
		}
	}
}

// convertXRGB8888 rotates each word from B,G,R,X to R,G,B,A.
func convertXRGB8888(dst, src []byte, width, height, pitch int) {
	out := unsafe.Slice((*uint32)(unsafe.Pointer(&dst[0])), width*height)
	for y := range height {
		row := src[y*pitch:]
		base := y * width
		for x := range width {
			v := *(*uint32)(unsafe.Pointer(&row[x*4]))
			out[base+x] = 0xFF000000 | (v&0xFF)<<16 | (v & 0xFF00) | (v>>16)&0xFF
		}
	}
}

// The two tables hold every value a 16-bit core can send.
var (
	rgba565  [65536]uint32 // RGB565 -> RGBA8
	rgba1555 [65536]uint32 // 0RGB1555 -> RGBA8
)

func init() {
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

// expand5 and expand6 stretch a short channel to eight bits by repeating its
// high bits, so 31 becomes 255 rather than 248.
func expand5(v uint32) uint32 { return v<<3 | v>>2 }
func expand6(v uint32) uint32 { return v<<2 | v>>4 }
