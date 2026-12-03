package main

import (
	"sync"
	"unsafe"

	"github.com/hajimehoshi/ebiten/v2"
)

// Frame contains a 32-bit RGBA pixel buffer ready for screen presentation.
type Frame struct {
	Width  int
	Height int
	RGBA   []byte
}

// VideoConverter converts raw Libretro framebuffers into RGBA frames.
//
// Cores hand us 16-bit or 32-bit pixels; Ebiten only accepts 8-bit RGBA, so a
// conversion is unavoidable (minarch and Ludo avoid it by uploading the native
// format to GL). The tables turn the 16-bit expand into one lookup and one
// 32-bit store per pixel; the previous per-channel bit-twiddling cost ~2.3 ms
// per frame on the handheld, which was a sixth of the frame budget.
type VideoConverter struct {
	rgba []byte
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

// Convert converts raw core framebuffer data into standard 32-bit RGBA format.
func (vc *VideoConverter) Convert(frameData unsafe.Pointer, width, height, pitch int, pixelFormat uint32) Frame {
	if frameData == nil || width <= 0 || height <= 0 || pitch <= 0 {
		return Frame{}
	}

	neededBytes := width * height * 4
	if len(vc.rgba) < neededBytes {
		vc.rgba = make([]byte, neededBytes)
	}

	sourceBytes := unsafe.Slice((*byte)(frameData), height*pitch)
	dest := vc.rgba[:neededBytes]

	if pixelFormat == PixelFormatRGB565 || pixelFormat == PixelFormat0RGB1555 {
		lutOnce.Do(buildRGBATables)
	}

	switch pixelFormat {
	case PixelFormatRGB565:
		convert16Bit(dest, sourceBytes, width, height, pitch, &rgba565)
	case PixelFormatXRGB8888:
		convertXRGB8888(dest, sourceBytes, width, height, pitch)
	case PixelFormat0RGB1555:
		convert16Bit(dest, sourceBytes, width, height, pitch, &rgba1555)
	}

	return Frame{
		Width:  width,
		Height: height,
		RGBA:   dest,
	}
}

// convert16Bit expands 16-bit pixels through a precomputed RGBA table. The
// tight row path reads and writes 32 bits at a time, so each pixel is one load,
// one table lookup and one store.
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

// convertXRGB8888 rotates each XRGB word into RGBA in place: the core writes
// B,G,R,X and Ebiten wants R,G,B,A.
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

// FrameRenderer handles drawing video frames to the Ebitengine screen with aspect-fit scaling.
type FrameRenderer struct {
	cachedImage *ebiten.Image
	prof        *frameProfiler
}

// Draw scales and centers a frame onto the destination screen preserving target aspect ratio.
func (r *FrameRenderer) Draw(screen *ebiten.Image, frame Frame, aspectRatio float64) {
	if frame.Width > 0 && frame.Height > 0 && len(frame.RGBA) >= frame.Width*frame.Height*4 {
		if r.cachedImage == nil || r.cachedImage.Bounds().Dx() != frame.Width || r.cachedImage.Bounds().Dy() != frame.Height {
			r.cachedImage = ebiten.NewImage(frame.Width, frame.Height)
		}
		start := r.prof.now()
		r.cachedImage.WritePixels(frame.RGBA)
		r.prof.record(&r.prof.upload, start)
	}

	if r.cachedImage == nil {
		return
	}

	sb := screen.Bounds()
	cw, ch := float64(r.cachedImage.Bounds().Dx()), float64(r.cachedImage.Bounds().Dy())

	ar := aspectRatio
	if ar <= 0 {
		ar = cw / ch
	}

	// The aspect override reshapes the effective source size; fitRect finds
	// the letterboxed box, and the real frame stretches over it.
	effW := int(ch*ar + 0.5)
	scale, ox, oy := fitRect(effW, int(ch), sb.Dx(), sb.Dy())
	boxW, boxH := float64(effW)*scale, ch*scale

	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterNearest}
	opts.GeoM.Scale(boxW/cw, boxH/ch)
	opts.GeoM.Translate(float64(sb.Min.X)+float64(ox), float64(sb.Min.Y)+float64(oy))

	start := r.prof.now()
	screen.DrawImage(r.cachedImage, opts)
	r.prof.record(&r.prof.present, start)
}

// Close releases the GPU texture backing the cached frame.
func (r *FrameRenderer) Close() {
	if r.cachedImage != nil {
		r.cachedImage.Deallocate()
		r.cachedImage = nil
	}
}
