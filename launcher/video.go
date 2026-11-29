package main

import (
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
type VideoConverter struct {
	rgba []byte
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

	switch pixelFormat {
	case PixelFormatRGB565:
		convert16Bit(dest, sourceBytes, width, height, pitch, true)
	case PixelFormatXRGB8888:
		destIdx := 0
		for y := range height {
			row := sourceBytes[y*pitch:]
			for x := range width {
				offset := x * 4
				dest[destIdx+0] = row[offset+2] // R
				dest[destIdx+1] = row[offset+1] // G
				dest[destIdx+2] = row[offset+0] // B
				dest[destIdx+3] = 255
				destIdx += 4
			}
		}
	case PixelFormat0RGB1555:
		convert16Bit(dest, sourceBytes, width, height, pitch, false)
	}

	return Frame{
		Width:  width,
		Height: height,
		RGBA:   dest,
	}
}

func convert16Bit(dest, sourceBytes []byte, width, height, pitch int, rgb565 bool) {
	destIdx := 0
	for y := range height {
		row := sourceBytes[y*pitch:]
		for x := range width {
			offset := x * 2
			val := uint16(row[offset]) | (uint16(row[offset+1]) << 8)
			b := uint8(val & 0x1F)
			var r, g8 uint8
			if rgb565 {
				r = uint8((val >> 11) & 0x1F)
				g := uint8((val >> 5) & 0x3F)
				g8 = (g << 2) | (g >> 4)
			} else {
				r = uint8((val >> 10) & 0x1F)
				g := uint8((val >> 5) & 0x1F)
				g8 = (g << 3) | (g >> 2)
			}
			dest[destIdx+0] = (r << 3) | (r >> 2)
			dest[destIdx+1] = g8
			dest[destIdx+2] = (b << 3) | (b >> 2)
			dest[destIdx+3] = 255
			destIdx += 4
		}
	}
}

// FrameRenderer handles drawing video frames to the Ebitengine screen with aspect-fit scaling.
type FrameRenderer struct {
	cachedImage *ebiten.Image
}

// Draw scales and centers a frame onto the destination screen preserving target aspect ratio.
func (r *FrameRenderer) Draw(screen *ebiten.Image, frame Frame, aspectRatio float64) {
	if frame.Width > 0 && frame.Height > 0 && len(frame.RGBA) >= frame.Width*frame.Height*4 {
		if r.cachedImage == nil || r.cachedImage.Bounds().Dx() != frame.Width || r.cachedImage.Bounds().Dy() != frame.Height {
			r.cachedImage = ebiten.NewImage(frame.Width, frame.Height)
		}
		r.cachedImage.WritePixels(frame.RGBA)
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

	screen.DrawImage(r.cachedImage, opts)
}

// Close releases the GPU texture backing the cached frame.
func (r *FrameRenderer) Close() {
	if r.cachedImage != nil {
		r.cachedImage.Deallocate()
		r.cachedImage = nil
	}
}
