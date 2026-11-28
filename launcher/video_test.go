package main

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

	var vc VideoConverter
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			frame := vc.Convert(unsafe.Pointer(&tt.src[0]), tt.width, tt.height, tt.pitch, tt.format)
			if frame.Width != tt.width || frame.Height != tt.height {
				t.Fatalf("got %dx%d, want %dx%d", frame.Width, frame.Height, tt.width, tt.height)
			}
			if !bytes.Equal(frame.RGBA, tt.want) {
				t.Fatalf("RGBA = %v, want %v", frame.RGBA, tt.want)
			}
		})
	}

	if got := vc.Convert(nil, 2, 2, 4, PixelFormatRGB565); got.Width != 0 || got.RGBA != nil {
		t.Fatalf("expected empty Frame on nil data, got %+v", got)
	}
}
