package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/jheronimus/minime/launcher/boot"
	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/logger"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/settings"
	"github.com/jheronimus/minime/launcher/shell"

	"github.com/hajimehoshi/ebiten/v2"
)

// main boots the launcher in a fixed order: process setup, settings, audio
// warm-up and card probe, the boot splash, then the shell's Ebiten loop. A
// power request ends the loop and the deferred path plays the shutdown splash
// and releases the card before init unmounts it.
func main() {
	shutdown, handled, code := HandleCLI(os.Args[1:])
	if handled {
		os.Exit(code)
	}
	initRuntime()
	platform.PrepareDisplayOutput()

	// The monitor samples the whole process lifetime, boot included; it is
	// inert unless MINIME_PROFILE is set. pprof is a separate opt-in endpoint.
	monitor := logger.NewMonitor()
	monitor.Start()
	logger.StartPprof()

	stop, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	settings := bootSettings()
	// The splash scores are harvested for their notes on the main goroutine:
	// scene layout measures text through ui.go's shared cache, which is not
	// safe to touch once the renderers are running.
	bootSnd, shutdownSnd := boot.BootJingle(), boot.ShutdownJingle()
	// Audio warms up first: the boot splash starts its clock and its chime
	// together only once the codec is open, so overlapping the card and
	// platform probe with the codec power-up shortens the idle first frame.
	audio := bootAudio(settings, bootSnd, shutdownSnd)
	cards := bootCards()

	if shutdown {
		// Same path as the menu's platform.Power Off, just without a running app: the
		// shutdown splash plays and the card is released before the power state
		// changes.
		if err := boot.PowerOff(audio.soundsNow, false); err != nil {
			fatal(err)
		}
		return
	}

	// The boot splash is painted through fbdev while the shell's services
	// start behind it. Both renderers share the splash clock, so the handoff
	// does not restart or desynchronize the animation; the shell kills the
	// fbdev renderer once Ebiten has drawn its first frame.
	splash := boot.NewBootSplash(audio.soundsNow, boot.SplashFIFOPath())
	splashStop := make(chan struct{})
	go boot.RunFramebufferSplash(splash, splashStop)

	app := shell.NewShell(shell.Config{
		Stop:       stop,
		Cards:      cards,
		Settings:   settings,
		AudioWait:  audio.wait,
		Splash:     splash,
		SplashStop: splashStop,
		Monitor:    monitor,
		NewUpdater: func(onMain func(func()), setStatus func(string), setBusy func(bool)) shell.Updater {
			return boot.NewUpdater(onMain, setStatus, setBusy)
		},
	})
	app.LaunchFromEnv()

	// Registered before Close so it runs after it: the services and the
	// session have to be gone before the card can be released, and the
	// shutdown splash needs the display back from Ebiten either way.
	defer func() {
		req := app.PowerRequest()
		if req == shell.PowerRequestNone {
			return
		}
		if err := boot.PowerOff(audio.soundsNow, req == shell.PowerRequestRestart); err != nil {
			fatal(fmt.Errorf("power: %w", err))
		}
	}()
	defer app.Close()

	logger.Stage("ebiten.run.begin")
	if err := ebiten.RunGame(app); err != nil && !errors.Is(err, ebiten.Termination) {
		fatal(fmt.Errorf("launcher: %w", err))
	}
	if app.RestartForDisplay() {
		// The temporary state is saved before the exec; the next process
		// resumes and removes it.
		if err := boot.RestartUI(app.Session(), app.CurrentLaunch()); err != nil {
			fatal(fmt.Errorf("restart for display: %w", err))
		}
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

// initRuntime prepares the process: logging, the runtime caches, the app-root
// chdir and the musl process-name fixups — all before any GL/DRM call — then
// the directory layout and a sweep of stale ROM extractions.
func initRuntime() {
	logger.Init()
	logger.Stage("main.start")

	// Regenerable caches stay off the FAT card: Mesa reads its shader cache
	// during Ebiten/GL initialization, so tmpfs avoids card page-in on every
	// boot. An explicit non-card XDG_CACHE_HOME is respected.
	if current := os.Getenv("XDG_CACHE_HOME"); current == "" || strings.HasPrefix(current, "/mnt/sdcard/") {
		if err := os.MkdirAll("/run/minime-cache", 0o755); err == nil {
			_ = os.Setenv("XDG_CACHE_HOME", "/run/minime-cache")
			// Mesa resolves its own shader cache independently of
			// XDG_CACHE_HOME and otherwise lands in the root filesystem. A
			// HW-render core compiles far more shaders than the UI does, and
			// 16 MB of /run tmpfs is not enough for them, so the cache churns
			// and shaders are recompiled every frame. /dev/shm is equally
			// RAM-backed with hundreds of MB free.
			if err := os.MkdirAll("/dev/shm/minime-shader-cache", 0o700); err == nil {
				_ = os.Setenv("MESA_SHADER_CACHE_DIR", "/dev/shm/minime-shader-cache")
			}
		}
	}

	if root := settings.AppRoot(); root != "." {
		_ = os.Chdir(root)
	}
	logger.Stage("runtime.ready")

	// initMusl fixes uninitialized process name pointers in musl libc.
	// Purego/non-CGO Go binaries bypass musl's __libc_start_main, leaving
	// __progname NULL. Mesa's drirc queries it during GBM startup and crashes
	// if uninitialized.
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

	if err := platform.CheckDirs("."); err != nil {
		fatal(fmt.Errorf("create directories: %w", err))
	}
	// Reclaim ROM extractions from a run that was killed before it could clean
	// up; without this a 32 MB /tmp fills after a handful of power losses.
	game.SweepStaleTempROMs()
	logger.Stage("startup.cleanup.done")
}

// bootSettings loads the persisted settings. It runs before anything that needs the user's volume.
func bootSettings() *settings.SettingsStore {
	logger.Stage("settings.load.begin")
	store := settings.NewSettingsStore(settings.DefaultSettingsPath())
	logger.Stage("settings.load.done")
	return store
}

// bootCards probes the hardware and both SD slots. The boot card is mounted by the initramfs; cards inserted later are picked up by the cards loop.
func bootCards() *platform.CardManager {
	cards := platform.NewCardManager(settings.AppRoot())
	logger.Stage("cards.probe.begin")
	cards.Probe()
	logger.Stage("cards.probe.done")
	return cards
}

// audioBoot is the background audio warm-up. The codec powers up on the first
// hw_params call, which takes about a second on these SoCs, so it runs off the
// boot path while the splash animates: the splash shows the shell.Sound effects as
// soon as they exist instead of waiting for the device.
type audioBoot struct {
	ready chan struct{}
	audio *platform.Audio
	sfx   *shell.SoundEffects
	err   error
}

func bootAudio(store *settings.SettingsStore, boot, shutdown shell.Sound) *audioBoot {
	logger.Stage("audio.init.begin")
	b := &audioBoot{ready: make(chan struct{})}
	go func() {
		defer close(b.ready)
		// The launcher may now start before PipeWire; retry the Pulse connection
		// instead of failing the whole boot on the first refused socket. This
		// runs behind the splash, so it never delays Ebiten. Each attempt is
		// bounded: a sound server that accepts the connection but never answers
		// must not hold the boot forever, and retrying a wedged server only
		// leaks more half-open clients, so a timeout ends the warm-up.
		// NewAudio bounds the device open itself (five seconds) and returns a
		// usable Audio with a nil output context when it expires. This outer
		// bound therefore has to outlast that inner one, or it discards the very
		// result that keeps volume control alive.
		deadline := time.Now().Add(20 * time.Second)
		var lastErr error
		for {
			type attempt struct {
				a   *platform.Audio
				err error
			}
			ch := make(chan attempt, 1)
			go func() {
				a, err := platform.NewAudio(store, nil)
				ch <- attempt{a, err}
			}()
			select {
			case r := <-ch:
				if r.err == nil {
					b.audio = r.a
					// The saved level must land before the jingle can play, so
					// volume is the one setting restored here rather than with
					// the shell's other services.
					store.Restore(settings.BootSinks{Volume: r.a.RestoreVolume})
					logger.Stage("audio.init.done")
					b.sfx = shell.NewSoundEffects(r.a, store, boot, shutdown)
					logger.Stage("sfx.init.done")
					return
				}
				lastErr = r.err
			case <-time.After(15 * time.Second):
				lastErr = errors.New("audio init timed out")
				b.err = lastErr
				return
			}
			if time.Now().After(deadline) {
				b.err = lastErr
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	return b
}

// soundsNow reports the shell.Sound effects once they exist without blocking, and done=true when the warm-up has finished either way.
func (b *audioBoot) soundsNow() (*shell.SoundEffects, bool) {
	select {
	case <-b.ready:
		return b.sfx, true
	default:
		return nil, false
	}
}

// wait blocks until the audio device is initialized.
func (b *audioBoot) wait() (*platform.Audio, *shell.SoundEffects, error) {
	<-b.ready
	if b.err != nil {
		return nil, nil, fmt.Errorf("initialize audio: %w", b.err)
	}
	return b.audio, b.sfx, nil
}

// HandleCLI parses the command line and runs the one-shot commands (-update) before the GUI exists. shutdown asks main to show the shutdown splash and power off instead of starting the launcher; handled is true when the process must exit with code.
func HandleCLI(args []string) (shutdown, handled bool, code int) {
	fs := flag.NewFlagSet("minime", flag.ContinueOnError)
	doUpdate := fs.Bool("update", false, "check and install latest testing release")
	shutdownFlag := fs.Bool("shutdown", false, "display shutdown splash and power off")
	charging := fs.Bool("charging", false, "show the charger-idle screen; exit 0 when POWER asks to boot")
	splashStatus := fs.Bool("splash-status", false, "show the boot splash with progress from a status FIFO")
	statusFIFO := fs.String("status-fifo", "", "FIFO carrying STATUS lines for --splash-status")
	if err := fs.Parse(args); err != nil {
		return shutdown, true, 2
	}
	shutdown = *shutdownFlag

	// The charging and expansion screens are initramfs-only: they run before
	// OpenRC, so they take the display directly and must not touch any of the
	// launcher's services.
	if *charging {
		return shutdown, true, boot.RunChargingScreen()
	}
	if *splashStatus {
		return shutdown, true, boot.RunStatusScreen(*statusFIFO)
	}

	if !*doUpdate {
		return shutdown, false, 0
	}

	ctx := context.Background()
	rootDir := settings.AppRoot()

	fmt.Println("[update] checking for testing release...")
	update, err := boot.CheckUpdates(ctx, rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[update] error: %v\n", err)
		return shutdown, true, 1
	}
	if !update.Available {
		fmt.Printf("[update] already up to date (board=%s commit=%s)\n", update.Board, update.MinimeCommit)
		return shutdown, true, 0
	}

	fmt.Printf("[update] new testing build available for %s (%d bytes)\n", update.Board, update.AssetSize)
	err = boot.ApplyUpdate(ctx, rootDir, update, func(p shell.UpdateProgress) {
		fmt.Printf("[update] %s\n", p.Message)
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[update] failed: %v\n", err)
		return shutdown, true, 1
	}
	// Restart through the same path as the menu: shutdown splash first, then the
	// launcher releases the card so init can unmount it cleanly.
	if err := boot.PowerOff(nil, true); err != nil {
		fmt.Fprintf(os.Stderr, "[update] restart failed: %v\n", err)
		return shutdown, true, 1
	}
	return shutdown, true, 0
}
