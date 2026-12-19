package main

import (
	"fmt"
	"image/color"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/ebitenutil"

	"github.com/jheronimus/minime/launcher/platform"
)

// The logical layout every screen composes into. A panel or a TV scales this
// canvas, so the launcher never formats to the hardware it happens to run on.
const (
	width  = 640
	height = 480
)

// presenter is the video domain's one job: it puts the newest game frame on the
// panel. The game package produces pixels and knows nothing about the screen;
// this decides how those pixels fill it.
type presenter struct {
	texture *ebiten.Image
	frameW  int
	frameH  int
}

// upload takes one frame from the core. A frame of a new size gets a new
// texture, because a core may change resolution mid-run and the old allocation
// would otherwise leak.
func (p *presenter) upload(frameW, frameH int, rgba []byte) {
	if p.texture == nil || p.frameW != frameW || p.frameH != frameH {
		if p.texture != nil {
			p.texture.Deallocate()
		}
		p.texture = ebiten.NewImage(frameW, frameH)
		p.frameW, p.frameH = frameW, frameH
	}
	p.texture.WritePixels(rgba)
}

// present draws the frame the core gave last, scaled to fit and centred.
//
// It runs every frame, not only when a new frame arrives: the screen is not
// cleared between frames, and a core that has produced nothing yet must show
// whatever was on the texture rather than the launcher's status screen.
func (p *presenter) present(screen *ebiten.Image) {
	if p.texture == nil {
		screen.Fill(color.Black)
		return
	}
	bounds := screen.Bounds()
	scale := min(
		float64(bounds.Dx())/float64(p.frameW),
		float64(bounds.Dy())/float64(p.frameH),
	)
	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterNearest}
	opts.GeoM.Scale(scale, scale)
	opts.GeoM.Translate(
		(float64(bounds.Dx())-float64(p.frameW)*scale)/2,
		(float64(bounds.Dy())-float64(p.frameH)*scale)/2,
	)
	screen.DrawImage(p.texture, opts)
}

// wait paints the launcher's own state while no game runs: what the device is,
// and why nothing is playing when nothing is.
func (p *presenter) wait(screen *ebiten.Image, lines []string) {
	screen.Fill(color.RGBA{0x1e, 0x1e, 0x1c, 0xff})
	y := 24
	for _, line := range lines {
		ebitenutil.DebugPrintAt(screen, line, 24, y)
		y += 20
	}
}

// statusLines words the idle screen. The text lives here with the drawing, so
// the orchestrator passes state and never formats it.
func statusLines(p *platform.Platform, reason string) []string {
	lines := []string{
		fmt.Sprintf("audio   %s", p.Audio),
		fmt.Sprintf("video   %s", p.Video),
		"",
		fmt.Sprintf("hdmi %v  headphones %v  bt-audio %v", p.HDMI, p.Headphones, p.BluetoothAudio),
		fmt.Sprintf("charger %v  battery %d", p.Charger, p.Battery),
		fmt.Sprintf("brightness %d  volume %d  wifi %v  bt %v", p.Brightness, p.Volume, p.WiFi, p.Bluetooth),
		"",
	}
	for _, c := range p.Storage {
		lines = append(lines, fmt.Sprintf("card  %s  %s", c.Root, c.Device))
	}
	for _, g := range p.Controls {
		lines = append(lines, fmt.Sprintf("pad   %s  %s", g.Device, g.Name))
	}
	if reason != "" {
		lines = append(lines, "", reason)
	}
	return lines
}
