package main

import (
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hajimehoshi/ebiten/v2"
)

// Screenshots live in a screenshots/ directory at the card root. System
// screenshots (launcher and menus) go to the boot card's directory only; game
// screenshots go under screenshots/<rom title>/ on the card the game came from.
// The archive form is system<N>.png, numbered independently per directory.
func screenshotRoot(root string) string { return filepath.Join(root, "screenshots") }

func gameScreenshotDir(root, romPath string) string {
	return filepath.Join(screenshotRoot(root), gameTitle(romPath))
}

// nextScreenshotPath returns the first free systemN.png path in dir.
func nextScreenshotPath(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create screenshot directory: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("read screenshot directory: %w", err)
	}
	highest := 0
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "system") || !strings.HasSuffix(name, ".png") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "system"), ".png"))
		if err == nil && n > highest {
			highest = n
		}
	}
	return filepath.Join(dir, fmt.Sprintf("system%d.png", highest+1)), nil
}

// writeScreenshotPNG encodes frame into path via a temp file and rename.
func writeScreenshotPNG(path string, frame Frame) error {
	if frame.Width <= 0 || frame.Height <= 0 || len(frame.RGBA) < frame.Width*frame.Height*4 {
		return fmt.Errorf("invalid screenshot frame")
	}
	img := image.NewRGBA(image.Rect(0, 0, frame.Width, frame.Height))
	copy(img.Pix, frame.RGBA[:frame.Width*frame.Height*4])

	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create screenshot: %w", err)
	}
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("encode screenshot: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close screenshot: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("store screenshot: %w", err)
	}
	return nil
}

// Screenshot writes the game's last presented frame into its per-title
// screenshots folder on the same card as the ROM.
func (s *GameSession) Screenshot() (string, error) {
	frame, ok := s.frames.Capture()
	if !ok {
		return "", fmt.Errorf("no frame to capture")
	}
	dir := gameScreenshotDir(filepath.Dir(s.saveDir), s.title)
	path, err := nextScreenshotPath(dir)
	if err != nil {
		return "", err
	}
	if err := writeScreenshotPNG(path, frame); err != nil {
		return "", err
	}
	return path, nil
}

// takeScreenshot stores a running game's frame. Menus and the launcher use the
// system path because their content lives in the Ebiten screen, not the core
// frame queue.
func (a *app) takeScreenshot() {
	path, err := a.session.Screenshot()
	if err != nil {
		a.osd.show(NoticeOptions{
			Title:     "Screenshot Failed",
			Subtitle:  err.Error(),
			Placement: noticeTopLeft,
		})
		return
	}
	a.osd.show(NoticeOptions{
		Icon:      IconCheck,
		Title:     "Screenshot Saved",
		Subtitle:  filepath.Base(filepath.Dir(path)) + "/" + filepath.Base(path),
		Placement: noticeTopLeft,
	})
}

// requestSystemScreenshot defers the capture to Draw, after every overlay has
// been composited. The toast is shown only once the pixels are safely on disk.
func (a *app) requestSystemScreenshot() { a.screenshotRequested = true }

func (a *app) captureSystemScreenshot(screen *ebiten.Image) {
	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	if w <= 0 || h <= 0 {
		return
	}
	pixels := make([]byte, w*h*4)
	screen.ReadPixels(pixels)
	path, err := nextScreenshotPath(screenshotRoot(appRoot()))
	if err == nil {
		err = writeScreenshotPNG(path, Frame{Width: w, Height: h, RGBA: pixels})
	}
	if err != nil {
		a.osd.show(NoticeOptions{Title: "Screenshot Failed", Subtitle: err.Error(), Placement: noticeTopLeft})
		return
	}
	a.osd.show(NoticeOptions{
		Icon:      IconCheck,
		Title:     "Screenshot Saved",
		Subtitle:  filepath.Base(path),
		Placement: noticeTopLeft,
	})
}
