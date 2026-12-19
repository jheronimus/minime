package shell

import (
	"path/filepath"

	"github.com/hajimehoshi/ebiten/v2"

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/util"
)

// takeScreenshot stores a running game's frame. Menus and the launcher use the system path because their content lives in the Ebiten screen, not the core frame queue.
func (a *App) takeScreenshot() {
	path, err := a.session.Screenshot()
	if err != nil {
		a.osd.Show(platform.Notice{
			Title:     "Screenshot failed",
			Subtitle:  err.Error(),
			Placement: platform.PlacementTopLeft,
		})
		return
	}
	a.osd.Show(platform.Notice{
		Icon:      platform.IconCheck,
		Title:     "Screenshot saved",
		Subtitle:  filepath.Base(filepath.Dir(path)) + "/" + filepath.Base(path),
		Placement: platform.PlacementTopLeft,
	})
}

// requestSystemScreenshot defers the capture to Draw, after every overlay has been composited. The toast is shown only once the pixels are safely on disk.
func (a *App) requestSystemScreenshot() { a.screenshotRequested = true }

func (a *App) captureSystemScreenshot(screen *ebiten.Image) {
	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	if w <= 0 || h <= 0 {
		return
	}
	pixels := make([]byte, w*h*4)
	screen.ReadPixels(pixels)
	path, err := game.NextScreenshotPath(game.ScreenshotRoot(util.AppRoot()))
	if err == nil {
		err = game.WriteScreenshotPNG(path, game.Frame{Width: w, Height: h, RGBA: pixels})
	}
	if err != nil {
		a.osd.Show(platform.Notice{Title: "Screenshot failed", Subtitle: err.Error(), Placement: platform.PlacementTopLeft})
		return
	}
	a.osd.Show(platform.Notice{
		Icon:      platform.IconCheck,
		Title:     "Screenshot saved",
		Subtitle:  filepath.Base(path),
		Placement: platform.PlacementTopLeft,
	})
}
