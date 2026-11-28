package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestGambatteCore(t *testing.T) {
	coreName := "gambatte_libretro.so"
	if runtime.GOOS == "darwin" {
		coreName = "gambatte_libretro.dylib"
	}
	corePath := filepath.Join("..", ".cache", "cores", coreName)
	if _, err := os.Stat(corePath); err != nil {
		t.Skipf("core not available (%v); run 'task fetch-cores'", err)
	}
	systemDirectory := filepath.Join("..", ".cache", "system")
	saveDirectory := filepath.Join("..", ".cache", "saves")

	testROMs := []string{
		filepath.Join("..", "roms", "gb", "compo", "Tobu Tobu Girl (World) (Unl).zip"),
		filepath.Join("..", "roms", "gb", "compo", "Retroid (World) (Unl).zip"),
		filepath.Join("..", "roms", "gb", "Deadeus (World) (Unl).zip"),
	}

	for _, romPath := range testROMs {
		romName := filepath.Base(romPath)
		t.Run(romName, func(t *testing.T) {
			session, err := NewGameSession(SessionConfig{
				CorePath:  corePath,
				ROMPath:   romPath,
				SystemDir: systemDirectory,
				SaveDir:   saveDirectory,
			})
			if err != nil {
				t.Fatalf("NewGameSession failed: %v", err)
			}
			defer func() {
				_ = session.Close()
			}()

			av := session.core.GetSystemAVInfo()
			if av.Geometry.BaseWidth != 160 || av.Geometry.BaseHeight != 144 {
				t.Errorf("unexpected AV geometry: %dx%d (expected 160x144)", av.Geometry.BaseWidth, av.Geometry.BaseHeight)
			}

			framesRendered := 0
			for range 60 {
				session.core.Run()
				if session.latestFrame.Width > 0 {
					if session.latestFrame.Width != 160 || session.latestFrame.Height != 144 {
						t.Fatalf("unexpected frame size: %dx%d", session.latestFrame.Width, session.latestFrame.Height)
					}
					framesRendered++
				}
			}

			if framesRendered == 0 {
				t.Fatalf("expected rendered frames, got 0")
			}

			audioData := make([]byte, 1024)
			bytesRead, err := session.audioBuf.Read(audioData)
			if err != nil {
				t.Fatalf("audioBuf.Read failed: %v", err)
			}
			if bytesRead != 1024 {
				t.Fatalf("expected 1024 bytes read from audio buffer, got %d", bytesRead)
			}
		})
	}
}
