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
	"github.com/hajimehoshi/ebiten/v2"
)

// main boots the launcher in a fixed order: CLI commands, process/runtime setup, settings, audio warm-up, card probe, the domain loops behind the boot splash, and finally the Ebiten loop.
func main() {
	opts, handled, code := HandleCLI(os.Args[1:])
	if handled {
		os.Exit(code)
	}
	initRuntime()
	prepareDisplayOutput()

	stop, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	settings := bootSettings()
	// The splash scores are harvested for their notes on the main goroutine:
	// scene layout measures text through ui.go's shared cache, which is not
	// safe to touch once the renderers are running.
	bootSnd, shutdownSnd := bootJingle(), shutdownJingle()
	// Audio warms up first: the boot splash starts its clock and its chime
	// together only once the codec is open, so overlapping the card and
	// platform probe with the codec power-up shortens the idle first frame.
	audio := bootAudio(settings, bootSnd, shutdownSnd)
	cards := bootCards()

	// The splash owns the screen while the services start: the pre-Ebiten DRM
	// splash runs build itself once it is up, and the Ebiten boot splash is
	// shown when there is no DRM output to drive.
	var a *app
	build := func() {
		if a != nil {
			return
		}
		var err error
		if a, err = newApp(stop, cards, settings, audio); err != nil {
			fatal(err)
		}
	}

	var splash *splashState
	var splashStop chan struct{}
	if opts.Shutdown {
		// Same path as the menu's Power Off, just without a running app: the
		// shutdown splash plays and the card is released before the power state
		// changes.
		if err := PowerOff(audio.soundsNow, false); err != nil {
			fatal(err)
		}
		return
	}

	// The boot splash is painted through fbdev while Ebiten initializes
	// on the main goroutine. Both renderers share the splash clock, so
	// the handoff does not restart or desynchronize the animation.
	splash = newBootSplash(audio.soundsNow, splashFIFOPath())
	splashStop = make(chan struct{})
	go runFramebufferSplash(splash, splashStop)
	build()
	a.splash = splash
	a.splashStop = splashStop

	// Registered before the Close above so it runs after it: the services and
	// the session have to be gone before the card can be released, and the
	// shutdown splash needs the display back from Ebiten either way.
	defer func() {
		req := a.powerReq.Load()
		if req == powerNone {
			return
		}
		if err := PowerOff(audio.soundsNow, req == powerRestart); err != nil {
			fatal(fmt.Errorf("power: %w", err))
		}
	}()
	defer a.Close()

	a.bootMode()

	bootProfile("ebiten.run.begin")
	if err := ebiten.RunGame(a); err != nil && !errors.Is(err, ebiten.Termination) {
		fatal(fmt.Errorf("launcher: %w", err))
	}
	if a.restartForDisplay {
		// The temporary state is saved before the exec; the next process
		// resumes and removes it.
		if err := RestartUI(a.session, a.currentLaunch); err != nil {
			fatal(fmt.Errorf("restart for display: %w", err))
		}
	}
}

// initRuntime prepares the process: it moves into the persistent app root and fixes the musl process-name pointers before any GL/DRM call, then makes sure the directory layout exists and no stale ROM extraction is left behind.
func initRuntime() {
	initLogging()
	bootProfile("main.start")
	preferRuntimeCache()
	if root := appRoot(); root != "." {
		_ = os.Chdir(root)
	}
	initMusl()
	bootProfile("runtime.ready")

	if err := CheckDirs("."); err != nil {
		fatal(fmt.Errorf("create directories: %w", err))
	}
	// Reclaim ROM extractions from a run that was killed before it could clean
	// up; without this a 32 MB /tmp fills after a handful of power losses.
	sweepStaleTempROMs()
	bootProfile("startup.cleanup.done")
}

// preferRuntimeCache moves regenerable caches off the FAT card. Mesa reads its shader cache during Ebiten/GL initialization, so keeping it on tmpfs avoids card page-in on every boot. An explicit non-card XDG_CACHE_HOME is respected.
func preferRuntimeCache() {
	current := os.Getenv("XDG_CACHE_HOME")
	if current != "" && !strings.HasPrefix(current, "/mnt/sdcard/") {
		return
	}
	dir := "/run/minime-cache"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	_ = os.Setenv("XDG_CACHE_HOME", dir)

	// Mesa resolves its own shader cache independently of XDG_CACHE_HOME and
	// otherwise lands in the root filesystem. A HW-render core compiles far
	// more shaders than the UI does, and 16 MB of /run tmpfs is not enough for
	// them, so the cache churns and shaders are recompiled every frame. /dev/shm
	// is equally RAM-backed with hundreds of MB free.
	shaderDir := "/dev/shm/minime-shader-cache"
	if err := os.MkdirAll(shaderDir, 0o700); err == nil {
		_ = os.Setenv("MESA_SHADER_CACHE_DIR", shaderDir)
	}
}

// bootSettings loads the persisted settings and applies the saved interface theme. It runs before anything that needs the theme or the user's volume.
func bootSettings() *SettingsStore {
	bootProfile("settings.load.begin")
	settings := NewSettingsStore(DefaultSettingsPath())
	useTheme(interfaceThemes[themeIndexByName(settings.Snapshot().InterfaceTheme)].theme)
	bootProfile("settings.load.done")
	return settings
}

// bootCards probes the hardware and both SD slots. The boot card is mounted by the initramfs; cards inserted later are picked up by the cards loop.
func bootCards() *CardManager {
	cards := NewCardManager(appRoot())
	bootProfile("cards.probe.begin")
	cards.Probe()
	bootProfile("cards.probe.done")
	return cards
}

// audioBoot is the background audio warm-up. The codec powers up on the first
// hw_params call, which takes about a second on these SoCs, so it runs off the
// boot path while the splash animates: the splash shows the sound effects as
// soon as they exist instead of waiting for the device.
type audioBoot struct {
	ready chan struct{}
	audio *Audio
	sfx   *SoundEffects
	err   error
}

func bootAudio(settings *SettingsStore, boot, shutdown sound) *audioBoot {
	bootProfile("audio.init.begin")
	b := &audioBoot{ready: make(chan struct{})}
	go func() {
		defer close(b.ready)
		// The launcher may now start before PipeWire; retry the Pulse connection
		// instead of failing the whole boot on the first refused socket. This
		// runs behind the splash, so it never delays Ebiten.
		deadline := time.Now().Add(10 * time.Second)
		var lastErr error
		for {
			a, err := NewAudio(settings, nil)
			if err == nil {
				b.audio = a
				bootProfile("audio.init.done")
				b.sfx = NewSoundEffects(a, settings, boot, shutdown)
				bootProfile("sfx.init.done")
				return
			}
			lastErr = err
			if time.Now().After(deadline) {
				b.err = lastErr
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	return b
}

// soundsNow reports the sound effects once they exist without blocking, and done=true when the warm-up has finished either way.
func (b *audioBoot) soundsNow() (*SoundEffects, bool) {
	select {
	case <-b.ready:
		return b.sfx, true
	default:
		return nil, false
	}
}

// wait blocks until the audio device is initialized.
func (b *audioBoot) wait() (*Audio, *SoundEffects, error) {
	<-b.ready
	if b.err != nil {
		return nil, nil, fmt.Errorf("initialize audio: %w", b.err)
	}
	return b.audio, b.sfx, nil
}

// fatal reports a startup failure and exits.
func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

var bootProfileStart = time.Now()

func bootProfile(stage string) {
	fmt.Fprintf(os.Stderr, "boot-profile elapsed=%s uptime=%s stage=%s\n",
		time.Since(bootProfileStart).Round(time.Millisecond), kernelUptime(), stage)
}

// kernelUptime reports seconds since the kernel started, so the launcher's stages can be lined up with dmesg and the initramfs. It is only for boot diagnostics; the file is cheap to read and never missing on Linux.
func kernelUptime() string {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return "?"
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return "?"
	}
	return fields[0]
}

// initMusl fixes uninitialized process name pointers in musl libc. Purego/non-CGO Go binaries bypass musl's __libc_start_main, leaving __progname NULL. Mesa's drirc queries it during GBM startup and crashes if uninitialized.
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

// cliOptions is the parsed command line the launcher starts with.
type cliOptions struct {
	// Shutdown shows the shutdown splash and powers the device off instead of
	// starting the launcher.
	Shutdown bool
}

// HandleCLI parses the command line and runs the one-shot commands (-update) before the GUI exists. handled is true when the process must exit with code instead of starting the launcher.
func HandleCLI(args []string) (opts cliOptions, handled bool, code int) {
	fs := flag.NewFlagSet("minime", flag.ContinueOnError)
	doUpdate := fs.Bool("update", false, "check and install latest testing release")
	shutdown := fs.Bool("shutdown", false, "display shutdown splash and power off")
	charging := fs.Bool("charging", false, "show the charger-idle screen; exit 0 when POWER asks to boot")
	splashStatus := fs.Bool("splash-status", false, "show the boot splash with progress from a status FIFO")
	statusFIFO := fs.String("status-fifo", "", "FIFO carrying STATUS lines for --splash-status")
	if err := fs.Parse(args); err != nil {
		return opts, true, 2
	}
	opts.Shutdown = *shutdown

	// The charging and expansion screens are initramfs-only: they run before
	// OpenRC, so they take the display directly and must not touch any of the
	// launcher's services.
	if *charging {
		return opts, true, runChargingScreen()
	}
	if *splashStatus {
		return opts, true, runStatusScreen(*statusFIFO)
	}

	if !*doUpdate {
		return opts, false, 0
	}

	ctx := context.Background()
	rootDir := appRoot()

	fmt.Println("[update] checking for testing release...")
	update, err := CheckUpdates(ctx, rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[update] error: %v\n", err)
		return opts, true, 1
	}
	if !update.Available {
		fmt.Printf("[update] already up to date (board=%s commit=%s)\n", update.Board, update.MinimeCommit)
		return opts, true, 0
	}

	fmt.Printf("[update] new testing build available for %s (%d bytes)\n", update.Board, update.AssetSize)
	err = ApplyUpdate(ctx, rootDir, update, func(p UpdateProgress) {
		fmt.Printf("[update] %s\n", p.Message)
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[update] failed: %v\n", err)
		return opts, true, 1
	}
	// Restart through the same path as the menu: shutdown splash first, then the
	// launcher releases the card so init can unmount it cleanly.
	if err := PowerOff(nil, true); err != nil {
		fmt.Fprintf(os.Stderr, "[update] restart failed: %v\n", err)
		return opts, true, 1
	}
	return opts, true, 0
}
