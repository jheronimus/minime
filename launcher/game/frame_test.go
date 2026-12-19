package game

import (
	"bytes"

	"testing"
	"unsafe"
)

func TestVideoConverterConvert(t *testing.T) {
	tests := []struct {
		name   string
		format uint32
		width  int
		height int
		pitch  int
		src    []byte
		want   []byte
	}{
		{
			name:   "RGB565 pure red and green with pitch padding",
			format: PixelFormatRGB565,
			width:  2,
			height: 1,
			pitch:  6, // 4 bytes pixel data + 2 bytes padding
			// Pixel 0: 0xF800 (R=31,G=0,B=0); Pixel 1: 0x07E0 (R=0,G=63,B=0)
			src:  []byte{0x00, 0xF8, 0xE0, 0x07, 0xAA, 0xBB},
			want: []byte{255, 0, 0, 255, 0, 255, 0, 255},
		},
		{
			name:   "0RGB1555 pure red and blue",
			format: PixelFormat0RGB1555,
			width:  2,
			height: 1,
			pitch:  4,
			// Pixel 0: 0x7C00 (R=31,G=0,B=0); Pixel 1: 0x001F (R=0,G=0,B=31)
			src:  []byte{0x00, 0x7C, 0x1F, 0x00},
			want: []byte{255, 0, 0, 255, 0, 0, 255, 255},
		},
		{
			name:   "XRGB8888 BGRA little-endian to RGBA",
			format: PixelFormatXRGB8888,
			width:  1,
			height: 1,
			pitch:  4,
			src:    []byte{0x10, 0x20, 0x30, 0x00}, // B=0x10, G=0x20, R=0x30
			want:   []byte{0x30, 0x20, 0x10, 255},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dst := make([]byte, tt.width*tt.height*4)
			frame := convertFrame(dst, unsafe.Pointer(&tt.src[0]), tt.width, tt.height, tt.pitch, tt.format)
			if frame.Width != tt.width || frame.Height != tt.height {
				t.Fatalf("got %dx%d, want %dx%d", frame.Width, frame.Height, tt.width, tt.height)
			}
			if !bytes.Equal(frame.RGBA, tt.want) {
				t.Fatalf("RGBA = %v, want %v", frame.RGBA, tt.want)
			}
		})
	}

	dst := make([]byte, 16)
	if got := convertFrame(dst, nil, 2, 2, 4, PixelFormatRGB565); got.Width != 0 || got.RGBA != nil {
		t.Fatalf("expected empty Frame on nil data, got %+v", got)
	}
}

// TestFrameBufferNeverTears pins the contract thumbnails and screenshots rely
// on: the published frame is never a buffer the producer writes into, so a
// reader that copies it under the lock always sees one whole frame.
func TestFrameBufferNeverTears(t *testing.T) {
	var b frameBuffer
	for gen := range 4 {
		buf := b.begin(2, 2)
		for i := range buf {
			buf[i] = byte(gen)
		}
		b.end(convertFrame(buf, unsafe.Pointer(&buf[0]), 2, 2, 8, PixelFormatXRGB8888))
	}
	if _, ok := b.take(); !ok {
		t.Fatal("take should report the published frame")
	}

	shown := b.shown()
	if len(shown.RGBA) == 0 {
		t.Fatal("shown should report the presented frame")
	}
	// Converting through every scratch slot must not disturb the frame the
	// presenter shows: with only two buffers the producer laps back onto it.
	copyOfShown := append([]byte(nil), shown.RGBA...)
	for gen := range 6 {
		buf := b.begin(2, 2)
		for i := range buf {
			buf[i] = byte(gen + 1)
		}
		b.end(convertFrame(buf, unsafe.Pointer(&buf[0]), 2, 2, 8, PixelFormatXRGB8888))
	}
	if !bytes.Equal(shown.RGBA, copyOfShown) {
		t.Fatal("a new conversion overwrote the frame the presenter shows")
	}

	var empty frameBuffer
	if _, ok := empty.take(); ok {
		t.Fatal("take on a fresh buffer should report nothing")
	}
	if empty.shown().RGBA != nil {
		t.Fatal("shown on a fresh buffer should be empty")
	}
}
