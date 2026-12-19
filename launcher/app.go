package main

import (
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ebitengine/oto/v3"
	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/inpututil"

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/platform"
)

// The card layout and the one core this build runs. Doc 14 has the folders;
// doc 07 has the ABI.
const (
	bootCard = "/mnt/sdcard"
	gbCore   = "/usr/lib/libretro/gambatte_libretro.so"

	// probeInterval paces the endpoint reads. One of them spawns amixer, which
	// costs about 20ms on this SoC, so a per-frame read would cap the frame
	// loop at 50fps.
	probeInterval = time.Second
)

// app is the Ebiten game. It is the screen switch: the game once one runs, the
// platform state while none does. Every other decision belongs to a domain.
type app struct {
	p        *platform.Platform
	pres     presenter
	sess     *game.Session
	player   *oto.Player
	lastRead time.Time
	reason   string

	opening  chan opened
	audio    *platform.Audio
	audioErr error
	routed   platform.Route
}

// opened is the result of the background sound-server connection.
type opened struct {
	audio *platform.Audio
	err   error
}

func (a *app) Update() error {
	if inpututil.IsKeyJustPressed(ebiten.KeyEscape) {
		if a.sess != nil {
			a.stopGame()
			return nil
		}
		return ebiten.Termination
	}
	if time.Since(a.lastRead) >= probeInterval {
		a.lastRead = time.Now()
		a.p.Refresh()
		a.openAudio()
		a.followRoute()
	}
	a.attachAudio()
	if a.sess == nil {
		a.tryLaunch()
	}
	return nil
}

// attachAudio starts the game's playback once the sound server is up.
//
// The open runs in the background because it can stall, and the game may start
// before it returns, so the player cannot be created at launch time: on a cold
// boot that would leave the session silent for its whole life. The player is
// attached here instead, the first frame after the audio exists.
func (a *app) attachAudio() {
	if a.audio == nil || a.sess == nil || a.player != nil {
		return
	}
	a.player = a.audio.NewPlayer(a.sess.Sound())
	if a.player != nil {
		a.player.Play()
	}
}

func (a *app) Draw(screen *ebiten.Image) {
	if a.sess == nil {
		a.pres.wait(screen, statusLines(a.p, a.reason))
		return
	}
	if w, h, rgba, ok := a.sess.Take(); ok {
		a.pres.upload(w, h, rgba)
	}
	a.pres.present(screen)
}

func (a *app) Layout(int, int) (int, int) { return width, height }

// tryLaunch starts the first game it finds, once, and reports why when it
// cannot. A boot with no card or no core still shows the device state.
func (a *app) tryLaunch() {
	if a.reason != "" {
		return
	}
	rom, system := findGame(a.p)
	if rom == "" {
		a.reason = "no game found in roms/"
		log.Print(a.reason)
		return
	}
	core := coreFor(system)
	if core == "" {
		a.reason = "no core for " + system
		log.Print(a.reason)
		return
	}
	if _, err := os.Stat(core); err != nil {
		a.reason = "core not installed: " + filepath.Base(core)
		log.Print(a.reason)
		return
	}
	sess, rate, err := game.Open(game.Config{
		CorePath:  core,
		ROMPath:   rom,
		SystemDir: filepath.Join(bootCard, "bios"),
		SaveDir:   filepath.Join(bootCard, "saves"),
	})
	if err != nil {
		a.reason = "launch: " + err.Error()
		log.Printf("launch %s: %v", rom, err)
		return
	}
	log.Printf("playing %s (%s) at %d Hz", rom, system, rate)
	sess.Start()
	a.sess = sess
	a.attachAudio()
}

// stopGame ends the session and puts the platform state back on screen.
func (a *app) stopGame() {
	if a.sess == nil {
		return
	}
	if a.player != nil {
		a.player.PauseAndStopReading()
		a.player = nil
	}
	if err := a.sess.Close(); err != nil {
		log.Printf("close session: %v", err)
	}
	a.sess = nil
	a.reason = "press a key to play again"
}

// findGame picks the first ROM this build can run. The browser of doc 19
// replaces this walk; until it exists the choice is a flat sort, so the folder
// is filtered by whether a core exists rather than by alphabetical order.
func findGame(p *platform.Platform) (rom, system string) {
	for _, card := range p.Storage {
		matches, _ := filepath.Glob(filepath.Join(card.Root, "roms", "*", "*"))
		for _, path := range matches {
			system := filepath.Base(filepath.Dir(path))
			if coreFor(system) == "" || strings.HasPrefix(filepath.Base(path), ".") {
				continue
			}
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				return path, system
			}
		}
	}
	return "", ""
}

// coreFor maps a ROM folder to its core. Gambatte runs the Game Boy, the Game
// Boy Color and the Super Game Boy.
func coreFor(system string) string {
	switch system {
	case "gb", "gbc":
		return gbCore
	}
	return ""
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
