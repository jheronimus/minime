package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	if runtime.GOOS == "linux" {
		if root := appRoot(); root != "." {
			_ = os.Chdir(root)
		}
		initMusl()
	}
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
	if runtime.GOOS != "linux" {
		return
	}
	current := os.Getenv("XDG_CACHE_HOME")
	if current != "" && !strings.HasPrefix(current, "/mnt/sdcard/") {
		return
	}
	dir := "/run/minime-cache"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	_ = os.Setenv("XDG_CACHE_HOME", dir)
}

// bootSettings loads the persisted settings and applies the saved interface theme. It runs before anything that needs the theme or the user's volume.
func bootSettings() *SettingsStore {
	bootProfile("settings.load.begin")
	settings := NewSettingsStore(DefaultSettingsPath())
	useTheme(interfaceThemes[themeIndexByName(settings.Snapshot().InterfaceTheme)].theme)
	bootProfile("settings.load.done")
	return settings
}

// bootCards probes the hardware and both SD slots. The boot card is mounted by the initramfs; cards inserted later are picked up by the cards watch loop.
func bootCards() *CardManager {
	cards := NewCardManager(appRoot())
	bootProfile("cards.probe.begin")
	cards.Probe()
	bootProfile("cards.probe.done")
	// One-time upgrade from the flat "<title>.st<N>" layout; a no-op once run.
	for _, card := range cards.Cards() {
		migrateSavestateLayout(card.SaveDir())
	}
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
	if runtime.GOOS != "linux" {
		return
	}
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

// app is the Ebiten loop main launches: it owns the launcher services, the
// running game session and the screen order (splash, game, launcher, menu,
// dialog, OSD). Behavior lives in the domain modules; this type routes.
type app struct {
	power    *Power
	video    *Video
	input    *InputService
	audio    *Audio
	browser  *Browser
	menu     *Menu
	scraper  *Scraper
	wifi     WiFiBackend
	bt       BluetoothBackend
	session  *GameSession
	settings *SettingsStore
	sfx      *SoundEffects
	splash   *splashState
	// prof times the launcher's own frame pipeline when no game session is
	// running; the session profiler takes over in-game.
	prof     *frameProfiler
	repeater buttonRepeater
	osd      osd
	showFPS  bool
	// screenshotRequested is set by the Menu+B chord and fulfilled in Draw,
	// after the whole frame (including menus and OSD chrome) is composited.
	screenshotRequested bool

	// restartForDisplay is set when HDMI is plugged or unplugged. Ebiten's
	// GBM backend has no runtime output switch, so the launcher re-executes
	// itself and lets prepareDisplayOutput pick the new connector.
	restartForDisplay bool
	// currentLaunch is the request that started the running session, used to
	// resume the game after that re-exec.
	currentLaunch *LaunchRequest

	// Second-card handling: the slot is polled while the launcher is idle and
	// any prompt waits until no game is running.
	cards                   *CardManager
	dialog                  *dialog
	cardPrompted            bool
	settingsChecked         bool
	firstFrameLogged        bool
	launcherFirstDrawLogged bool

	// uiCanvas is the 640x480 logical launcher/menu surface blitted over the
	// HDMI frame so the whole UI scales with the TV output.
	uiCanvas *ebiten.Image

	// paused reports whether the pause shortcut froze the session (the menu's
	// pause is separate).
	paused bool

	// lastChromeStatus is the status bar content from the previous frame; the
	// tray only forces a presented frame when this value actually changes.
	lastChromeStatus StatusBar
	// overlaysActive tracks whether the previous frame presented with an
	// overlay up, so the frame that clears it still gets presented.
	overlaysActive bool

	// stop is cancelled when the service asks the process to shut down.
	stop context.Context

	// dispatch carries functions posted by background workers (settings sync,
	// update download) onto the main goroutine, drained once per Update.
	dispatch chan func()

	// audioBoot and ready let Ebiten start while the services are still being
	// wired behind the splash; ready closes once initServices finishes.
	audioBoot *audioBoot
	ready     chan struct{}

	// splashStop closes the fbdev splash renderer once Ebiten has drawn its
	// first frame, so the two renderers never fight over the panel.
	splashStop     chan struct{}
	splashStopOnce sync.Once

	// powerReq holds a pending power transition. It ends the frame loop so main can
	// run the shutdown splash and release the card. It is atomic because the
	// update download and the low-battery timer can raise it from their own
	// goroutine; closeOnce lets that same path close twice safely.
	powerReq  atomic.Int32
	closeOnce sync.Once
}

// newApp creates the loop's app shell immediately and wires the services in the background, so Ebiten and the framebuffer splash can start without waiting for audio, the browser scan or the D-Bus clients. The splash stays up until both the animation and initServices are done.
func newApp(stop context.Context, cards *CardManager, settings *SettingsStore, audio *audioBoot) (*app, error) {
	ebiten.SetWindowTitle("Minime")
	ebiten.SetWindowResizingMode(ebiten.WindowResizingModeEnabled)
	ebiten.SetTPS(60)
	// Draw only presents frames that changed something; the screen keeps its
	// last content between presents. Every draw path fully covers the screen
	// (the game session fills its own backdrop), so nothing relies on the
	// per-frame clear.
	ebiten.SetScreenClearedEveryFrame(false)

	a := &app{
		settings:  settings,
		stop:      stop,
		cards:     cards,
		audioBoot: audio,
		ready:     make(chan struct{}),
		dispatch:  make(chan func(), 16),
		prof:      newFrameProfiler(),
	}
	// The video domain probes the panel and HDMI and applies the boot-time
	// window layout before the loop starts.
	a.video = NewVideo(VideoDeps{
		OnLayout: func(on bool) {
			if a.browser != nil {
				a.browser.SetHDMIMode(on)
			}
		},
		Reexec: func() { a.restartForDisplay = true },
		Notify: a.notify,
	})
	a.power = NewPower(PowerDeps{
		Settings: settings,
		// A closed lid means sleep only when the handheld screen is still the
		// display; on HDMI the device keeps running on the TV.
		HDMIActive:      a.video.HDMI,
		OnMain:          a.onMain,
		FrozenPlayback:  a.withFrozenPlayback,
		BankState:       a.bankStateForPowerOff,
		Notify:          a.notify,
		PowerOffRequest: a.requestPowerOff,
	})
	go a.initServices()
	return a, nil
}

// initServices builds every launcher service and publishes it to the app. It runs off the main goroutine, so the splash owns the screen while this work and Ebiten's own initialization proceed in parallel.
func (a *app) initServices() {
	audioSvc, sfx, err := a.audioBoot.wait()
	if err != nil {
		fatal(err)
	}

	wifi := NewWiFiService(a.notify)
	if snap := a.settings.Snapshot(); snap.WiFiEnabled != nil {
		_ = wifi.SetPowered(*snap.WiFiEnabled)
	}
	wifi.PrewarmScan()

	bt := NewBluetoothService(a.notify)
	if snap := a.settings.Snapshot(); snap.BluetoothEnabled != nil {
		_ = bt.SetPowered(*snap.BluetoothEnabled)
	}

	input := NewInputService(a.notify)

	// The domains wire their own loops; main only connects their inputs and
	// consumers. The input listeners report the raw lid and jack switches, the
	// power domain applies the sleep policy, the audio domain owns the route,
	// and the cards domain owns the slot transitions.
	audioSvc.SetNotify(a.notify)
	audioSvc.SetRouteInputs(bt, a.video.HDMI)
	input.SetSwitchHandler(func(code uint16, value int32) {
		switch code {
		case swLid:
			a.power.LidClosed(value == 1)
		case swHeadphoneInsert:
			audioSvc.SetHeadphones(value == 1)
		}
	})
	a.cards.SetNotify(a.notify)
	a.cards.SetOnChange(func(state dataCardState, device string) {
		a.onMain(func() {
			a.applyCardChange()
			switch state {
			case dataCardMounted:
				// A card can carry newer settings; reconcile once per insertion.
				a.checkSettingsReplica()
			case dataCardNeedsFormat:
				if !a.cardPrompted {
					a.raiseFormatPrompt()
				}
			}
		})
	})
	audioSvc.Watch()
	a.cards.Watch()

	browser := NewBrowser(a.cards.RomDirs()[0], input)
	browser.SetRoots(a.cards.RomDirs())
	browser.SetSounds(sfx)
	scraper := NewScraper(a.settings, wifi, a.cards.RomDirs()[0], browser.InvalidateArt, browser.SetStatus)
	browser.SetScraper(scraper)

	menu := NewMenu(audioSvc, input, wifi, bt)
	menu.onRestart = a.requestRestart
	menu.BindAccounts(a.settings, scraper)
	menu.SetSounds(sfx)

	a.input = input
	a.audio = audioSvc
	a.browser = browser
	a.menu = menu
	a.scraper = scraper
	a.wifi = wifi
	a.bt = bt
	a.sfx = sfx

	// Booting with HDMI already attached skips the hotplug event, so apply the
	// TV layout to the browser before the first frame.
	if a.video.HDMI() {
		a.browser.SetHDMIMode(true)
	}
	close(a.ready)
}

// Close shuts the services down in reverse boot order, after banking the running game's state.
func (a *app) stopFramebufferSplash() {
	if a.splashStop == nil {
		return
	}
	a.splashStopOnce.Do(func() { close(a.splashStop) })
}

// Pending power transitions. The loop ends on the next frame so main can run the
// shutdown splash and release the card before init unmounts it.
const (
	powerNone int32 = iota
	powerOff
	powerRestart
)

// requestPowerOff asks for a clean shutdown; safe from a worker goroutine.
func (a *app) requestPowerOff() { a.powerReq.Store(powerOff) }

// requestRestart asks for a clean restart, used by the update and card-settings paths; safe from a worker goroutine.
func (a *app) requestRestart() { a.powerReq.Store(powerRestart) }

func (a *app) Close() {
	a.closeOnce.Do(a.close)
}

func (a *app) close() {
	a.stopFramebufferSplash()
	// A shutdown or a signal can end the loop before the background services
	// finish; do not tear down half-built state.
	select {
	case <-a.ready:
	case <-time.After(2 * time.Second):
	}
	if a.splash != nil {
		a.splash.Close()
		a.splash = nil
	}
	a.closeSession()
	if a.scraper != nil {
		_ = a.scraper.Close()
	}
	if a.browser != nil {
		_ = a.browser.Close()
	}
	if a.audio != nil {
		_ = a.audio.Close()
	}
	if a.video != nil {
		a.video.Close()
	}
	if a.power != nil {
		a.power.Close()
	}
	if a.input != nil {
		_ = a.input.Close()
	}
	if a.bt != nil {
		_ = a.bt.Close()
	}
	if a.wifi != nil {
		_ = a.wifi.Close()
	}
}

// bootMode applies the boot-time launch switches: MINIME_LAUNCH_SYSTEM and MINIME_LAUNCH_ROM boot straight into a game for on-device profiling and smoke tests, MINIME_LAUNCH_SLOT resumes a savestate slot on the way in. MINIME_LAUNCH_CORE/TITLE and MINIME_RESTART_SLOT are set by the display restart so the replacement process can resume and then delete its temporary slot. All are unset in normal runs.
func (a *app) bootMode() {
	rom := os.Getenv("MINIME_LAUNCH_ROM")
	if rom == "" {
		return
	}
	<-a.ready
	if a.splash != nil {
		a.stopFramebufferSplash()
		a.splash.Close()
		a.splash = nil
	}
	corePath := os.Getenv("MINIME_LAUNCH_CORE")
	if corePath == "" {
		var err error
		corePath, err = ResolveCorePath(os.Getenv("MINIME_LAUNCH_SYSTEM"))
		if err != nil {
			fatal(fmt.Errorf("launch: %w", err))
		}
	}
	slot := -1
	if s := os.Getenv("MINIME_LAUNCH_SLOT"); s != "" {
		if n, err := strconv.Atoi(s); err != nil || n < 0 {
			fmt.Fprintf(os.Stderr, "launch: bad MINIME_LAUNCH_SLOT %q\n", s)
		} else {
			slot = n
		}
	}
	a.launch(&LaunchRequest{
		CorePath: corePath,
		ROMPath:  rom,
		System:   os.Getenv("MINIME_LAUNCH_SYSTEM"),
		Title:    os.Getenv("MINIME_LAUNCH_TITLE"),
		Slot:     slot,
	})
	if a.session == nil {
		os.Exit(1)
	}
}

// launch creates the game session for req, resuming its savestate slot when one is set.
func (a *app) launch(req *LaunchRequest) {
	// The data card's BIOS files are merged into the boot card's bios/ when the
	// card mounts, so the cores keep one real system directory.
	sysDir, _ := filepath.Abs("bios")
	saveDir := saveDirFor(req)
	session, err := NewGameSession(SessionConfig{
		CorePath:  req.CorePath,
		ROMPath:   req.ROMPath,
		Title:     req.Title,
		System:    req.System,
		SystemDir: sysDir,
		SaveDir:   saveDir,
		RomsDir:   romsDirFor(req),
		Video:     a.video,
		Input:     a.input,
		Audio:     a.audio,
		Settings:  a.settings,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "launch error: %v\n", err)
		a.browser.SetStatus(err.Error())
		return
	}
	if req.Slot >= 0 {
		if err := session.LoadState(req.Slot); err != nil {
			fmt.Fprintf(os.Stderr, "resume slot %d failed: %v\n", req.Slot, err)
			a.browser.SetStatus("Resume failed, starting over: " + err.Error())
		} else {
			fmt.Fprintf(os.Stderr, "resume slot %d ok\n", req.Slot)
			// The display restart's temporary state has done its job.
			if s := os.Getenv("MINIME_RESTART_SLOT"); s != "" {
				if n, convErr := strconv.Atoi(s); convErr == nil && n == req.Slot {
					_ = session.DeleteState(n)
					_ = os.Unsetenv("MINIME_RESTART_SLOT")
				}
			}
		}
	}
	a.session = session
	launch := *req
	a.currentLaunch = &launch
	a.menu.SetCoreOptions(session)
	a.menu.SetSavestates(session)
	a.menu.SetDiscs(session)
	a.menu.SetEffects(session.Effects())
	// The app loop presents the newest frame; the session paces the core on its
	// own goroutine from here on.
	ebiten.SetTPS(ebiten.SyncWithFPS)
	session.Start()
}

func (a *app) closeSession() {
	if a.session == nil {
		return
	}
	// Quitting the game banks the current state in the next empty slot, so
	// leaving a game never loses progress that was not saved by hand.
	if err := a.session.SaveOnQuit(); err != nil {
		a.osd.show(NoticeOptions{
			Title:     "Save Failed",
			Subtitle:  err.Error(),
			Placement: noticeTopLeft,
		})
	}
	a.menu.SetCoreOptions(nil)
	a.menu.SetSavestates(nil)
	a.menu.SetDiscs(nil)
	a.menu.SetEffects(nil)
	_ = a.session.Close()
	a.session = nil
	a.currentLaunch = nil
	a.paused = false
	// Buttons held while quitting (the A that confirmed Quit Game) must not
	// surface as presses, or releases, in the browser.
	if a.browser != nil {
		a.browser.SeedInput()
		// The retained screen still shows the last game frame; the browser
		// canvas has to repaint before presents can resume.
		a.browser.Invalidate()
	}
	ebiten.SetTPS(60)
}

func (a *app) toggleMenu() {
	if a.menu.IsOpen() {
		a.menu.Close()
		a.paused = false
		if a.session != nil {
			a.session.Resume()
		}
		return
	}
	title := "System Menu"
	if a.session != nil {
		a.session.Pause()
		// The menu owns the paused state while it is open.
		a.paused = false
		title = a.session.Title()
	}
	a.menu.Open(a.session != nil, title)
}

// hotkeyDebug logs a hotkey-handler invocation when MINIME_HOTKEY_LOG is set.
func hotkeyDebug(format string, args ...any) {
	if hotkeyLog() {
		fmt.Fprintf(os.Stderr, "hotkey: "+format+"\n", args...)
	}
}

func (a *app) pollGlobalHotkeys() {
	if a.input == nil {
		return
	}
	a.input.Poll()
	// The emulation goroutine reads this snapshot instead of the Ebiten input
	// API, which belongs to the app thread.
	a.input.Publish()

	// While the key tester is open it owns the raw input state; drop pending
	// global shortcuts so B, MENU and the other system chords cannot act on
	// the launcher behind it.
	if a.menu != nil && a.menu.CapturesInput() {
		for {
			select {
			case <-a.input.Events():
			default:
				return
			}
		}
	}

	for {
		select {
		case ev := <-a.input.Events():
			switch ev {
			case ShortcutMenu:
				a.toggleMenu()
			case ShortcutToggleFPS:
				a.showFPS = !a.showFPS
			case ShortcutVolumeUp, ShortcutVolumeDown:
				a.adjustVolume(ev == ShortcutVolumeUp)
			case ShortcutBrightnessUp, ShortcutBrightnessDown:
				a.adjustBrightness(ev == ShortcutBrightnessUp)
			case ShortcutSaveState:
				if a.gameplayActive() {
					a.saveStateSlot()
				}
			case ShortcutLoadState:
				if a.gameplayActive() {
					a.loadStateSlot()
				}
			case ShortcutNextSaveSlot:
				if a.gameplayActive() {
					a.cycleSaveSlot(1)
				}
			case ShortcutPrevSaveSlot:
				if a.gameplayActive() {
					a.cycleSaveSlot(-1)
				}
			case ShortcutPause:
				if a.gameplayActive() {
					a.togglePause()
				}
			case ShortcutScreenshot:
				if a.gameplayActive() {
					a.takeScreenshot()
				} else {
					// Launcher and menus are Ebiten screens; capture them after
					// Draw composites the frame. Suppress this frame's menu input
					// so the B in Menu+B does not also close the menu.
					if a.menu != nil && a.menu.IsOpen() {
						a.menu.SuppressNextInput()
					}
					a.requestSystemScreenshot()
				}
			case ShortcutSuspend:
				a.power.Suspend()
			}
		default:
			return
		}
	}
}

// adjustVolume steps the hardware mixer and shows its OSD pill; a running game follows the same level so emulation and interface stay at unity gain.
func (a *app) adjustVolume(up bool) {
	if a.audio == nil {
		return
	}
	a.audio.AdjustVolume(up)
	volume := a.audio.Volume()
	hotkeyDebug("volume -> %d", volume)
	a.osd.show(NoticeOptions{
		Icon:      IconVolume,
		Title:     "Volume",
		Value:     volume,
		Max:       100,
		Placement: noticeTopLeft,
	})
	if a.session != nil {
		a.session.SetOutputVolume(volume)
	}
}

// adjustBrightness steps the panel backlight and shows its OSD pill.
func (a *app) adjustBrightness(up bool) {
	a.power.AdjustBrightness(up)
	hotkeyDebug("brightness -> %d", a.power.Brightness())
	a.osd.show(NoticeOptions{
		Icon:      IconSun,
		Title:     "Brightness",
		Value:     a.power.Brightness(),
		Max:       a.power.MaxBrightness(),
		Placement: noticeTopRight,
	})
}

// notify shows an OSD notice; safe from domain goroutines, which must not touch UI state the frame loop reads.
func (a *app) notify(o NoticeOptions) {
	a.onMain(func() { a.osd.show(o) })
}

// withFrozenPlayback pauses session audio around fn, used by the power domain around hardware suspend so the DAC does not hold the codec awake.
func (a *app) withFrozenPlayback(fn func()) {
	if a.session != nil {
		a.session.PauseAudio()
	}
	fn()
	if a.session != nil {
		a.session.ResumeAudio()
	}
}

// bankStateForPowerOff banks the running game before a power-off and returns the OSD subtitle describing the outcome. It runs on the main goroutine.
func (a *app) bankStateForPowerOff() string {
	subtitle := "Powering off..."
	if a.session != nil {
		a.session.Pause()
		slot := nextEmptySlot(a.session.Slots(), a.session.ActiveStateSlot())
		err := a.pausedForTouch(func() error { return a.session.SaveStateSlot(slot) })
		if err != nil {
			subtitle = "Could not save state. Powering off..."
		} else {
			a.session.SetActiveStateSlot(slot)
			subtitle = fmt.Sprintf("State saved to slot %d. Powering off...", slot+1)
		}
	}
	return subtitle
}

// onMain schedules fn to run on the next Update. Background workers post results this way instead of mutating UI state the frame loop reads.
func (a *app) onMain(fn func()) {
	a.dispatch <- fn
}

// runDispatched applies the functions posted by background workers.
func (a *app) runDispatched() {
	for {
		select {
		case fn := <-a.dispatch:
			fn()
		default:
			return
		}
	}
}

// gameplayActive reports whether in-game shortcuts should act: a session is running and the menu is not covering it.
func (a *app) gameplayActive() bool {
	return a.session != nil && (a.menu == nil || !a.menu.IsOpen())
}

func (a *app) Update() error {
	prof := a.prof
	if a.session != nil {
		prof = a.session.prof
	}
	if prof == nil || !prof.enabled {
		return a.update()
	}
	prof.updates++
	prof.tick()
	prof.frames++
	prof.report()
	start := time.Now()
	err := a.update()
	prof.record(&prof.update, start)
	return err
}

func (a *app) update() error {
	prof := a.prof
	if a.session != nil {
		prof = a.session.prof
	}
	// Label the perf report with the scene this frame runs; every branch below
	// returns, so one assignment up front covers all paths.
	scene := "launcher"
	switch {
	case a.splash != nil:
		scene = "splash"
	case a.powerReq.Load() != powerNone || a.power.ShuttingDown():
		scene = "shutdown"
	case a.dialog != nil:
		scene = "dialog"
	case a.menu != nil && a.menu.IsOpen():
		scene = "menu"
	case a.session != nil:
		scene = "game"
	}
	prof.setScene(scene)

	// An init system stop or Ctrl-C ends the loop through Ebiten so the session
	// closes its core, player and extracted ROM instead of being killed.
	if a.stop != nil && a.stop.Err() != nil {
		return ebiten.Termination
	}

	// A requested power-off or restart wins over everything else, including the
	// low-battery countdown that raised it: main runs the shutdown splash.
	if a.powerReq.Load() != powerNone {
		a.closeSession()
		return ebiten.Termination
	}

	// The power domain's low-battery countdown holds the frame, so nothing
	// overwrites its message or races the session save before the power-off
	// request fires.
	if a.power.ShuttingDown() {
		return nil
	}

	start := prof.now()
	a.runDispatched()
	prof.record(&prof.dispatch, start)

	if a.splash != nil {
		if a.splash.Update() {
			// Hold the finished logo until every service exists; the browser
			// and menu are not safe to draw before initServices publishes them.
			select {
			case <-a.ready:
			default:
				return nil
			}
			bootProfile("splash.done")
			a.stopFramebufferSplash()
			a.splash.Close()
			a.splash = nil
		}
		return nil
	}

	start = prof.now()
	a.pollGlobalHotkeys()
	prof.record(&prof.hotkeys, start)
	// SD work pauses while a game, splash or card dialog owns the slot.
	a.cards.SetPolling(a.session == nil && a.splash == nil && a.dialog == nil)
	if a.restartForDisplay {
		return ebiten.Termination
	}
	if a.dialog != nil {
		a.updateDialog()
		return nil
	}

	if a.menu != nil && a.menu.IsOpen() {
		start = prof.now()
		action := a.menu.Update()
		prof.record(&prof.ui, start)
		switch action {
		case MenuActionClose:
			if a.session != nil {
				a.session.Resume()
			}
		case MenuActionDiscSwapped:
			if a.session != nil {
				a.session.Resume()
			}
			a.osd.show(NoticeOptions{
				Icon:      IconCheck,
				Title:     "Disc Inserted",
				Subtitle:  fmt.Sprintf("Disc %d", a.menu.SwappedDisc()),
				Placement: noticeTopLeft,
			})
		case MenuActionQuitGame:
			a.closeSession()
		case MenuActionPoweroff:
			a.requestPowerOff()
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

	start = prof.now()
	req := a.browser.Update()
	prof.record(&prof.ui, start)
	if req != nil {
		a.launch(req)
	}
	return nil
}

func (a *app) Draw(screen *ebiten.Image) {
	a.stopFramebufferSplash()
	a.draw(screen)
	if a.screenshotRequested {
		a.screenshotRequested = false
		a.captureSystemScreenshot(screen)
	}
}

func (a *app) draw(screen *ebiten.Image) {
	prof := a.prof
	if a.session != nil {
		prof = a.session.prof
	}
	if prof != nil && prof.enabled && a.session == nil {
		prof.draws++
		start := prof.now()
		defer prof.record(&prof.draw, start)
	}

	if !a.firstFrameLogged {
		bootProfile("ebiten.first-draw")
		a.firstFrameLogged = true
	}

	bw, bh := screen.Bounds().Dx(), screen.Bounds().Dy()
	gfxBytes := int64(bw * bh * 4)
	if a.session != nil {
		gfxBytes += int64(a.session.frames.Bytes() + a.session.renderer.Bytes())
	}
	prof.noteFrame(bw, bh, gfxBytes)

	start := prof.now()
	if a.splash != nil {
		a.splash.Draw(screen)
		prof.record(&prof.base, start)
		return
	}
	if !a.launcherFirstDrawLogged {
		bootProfile("launcher.first-draw")
		a.launcherFirstDrawLogged = true
	}

	if a.video.HDMI() && a.drawHDMI(screen, prof) {
		return
	}

	// Decide before drawing whether this frame is worth presenting. Ebiten
	// clears the game screen every frame, so a presented frame must repaint
	// everything; when nothing changed we write nothing at all and the engine
	// skips the buffer swap, the page flip and the render-thread wake-up.
	menuOpen := a.menu != nil && a.menu.IsOpen()
	overlayActive := menuOpen || a.dialog != nil || a.showFPS || a.osd.visible() ||
		(a.paused && !menuOpen)
	// The frame an overlay deactivates on still has to present, or the frozen
	// frame would keep showing it.
	clearing := a.overlaysActive && !overlayActive
	a.overlaysActive = overlayActive
	chromeStatus := StatusBar{}
	chromeChanged := false
	if a.session == nil || menuOpen {
		chromeStatus = a.chromeStatus()
		chromeChanged = chromeStatus != a.lastChromeStatus
		a.lastChromeStatus = chromeStatus
	}
	willPresent := overlayActive || clearing || chromeChanged || a.screenshotRequested

	// Base screen: the paused/running game, else the launcher carousel.
	var wrote bool
	if a.session != nil {
		a.session.Draw(screen)
		wrote = true
	} else {
		wrote = a.browser.Draw(screen, willPresent)
	}
	if prof != nil && prof.enabled && a.session == nil {
		if wrote {
			prof.presents++
			if willPresent {
				prof.presentForce++
			}
		}
	}
	prof.record(&prof.base, start)

	start = prof.now()
	a.drawOverlays(screen, a.session == nil, wrote, chromeStatus)
	prof.record(&prof.overlays, start)
}

// drawHDMI presents the launcher and menu through a 640x480 logical canvas scaled to the TV output. Gameplay frames go straight to the screen so cores keep their native resolution; the canvas then only carries overlays.
func (a *app) drawHDMI(screen *ebiten.Image, prof *frameProfiler) bool {
	if a.uiCanvas == nil {
		a.uiCanvas = ebiten.NewImage(defaultWidth, defaultHeight)
	}
	browserBase := a.session == nil
	start := prof.now()
	if browserBase {
		a.browser.Draw(a.uiCanvas, true)
	} else {
		a.session.Draw(screen)
		a.uiCanvas.Clear()
	}
	prof.record(&prof.base, start)

	start = prof.now()
	a.drawOverlays(a.uiCanvas, browserBase, true, a.chromeStatus())
	prof.record(&prof.overlays, start)

	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	scale, ox, oy := fitRect(defaultWidth, defaultHeight, w, h, fitContain)
	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
	opts.GeoM.Scale(scale, scale)
	opts.GeoM.Translate(float64(ox), float64(oy))
	screen.DrawImage(a.uiCanvas, opts)
	return true
}

// drawOverlays renders everything above the base screen: pause label, menu, launcher chrome, FPS readout, dialog and OSD. When wrote is false the base screen was left untouched this frame, so nothing may be drawn: the presented frame would show a cleared screen.
func (a *app) drawOverlays(dst *ebiten.Image, browserBase, wrote bool, chrome StatusBar) {
	if !wrote {
		return
	}
	menuOpen := a.menu != nil && a.menu.IsOpen()

	// The pause shortcut freezes the game under a small label; the menu has
	// its own paused card, so only draw this while no overlay is open.
	if a.paused && !menuOpen {
		drawText(dst, "Paused", 24, 24, TextOptions{Size: textBody, Weight: weightSemiBold})
	}

	if menuOpen {
		a.menu.Draw(dst)
	}

	// Launcher chrome: status bar on every launcher-context screen, and over
	// the full-screen in-game menu so the tray stays put there too.
	if browserBase || menuOpen {
		drawStatusBar(dst, dst.Bounds().Dx(), chrome)
	}

	if a.showFPS {
		drawFPSOverlay(dst)
	}
	if a.dialog != nil {
		a.dialog.draw(dst)
	}
	a.osd.draw(dst)
}

// updateDialog routes one input poll through the open dialog, plays the matching interface sound and runs its answer when it closes.
func (a *app) updateDialog() {
	var mask uint32
	if a.input != nil {
		mask = a.input.RawState()
	}
	d := a.dialog
	switch d.update(a.repeater.poll(mask)) {
	case dialogMoved:
		a.sfx.PlayNav()
	case dialogConfirmed:
		a.sfx.PlayEnter()
	case dialogCancelled:
		a.sfx.PlayBack()
	default:
		return
	}
	a.dialog = nil
	if d.onAnswer != nil {
		d.onAnswer(d.Selected)
	}
}

// chromeStatus reads the live status-bar inputs (mockup 01): Wi-Fi, Bluetooth,
// battery and clock at the top-right. Gameplay frames don't show launcher
// chrome. The menu covers the launcher with its palette backdrop, so the tray
// switches to the menu's foreground colors while it is open.
func (a *app) chromeStatus() StatusBar {
	var s StatusBar
	if a.wifi != nil {
		s.WiFi = a.wifi.State().ConnectedSSID != ""
	}
	if a.bt != nil {
		for _, d := range a.bt.State().Devices {
			if d.Connected {
				s.Bluetooth = true
				break
			}
		}
	}
	if a.power != nil {
		bat := a.power.Battery()
		s.Battery = bat.Percent
		s.Charging = bat.Charging
	}
	s.Time = time.Now().Format("15:04")
	s.OnScrim = a.menu != nil && a.menu.IsOpen()
	return s
}

func (a *app) Layout(w, h int) (int, int) {
	if a.session != nil {
		return a.session.Layout(w, h)
	}
	if w <= 0 || h <= 0 {
		return defaultWidth, defaultHeight
	}
	return w, h
}
