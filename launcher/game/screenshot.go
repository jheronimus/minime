package game

import (
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Screenshots live in a screenshots/ directory at the card root. System screenshots (launcher and menus) go to the boot card's directory only; game screenshots go under screenshots/<rom title>/ on the card the game came from. The archive form is systemN.png, numbered independently per directory.
func ScreenshotRoot(root string) string { return filepath.Join(root, "screenshots") }

func gameScreenshotDir(root, romPath string) string {
	return filepath.Join(ScreenshotRoot(root), GameTitle(romPath))
}

// nextScreenshotPath returns the first free systemN.png path in dir.
func NextScreenshotPath(dir string) (string, error) {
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
func WriteScreenshotPNG(path string, frame Frame) error {
	if frame.Width <= 0 || frame.Height <= 0 || len(frame.RGBA) < frame.Width*frame.Height*4 {
		return errors.New("invalid screenshot frame")
	}
	img := image.NewRGBA(image.Rect(0, 0, frame.Width, frame.Height))
	copy(img.Pix, frame.orientedRGBA())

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

// Screenshot writes the game's last presented frame into its per-title screenshots folder on the same card as the ROM.
func (s *GameSession) Screenshot() (string, error) {
	frame := s.frames.shown()
	if frame.RGBA == nil {
		return "", errors.New("no frame to capture")
	}
	dir := gameScreenshotDir(filepath.Dir(s.game.SaveDir()), s.title)
	path, err := NextScreenshotPath(dir)
	if err != nil {
		return "", err
	}
	if err := WriteScreenshotPNG(path, frame); err != nil {
		return "", err
	}
	return path, nil
}
