// Command minime is the launcher. It currently draws the platform state alone,
// so the display path can be checked on a device before any other domain exists.
package main

import (
	"fmt"
	"image/color"
	"log"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/ebitenutil"

	"github.com/jheronimus/minime/launcher/platform"
)

const (
	width  = 640
	height = 480

	// probeInterval paces the endpoint reads. One of them spawns amixer, which
	// costs about 20ms on this SoC, so a per-frame read would cap the frame
	// loop at 50fps.
	probeInterval = time.Second
)

type app struct {
	p        *platform.Platform
	lastRead time.Time

	opening  chan opened
	audio    *platform.Audio
	audioErr error
	routed   platform.Route
}

func main() {
	initMusl()
	runtimeCache()

	path := filepath.Join(os.Getenv("HOME"), ".minime", "platform.json")
	p, err := platform.Load(path)
	if err != nil {
		log.Print(err)
	}
	p.Refresh()

	if err := ebiten.RunGame(&app{p: p}); err != nil {
		log.Fatal(err)
	}
}

// runtimeCache moves Mesa's shader cache to RAM before the GL context exists.
// The card is FAT, and Mesa reads this path during Ebiten's GL initialization.
func runtimeCache() {
	dir := "/dev/shm/minime-shader-cache"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	_ = os.Setenv("MESA_SHADER_CACHE_DIR", dir)
}

func (a *app) Update() error {
	if ebiten.IsKeyPressed(ebiten.KeyEscape) {
		return ebiten.Termination
	}
	if time.Since(a.lastRead) >= probeInterval {
		a.lastRead = time.Now()
		a.p.Refresh()
		a.openAudio()
		a.followRoute()
	}
	return nil
}

// opened is the result of the background sound-server connection.
type opened struct {
	audio *platform.Audio
	err   error
}

// openAudio connects to the sound server on its own goroutine.
//
// Oto reports readiness only after PulseAudio accepts the playback stream, and
// that call can stall on this device. Opening it from the frame loop or from
// main would then stop the launcher, so the work runs apart and the result is
// picked up when it arrives. No audio is a working launcher without sound.
func (a *app) openAudio() {
	if a.opening != nil || a.audio != nil {
		return
	}
	ch := make(chan opened, 1)
	a.opening = ch
	go func() {
		out, err := platform.Open()
		ch <- opened{audio: out, err: err}
	}()
}

func (a *app) followRoute() {
	if a.audio == nil {
		select {
		case res := <-a.opening:
			a.opening = nil
			a.audio, a.audioErr = res.audio, res.err
		default:
		}
		if a.audio == nil {
			return
		}
	}
	if a.routed == a.p.Audio {
		return
	}
	if err := a.audio.SetRoute(a.p.Audio, a.p.Volume); err != nil {
		log.Printf("audio: route %q volume %d: %v", a.p.Audio, a.p.Volume, err)
		a.audioErr = err
		return
	}
	a.routed, a.audioErr = a.p.Audio, nil
}

func (a *app) Draw(screen *ebiten.Image) {
	screen.Fill(color.RGBA{0x1e, 0x1e, 0x1c, 0xff})

	y := float64(24)
	line := func(format string, args ...any) {
		ebitenutil.DebugPrintAt(screen, fmt.Sprintf(format, args...), 24, int(y))
		y += 20
	}

	line("audio   %s", a.p.Audio)
	line("video   %s", a.p.Video)
	line("")
	line("hdmi %v  headphones %v  bt-audio %v", a.p.HDMI, a.p.Headphones, a.p.BluetoothAudio)
	line("audio   open=%v routed=%s err=%v", a.audio != nil, a.routed, a.audioErr)
	line("charger %v  battery %d", a.p.Charger, a.p.Battery)
	line("brightness %d  volume %d  wifi %v  bt %v", a.p.Brightness, a.p.Volume, a.p.WiFi, a.p.Bluetooth)
	line("")
	for _, c := range a.p.Storage {
		line("card  %s  %s", c.Root, c.Device)
	}
	for _, g := range a.p.Controls {
		line("pad   %s  %s", g.Device, g.Name)
	}
}

// initMusl fills the libc process-name pointers before any GL or DRM call. A
// purego binary bypasses musl's __libc_start_main, so they stay NULL, and Mesa
// queries them while it selects a device: the lookup returns 0 and GBM calls a
// null pointer.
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
			if err != nil || addr == 0 {
				continue
			}
			var slot *uintptr
			*(*uintptr)(unsafe.Pointer(&slot)) = addr
			*slot = namePtr
		}
		return
	}
}

func (a *app) Layout(int, int) (int, int) {
	return width, height
}
