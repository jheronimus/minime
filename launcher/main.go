package main

import (
	"errors"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/ebitenutil"
	"github.com/hajimehoshi/ebiten/v2/vector"
)

type app struct {
	platform      *PlatformService
	input         *InputService
	audio         *AudioService
	browser       *Browser
	menu          *Menu
	session       *GameSession
	settings      *SettingsStore
	prevMenuHeld  bool
	prevXHeld     bool
	menuComboUsed bool
	showFPS       bool
}

func (a *app) toggleMenu() {
	if a.menu.IsOpen() {
		a.menu.Close()
		if a.session != nil {
			a.session.Resume()
		}
		return
	}
	title := "System Menu"
	if a.session != nil {
		a.session.Pause()
		title = a.session.Title()
	}
	a.menu.Open(a.session != nil, title)
}

func (a *app) closeSession() {
	if a.session == nil {
		return
	}
	a.menu.SetCoreOptions(nil)
	_ = a.session.Close()
	a.session = nil
	ebiten.SetTPS(60)
}

func (a *app) pollGlobalHotkeys() {
	if a.input == nil {
		return
	}

	// Desktop/simulator fallback: detect ActionMenu+X combo and ActionMenu release.
	if runtime.GOOS != "linux" {
		raw := a.input.RawState()
		held := (raw & (1 << ActionMenu)) != 0
		xHeld := (raw & (1 << DeviceIDJoypadX)) != 0
		if held && xHeld && !a.prevXHeld {
			a.menuComboUsed = true
			a.showFPS = !a.showFPS
		}
		if !a.prevMenuHeld && held {
			a.menuComboUsed = false
		}
		if a.prevMenuHeld && !held && !a.menuComboUsed {
			a.toggleMenu()
		}
		a.prevMenuHeld = held
		a.prevXHeld = xHeld
	}

	for {
		select {
		case ev := <-a.input.Events():
			switch ev {
			case HotkeyMenu:
				a.toggleMenu()
			case HotkeyToggleFPS:
				a.showFPS = !a.showFPS
			case HotkeyVolumeUp, HotkeyVolumeDown:
				if a.platform != nil {
					a.platform.AdjustVolume(ev == HotkeyVolumeUp)
					if runtime.GOOS != "linux" && a.session != nil && a.session.audioPlayer != nil {
						a.session.audioPlayer.SetVolume(float64(a.platform.Volume()) / 100.0)
					}
				}
			case HotkeyBrightnessUp:
				if a.platform != nil {
					a.platform.AdjustBrightness(true)
				}
			case HotkeyBrightnessDown:
				if a.platform != nil {
					a.platform.AdjustBrightness(false)
				}
			case HotkeyPowerSuspend:
				if a.platform != nil {
					if a.session != nil {
						a.session.pauseAudio()
					}
					_ = a.platform.Suspend()
					if a.session != nil {
						a.session.resumeAudio()
					}
				}
			}
		default:
			return
		}
	}
}

func (a *app) Update() error {
	a.pollGlobalHotkeys()

	if a.menu != nil && a.menu.IsOpen() {
		switch a.menu.Update() {
		case MenuActionClose:
			if a.session != nil {
				a.session.Resume()
			}
		case MenuActionQuitGame:
			a.closeSession()
		}
		return nil
	}

	if a.session != nil {
		err := a.session.Update()
		if errors.Is(err, ebiten.Termination) {
			a.closeSession()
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
			Settings:  a.settings,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "launch error: %v\n", err)
			a.browser.SetStatus(err.Error())
			return nil
		}
		a.session = session
		a.menu.SetCoreOptions(session)
	}
	return nil
}

func (a *app) Draw(screen *ebiten.Image) {
	switch {
	case a.menu != nil && a.menu.IsOpen():
		a.menu.Draw(screen)
	case a.session != nil:
		a.session.Draw(screen)
	default:
		a.browser.Draw(screen)
	}
	if a.showFPS {
		vector.FillRect(screen, 8, 6, 84, 18, color.RGBA{0, 0, 0, 180}, false)
		ebitenutil.DebugPrintAt(screen, fmt.Sprintf("FPS: %.1f", ebiten.ActualFPS()), 12, 8)
	}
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

// appRoot returns the persistent app directory root: /mnt/sdcard on handhelds, "." elsewhere.
func appRoot() string {
	if _, err := os.Stat("/mnt/sdcard"); err == nil {
		return "/mnt/sdcard"
	}
	return "."
}

func main() {
	if handled, code := HandleCLI(os.Args[1:]); handled {
		os.Exit(code)
	}

	if runtime.GOOS == "linux" {
		if root := appRoot(); root != "." {
			_ = os.Chdir(root)
		}
		initMusl()
	}

	if err := EnsureDirs("."); err != nil {
		fmt.Fprintf(os.Stderr, "failed to create directories: %v\n", err)
		os.Exit(1)
	}

	settings := NewSettingsStore(DefaultSettingsPath())

	platform := NewPlatformService()
	platform.BindSettings(settings)
	defer func() {
		_ = platform.Close()
	}()

	wifi := NewWiFiService(settings)
	defer func() {
		_ = wifi.Close()
	}()

	bt := NewBluetoothService(settings)
	defer func() {
		_ = bt.Close()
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

	browser := NewBrowser("roms", input)
	defer func() {
		_ = browser.Close()
	}()

	scraper := NewScraper(settings, wifi, "roms", browser.InvalidateArt, browser.SetStatus)
	defer func() {
		_ = scraper.Close()
	}()
	browser.SetScraper(scraper)

	menu := NewMenu(platform, input, wifi, bt)
	menu.BindAccounts(settings, scraper)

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
		menu:     menu,
		settings: settings,
	}
	defer a.closeSession()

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
				// Route the raw symbol address through a Go pointer slot rather
				// than converting uintptr to unsafe.Pointer directly (go vet).
				var p *uintptr
				*(*uintptr)(unsafe.Pointer(&p)) = addr
				*p = namePtr
			}
		}
		break
	}
}
