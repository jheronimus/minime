package library

import (
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUnmatchedScreenshotUsesNewestNonBlackSavestate(t *testing.T) {
	root := t.TempDir()
	saveDir := filepath.Join(root, "saves")
	romPath := filepath.Join(root, "roms", "gb", "Adventure (USA).gb")
	game := Game{Root: root, System: "gb", Title: "Adventure", Versions: []struct{ Label, Path, RelPath string }{{Path: romPath}}}
	title := GameTitle(romPath)
	oldState := StatePath(saveDir, title, 0)
	newState := StatePath(saveDir, title, 1)
	mustWriteFile(t, oldState, "old state")
	mustWriteFile(t, newState, "new state")

	writeSolidPNG := func(path string, clr color.RGBA) {
		t.Helper()
		img := image.NewRGBA(image.Rect(0, 0, 2, 2))
		for y := range 2 {
			for x := range 2 {
				img.SetRGBA(x, y, clr)
			}
		}
		f, err := os.Create(path)
		if err != nil {
			t.Fatalf("create screenshot: %v", err)
		}
		if err := png.Encode(f, img); err != nil {
			t.Fatalf("encode screenshot: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close screenshot: %v", err)
		}
	}
	writeSolidPNG(ThumbnailPath(saveDir, title, 0), color.RGBA{R: 12, G: 34, B: 56, A: 255})
	writeSolidPNG(ThumbnailPath(saveDir, title, 1), color.RGBA{A: 255})

	older := time.Now().Add(-time.Hour)
	newer := time.Now()
	if err := os.Chtimes(oldState, older, older); err != nil {
		t.Fatalf("set old state time: %v", err)
	}
	if err := os.Chtimes(newState, newer, newer); err != nil {
		t.Fatalf("set new state time: %v", err)
	}

	candidates := savestateThumbnailCandidates(game)
	if len(candidates) != 2 || candidates[0] != ThumbnailPath(saveDir, title, 1) {
		t.Fatalf("thumbnail candidates = %v, want newest first", candidates)
	}
	img := decodeFirstCached(candidates, 0, 0, true)
	if img == nil {
		t.Fatal("expected an older non-black screenshot")
	}
	r, g, b, _ := img.At(0, 0).RGBA()
	if r>>8 != 12 || g>>8 != 34 || b>>8 != 56 {
		t.Fatalf("selected screenshot pixel = %d,%d,%d, want 12,34,56", r>>8, g>>8, b>>8)
	}
}
