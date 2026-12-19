package game

import (
	"testing"
	"unsafe"
)

// TestConvert16BitExpandsThroughTheTable pins the two 16-bit formats: a white
// pixel is opaque white, a black pixel is opaque black, and the low channel
// survives the expansion.
func TestConvert16BitExpandsThroughTheTable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value uint16
		want  uint32
	}{
		{"565 white", 0xFFFF, 0xFFFFFFFF},
		{"565 black", 0x0000, 0xFF000000},
		{"565 pure red", 0xF800, 0xFF0000FF},
		{"1555 white", 0x7FFF, 0xFFFFFFFF},
		{"1555 black", 0x0000, 0xFF000000},
	} {
		src := make([]byte, 2)
		*(*uint16)(unsafe.Pointer(&src[0])) = tc.value
		dst := make([]byte, 4)
		table := &rgba565
		if tc.name[0] == '1' {
			table = &rgba1555
		}
		convert16Bit(dst, src, 1, 1, 2, table)
		got := *(*uint32)(unsafe.Pointer(&dst[0]))
		if got != tc.want {
			t.Fatalf("%s: got %#08x, want %#08x", tc.name, got, tc.want)
		}
	}
}

// TestConvertXRGBRotatesChannels pins the 32-bit path: the core writes B,G,R,X
// from the top byte down, and the presenter reads the word as A,B,G,R, so the
// red channel lands at the top of the word and blue at the bottom.
func TestConvertXRGBRotatesChannels(t *testing.T) {
	src := []byte{0x10, 0x20, 0x30, 0xFF} // as stored: B=10 G=20 R=30 X=FF
	dst := make([]byte, 4)
	convertXRGB8888(dst, src, 1, 1, 4)
	got := *(*uint32)(unsafe.Pointer(&dst[0]))
	if got != 0xFF102030 {
		t.Fatalf("got %#08x, want %#08x", got, uint32(0xFF102030))
	}
}

// TestConvert16BitRespectsRowPadding pins the pitch path: a core may hand back
// rows longer than the picture, and the extra bytes must not shift the image.
func TestConvert16BitRespectsRowPadding(t *testing.T) {
	// Two rows of two pixels, each row padded with two bytes of junk.
	src := []byte{
		0xFF, 0xFF, 0xFF, 0xFF, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
	dst := make([]byte, 4*4)
	convert16Bit(dst, src, 2, 2, 6, &rgba565)
	pixels := unsafe.Slice((*uint32)(unsafe.Pointer(&dst[0])), 4)
	for i, want := range []uint32{0xFFFFFFFF, 0xFFFFFFFF, 0xFF000000, 0xFF000000} {
		if pixels[i] != want {
			t.Fatalf("pixel %d: got %#08x, want %#08x", i, pixels[i], want)
		}
	}
}

// TestConverterKeepsShownFrameIntact pins the reason there are three scratch
// slots: a frame the presenter still shows must not be overwritten while the
// core converts the next one.
func TestConverterKeepsShownFrameIntact(t *testing.T) {
	c := &converter{format: pixelFormat0RGB1555}
	first := make([]byte, 4)
	second := make([]byte, 4)

	c.publish(unsafe.Pointer(&first[0]), 1, 1, 2)
	shown, ok := c.take()
	if !ok {
		t.Fatal("no frame after the first publish")
	}
	copied := shown
	copied.rgba[0], copied.rgba[1], copied.rgba[2], copied.rgba[3] = 0xDE, 0xAD, 0xBE, 0xEF

	c.publish(unsafe.Pointer(&second[0]), 1, 1, 2)
	if copied.rgba[0] != 0xDE || copied.rgba[3] != 0xEF {
		t.Fatal("the conversion overwrote the frame the presenter shows")
	}
}

// TestConverterIgnoresEmptyFrames pins that a null buffer, which a core sends
// while it has nothing to draw, does not replace the picture on screen.
func TestConverterIgnoresEmptyFrames(t *testing.T) {
	c := &converter{format: pixelFormat0RGB1555}
	first := make([]byte, 4)
	c.publish(unsafe.Pointer(&first[0]), 1, 1, 2)
	c.publish(nil, 1, 1, 2)
	if _, ok := c.take(); !ok {
		t.Fatal("the empty callback replaced the frame that was already there")
	}
}
