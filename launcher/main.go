package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/hajimehoshi/ebiten/v2"
)

type app struct {
	platform *PlatformService
	input    *InputService
	audio    *AudioService
	browser  *Browser
	session  *GameSession
}

func (a *app) Update() error {
	if a.session != nil {
		err := a.session.Update()
		if errors.Is(err, ebiten.Termination) {
			_ = a.session.Close()
			a.session = nil
			ebiten.SetTPS(60)
			return nil
		}
		return err
	}

	if req := a.browser.Update(); req != nil {
		sysDir, _ := filepath.Abs("bios")
		saveDir, _ := filepath.Abs("saves")
		session, err := NewGameSession(SessionConfig{
			CorePath:  req.CorePath,
			ROMPath:   req.ROMPath,
			SystemDir: sysDir,
			SaveDir:   saveDir,
			Platform:  a.platform,
			Input:     a.input,
			Audio:     a.audio,
		})
		if err != nil {
			a.browser.SetStatus(err.Error())
			return nil
		}
		a.session = session
	}
	return nil
}

func (a *app) Draw(screen *ebiten.Image) {
	if a.session != nil {
		a.session.Draw(screen)
		return
	}
	a.browser.Draw(screen)
}

func (a *app) Layout(w, h int) (int, int) {
	if a.session != nil {
		return a.session.Layout(w, h)
	}
	if w <= 0 || h <= 0 {
		return 640, 480
	}
	return w, h
}

func main() {
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/mnt/sdcard"); err == nil {
			_ = os.Chdir("/mnt/sdcard")
		}
		initMusl()
	}

	if err := EnsureDirs("."); err != nil {
		fmt.Fprintf(os.Stderr, "failed to create directories: %v\n", err)
		os.Exit(1)
	}

	platform := NewPlatformService()
	defer func() {
		_ = platform.Close()
	}()

	input := NewInputService()
	defer func() {
		_ = input.Close()
	}()

	audio, err := NewAudioService()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize audio service: %v\n", err)
		os.Exit(1)
	}

	browser, err := NewBrowser("roms", input)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize browser: %v\n", err)
		os.Exit(1)
	}
	defer func() {
		_ = browser.Close()
	}()

	w, h := 640, 480
	st := platform.State()
	if st.DisplayWidth > 0 && st.DisplayHeight > 0 {
		w, h = st.DisplayWidth, st.DisplayHeight
	}

	ebiten.SetWindowTitle("Minime")
	ebiten.SetWindowSize(w, h)
	ebiten.SetWindowResizingMode(ebiten.WindowResizingModeEnabled)
	ebiten.SetTPS(60)

	a := &app{
		platform: platform,
		input:    input,
		audio:    audio,
		browser:  browser,
	}
	defer func() {
		if a.session != nil {
			_ = a.session.Close()
		}
	}()

	if err := ebiten.RunGame(a); err != nil && !errors.Is(err, ebiten.Termination) {
		fmt.Fprintf(os.Stderr, "launcher error: %v\n", err)
		os.Exit(1)
	}
}

// initMusl fixes uninitialized process name pointers in musl libc.
// Purego/non-CGO Go binaries bypass musl's __libc_start_main, leaving __progname
// NULL. Mesa's drirc queries it during GBM startup and crashes if uninitialized.
func initMusl() {
	for _, libName := range []string{"libc.musl-aarch64.so.1", "libc.musl-armhf.so.1", "libc.musl-x86_64.so.1"} {
		libc, err := purego.Dlopen(libName, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			continue
		}
		nameBytes := []byte("minime\x00")
		namePtr := uintptr(unsafe.Pointer(&nameBytes[0]))
		for _, sym := range []string{"program_invocation_name", "program_invocation_short_name", "__progname", "__progname_full"} {
			addr, err := purego.Dlsym(libc, sym)
			if err == nil && addr != 0 {
				var p *uintptr
				*(*uintptr)(unsafe.Pointer(&p)) = addr
				*p = namePtr
			}
		}
		break
	}
}
