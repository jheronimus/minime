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

// main boots the launcher in a fixed order: CLI commands, process/runtime
// setup, platform (display, battery, mixer), audio, then the launcher services
// behind the boot splash, and finally the Ebiten loop.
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
	// Audio warms up first: the boot splash starts its clock and its chime
	// together only once the codec is open, so overlapping the card and
	// platform probe with the codec power-up shortens the idle first frame.
	audio := bootAudio(settings)
	cards, platform := bootPlatform(settings)
	defer func() { _ = platform.Close() }()

	// The splash owns the screen while the services start: the pre-Ebiten DRM
	// splash runs build itself once it is up, and the Ebiten boot splash is
	// shown when there is no DRM output to drive.
	var a *app
	build := func() {
		if a != nil {
			return
		}
		var err error
		if a, err = newApp(stop, platform, cards, settings, audio); err != nil {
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
		req := a.power.Load()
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

// launcherLog is the per-boot log file the launcher opens for itself. With the
// service running under supervise-daemon, the supervisor's stdio cannot point at
// the card (it would keep the FAT volume busy at shutdown, when the supervisor
// outlives the launcher), so the launcher owns the descriptor and closes it in
// releaseCardForShutdown.
var launcherLog *os.File

// initLogging points stderr at the per-boot log the init script names, so crash
// output survives the boot and the supervisor can keep its own stdio closed.
func initLogging() {
	path := os.Getenv("MINIME_LOG_FILE")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	launcherLog = f
	os.Stderr = f
}

// initRuntime prepares the process: it moves into the persistent app root and
// fixes the musl process-name pointers before any GL/DRM call, then makes sure
// the directory layout exists and no stale ROM extraction is left behind.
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

// preferRuntimeCache moves regenerable caches off the FAT card. Mesa reads its
// shader cache during Ebiten/GL initialization, so keeping it on tmpfs avoids
// card page-in on every boot. An explicit non-card XDG_CACHE_HOME is respected.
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

// bootSettings loads the persisted settings and applies the saved interface
// theme. It runs before anything that needs the theme or the user's volume.
func bootSettings() *SettingsStore {
	bootProfile("settings.load.begin")
	settings := NewSettingsStore(DefaultSettingsPath())
	useTheme(interfaceThemes[themeIndexByName(settings.Snapshot().InterfaceTheme)].theme)
	bootProfile("settings.load.done")
	return settings
}

// bootPlatform probes the hardware and both SD slots. The boot card is mounted
// by the initramfs; cards inserted later are picked up by the monitor's slot
// poll.
func bootPlatform(settings *SettingsStore) (*CardManager, *PlatformService) {
	cards := NewCardManager(appRoot())
	bootProfile("cards.probe.begin")
	cards.Probe()
	bootProfile("cards.probe.done")
	// One-time upgrade from the flat "<title>.st<N>" layout; a no-op once run.
	for _, card := range cards.Cards() {
		migrateSavestateLayout(card.SaveDir())
	}

	bootProfile("platform.init.begin")
	platform := NewPlatformService()
	platform.BindSettings(settings)
	bootProfile("platform.init.done")
	return cards, platform
}

// audioBoot is the background audio warm-up. The codec powers up on the first
// hw_params call, which takes about a second on these SoCs, so it runs off the
// boot path while the splash animates: the splash shows the sound effects as
// soon as they exist instead of waiting for the device.
type audioBoot struct {
	ready chan struct{}
	audio *AudioService
	sfx   *SoundEffects
	err   error
}

func bootAudio(settings *SettingsStore) *audioBoot {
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
			a, err := NewAudioService()
			if err == nil {
				b.audio = a
				// PipeWire's UCM route leaves the Speaker DAPM switch off on
				// this codec; re-enable it before the first interface sound.
				unmuteCodecOutputs()
				applyPulseSinkVolume(settings)
				bootProfile("audio.init.done")
				b.sfx = NewSoundEffects(a, settings)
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

// soundsNow reports the sound effects once they exist without blocking, and
// done=true when the warm-up has finished either way.
func (b *audioBoot) soundsNow() (*SoundEffects, bool) {
	select {
	case <-b.ready:
		return b.sfx, true
	default:
		return nil, false
	}
}

// wait blocks until the audio device is initialized.
func (b *audioBoot) wait() (*AudioService, *SoundEffects, error) {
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

// kernelUptime reports seconds since the kernel started, so the launcher's
// stages can be lined up with dmesg and the initramfs. It is only for boot
// diagnostics; the file is cheap to read and never missing on Linux.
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

// app is the Ebiten loop main launches: it owns the launcher services, the
// running game session and the screen order (splash, game, launcher, menu,
// dialog, OSD). Behavior lives in the domain modules; this type routes.
type app struct {
	platform *PlatformService
	input    *InputService
	audio    *AudioService
	browser  *Browser
	menu     *Menu
	scraper  *Scraper
	wifi     WiFiBackend
	bt       BluetoothBackend
	session  *GameSession
	settings *SettingsStore
	sfx      *SoundEffects
	splash   *splashState
	repeater buttonRepeater
	osd      osd
	showFPS  bool
	// screenshotRequested is set by the Menu+B chord and fulfilled in Draw,
	// after the whole frame (including menus and OSD chrome) is composited.
	screenshotRequested bool
	// lowBatteryAt schedules the graceful power-off after the low-battery
	// message has been visible long enough to read.
	lowBatteryAt time.Time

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

	// monitor is the single hardware event listener (cards, audio, controllers,
	// Wi-Fi, Bluetooth, HDMI, lid).
	monitor *MonitorService
	// uiCanvas is the 640x480 logical launcher/menu surface blitted over the
	// HDMI frame so the whole UI scales with the TV output.
	uiCanvas *ebiten.Image

	// paused reports whether the pause shortcut froze the session (the menu's
	// pause is separate).
	paused bool

	// stop is cancelled when the service asks the process to shut down.
	stop context.Context

	// audioBoot and ready let Ebiten start while the services are still being
	// wired behind the splash; ready closes once initServices finishes.
	audioBoot *audioBoot
	ready     chan struct{}

	// splashStop closes the fbdev splash renderer once Ebiten has drawn its
	// first frame, so the two renderers never fight over the panel.
	splashStop     chan struct{}
	splashStopOnce sync.Once

	// power holds a pending power transition. It ends the frame loop so main can
	// run the shutdown splash and release the card. It is atomic because the
	// update download and the low-battery timer can raise it from their own
	// goroutine; closeOnce lets that same path close twice safely.
	power     atomic.Int32
	closeOnce sync.Once
}

// newApp creates the loop's app shell immediately and wires the services in
// the background, so Ebiten and the framebuffer splash can start without
// waiting for audio, the browser scan or the D-Bus clients. The splash stays up
// until both the animation and initServices are done.
func newApp(stop context.Context, platform *PlatformService, cards *CardManager, settings *SettingsStore, audio *audioBoot) (*app, error) {
	w, h := defaultWidth, defaultHeight
	if st := platform.State(); st.DisplayWidth > 0 && st.DisplayHeight > 0 {
		w, h = st.DisplayWidth, st.DisplayHeight
	}
	ebiten.SetWindowTitle("Minime")
	ebiten.SetWindowSize(w, h)
	ebiten.SetWindowResizingMode(ebiten.WindowResizingModeEnabled)
	ebiten.SetTPS(60)

	a := &app{
		platform:  platform,
		settings:  settings,
		stop:      stop,
		cards:     cards,
		audioBoot: audio,
		ready:     make(chan struct{}),
	}
	go a.initServices()
	return a, nil
}

// initServices builds every launcher service and publishes it to the app. It
// runs off the main goroutine, so the splash owns the screen while this work
// and Ebiten's own initialization proceed in parallel.
func (a *app) initServices() {
	audioSvc, sfx, err := a.audioBoot.wait()
	if err != nil {
		fatal(err)
	}

	wifi := NewWiFiService()
	if snap := a.settings.Snapshot(); snap.WiFiEnabled != nil {
		_ = wifi.SetPowered(*snap.WiFiEnabled)
	}
	wifi.PrewarmScan()

	bt := NewBluetoothService()
	if snap := a.settings.Snapshot(); snap.BluetoothEnabled != nil {
		_ = bt.SetPowered(*snap.BluetoothEnabled)
	}

	input := NewInputService()

	// monitor owns everything that happens when a peripheral appears or
	// disappears: audio route, controller ports, HDMI mode and lid policy.
	monitor := NewMonitorService(a.platform, input, wifi, bt, a.cards, audioSvc)

	browser := NewBrowser(a.cards.RomDirs()[0], input)
	browser.SetRoots(a.cards.RomDirs())
	browser.SetSounds(sfx)
	scraper := NewScraper(a.settings, wifi, a.cards.RomDirs()[0], browser.library, browser.InvalidateArt, browser.SetStatus)
	browser.SetScraper(scraper)

	menu := NewMenu(a.platform, input, wifi, bt)
	menu.onRestart = a.requestRestart
	menu.BindAccounts(a.settings, scraper)
	menu.SetMonitor(monitor)
	menu.SetSounds(sfx)

	a.input = input
	a.audio = audioSvc
	a.browser = browser
	a.menu = menu
	a.scraper = scraper
	a.wifi = wifi
	a.bt = bt
	a.sfx = sfx
	a.monitor = monitor

	// Booting with HDMI already attached skips the hotplug event, so apply the
	// TV layout before the first frame.
	if monitor.State().HDMI {
		a.setHDMIMode(true)
	}
	close(a.ready)
}

// Close shuts the services down in reverse boot order, after banking the
// running game's state.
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
func (a *app) requestPowerOff() { a.power.Store(powerOff) }

// requestRestart asks for a clean restart, used by the update and card-settings
// paths; safe from a worker goroutine.
func (a *app) requestRestart() { a.power.Store(powerRestart) }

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
	if a.monitor != nil {
		_ = a.monitor.Close()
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

// bootMode applies the boot-time launch switches: MINIME_LAUNCH_SYSTEM and
// MINIME_LAUNCH_ROM boot straight into a game for on-device profiling and
// smoke tests, MINIME_LAUNCH_SLOT resumes a savestate slot on the way in.
// MINIME_LAUNCH_CORE/TITLE and MINIME_RESTART_SLOT are set by the display
// restart so the replacement process can resume and then delete its
// temporary slot. All are unset in normal runs.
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
		Title:    os.Getenv("MINIME_LAUNCH_TITLE"),
		Slot:     slot,
	})
	if a.session == nil {
		os.Exit(1)
	}
}

// launch creates the game session for req, resuming its savestate slot when
// one is set.
func (a *app) launch(req *LaunchRequest) {
	// The data card's BIOS files are merged into the boot card's bios/ when the
	// card mounts, so the cores keep one real system directory.
	sysDir, _ := filepath.Abs("bios")
	saveDir := saveDirFor(req)
	session, err := NewGameSession(SessionConfig{
		CorePath:  req.CorePath,
		ROMPath:   req.ROMPath,
		Title:     req.Title,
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
	_ = a.session.Close()
	a.session = nil
	a.currentLaunch = nil
	a.paused = false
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
				a.suspend()
			}
		default:
			return
		}
	}
}

// adjustVolume steps the hardware mixer and shows its OSD pill; a running game
// follows the same level so emulation and interface stay at unity gain.
func (a *app) adjustVolume(up bool) {
	if a.platform == nil {
		return
	}
	a.platform.AdjustVolume(up)
	volume := a.platform.Volume()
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
	if a.platform == nil {
		return
	}
	a.platform.AdjustBrightness(up)
	hotkeyDebug("brightness -> %d", a.platform.Brightness())
	a.osd.show(NoticeOptions{
		Icon:      IconSun,
		Title:     "Brightness",
		Value:     a.platform.Brightness(),
		Max:       a.platform.State().MaxBrightness,
		Placement: noticeTopRight,
	})
}

// suspend freezes playback around the hardware suspend call.
func (a *app) suspend() {
	if a.platform == nil {
		return
	}
	if a.session != nil {
		a.session.PauseAudio()
	}
	_ = a.platform.Suspend()
	if a.session != nil {
		a.session.ResumeAudio()
	}
}

// pollMonitor drains the hotplug channel and applies each transition.
func (a *app) pollMonitor() {
	if a.monitor == nil {
		return
	}
	for {
		select {
		case ev := <-a.monitor.Events():
			a.handleMonitorEvent(ev)
		default:
			return
		}
	}
}

// handleMonitorEvent applies the domain reactions a transition needs; the
// toast wording itself lives with the event in monitor.go.
func (a *app) handleMonitorEvent(ev MonitorEvent) {
	switch ev.Kind {
	case EventHDMIConnected:
		a.setHDMIMode(true)
		if runtime.GOOS == "linux" {
			a.restartForDisplay = true
		}
	case EventHDMIDisconnected:
		a.setHDMIMode(false)
		if runtime.GOOS == "linux" {
			a.restartForDisplay = true
		}
	case EventAudioRouteChanged:
	case EventLidClosed:
		// A closed lid means sleep only when the handheld screen is still the
		// display; on HDMI the device keeps running on the TV.
		if a.monitor != nil && !a.monitor.State().HDMI {
			a.suspend()
		}
	case EventSDCardMounted:
		a.applyCardChange()
		// A card can carry newer settings; reconcile once per insertion.
		a.checkSettingsReplica()
	case EventSDCardRemoved:
		a.applyCardChange()
	case EventSDCardNeedsFormat:
		if !a.cardPrompted {
			a.raiseFormatPrompt()
		}
	}
	if notice, ok := ev.Notice(); ok {
		a.osd.show(notice)
	}
}

// checkLowBattery handles a critically low battery: bank the running game,
// show a readable message, then power off through the normal shutdown splash.
// It returns true while the countdown owns the frame so nothing overwrites the
// message or races the save.
func (a *app) checkLowBattery() bool {
	now := time.Now()
	if !a.lowBatteryAt.IsZero() {
		if now.Before(a.lowBatteryAt) {
			return true
		}
		a.lowBatteryAt = time.Time{}
		a.requestPowerOff()
		return true
	}
	if a.platform == nil {
		return false
	}
	bat := a.platform.State().Battery
	if bat.Charging || bat.Percent < 0 || bat.Percent > 1 {
		return false
	}

	a.lowBatteryAt = now.Add(4 * time.Second)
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
	a.osd.show(NoticeOptions{
		Title:     "Battery Low",
		Subtitle:  subtitle,
		Placement: noticeTopCenter,
		Duration:  4 * time.Second,
	})
	return true
}

// gameplayActive reports whether in-game shortcuts should act: a session is
// running and the menu is not covering it.
func (a *app) gameplayActive() bool {
	return a.session != nil && (a.menu == nil || !a.menu.IsOpen())
}

func (a *app) Update() error {
	var prof *frameProfiler
	if a.session != nil {
		prof = a.session.prof
	}
	if prof == nil || !prof.enabled {
		return a.update()
	}
	start := time.Now()
	err := a.update()
	prof.record(&prof.update, start)
	return err
}

func (a *app) update() error {
	// An init system stop or Ctrl-C ends the loop through Ebiten so the session
	// closes its core, player and extracted ROM instead of being killed.
	if a.stop != nil && a.stop.Err() != nil {
		return ebiten.Termination
	}

	// A requested power-off or restart wins over everything else, including the
	// low-battery countdown that raised it: main runs the shutdown splash.
	if a.power.Load() != powerNone {
		a.closeSession()
		return ebiten.Termination
	}

	if a.checkLowBattery() {
		return nil
	}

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

	if a.session != nil && a.session.prof.enabled {
		start := time.Now()
		a.pollGlobalHotkeys()
		a.session.prof.record(&a.session.prof.hotkeys, start)
	} else {
		a.pollGlobalHotkeys()
	}
	if a.monitor != nil {
		// SD work pauses while a game, splash or card dialog owns the slot.
		a.monitor.SetCardPolling(a.session == nil && a.splash == nil && a.dialog == nil)
	}
	a.pollMonitor()
	if a.restartForDisplay {
		return ebiten.Termination
	}
	if a.dialog != nil {
		a.updateDialog()
		return nil
	}

	if a.menu != nil && a.menu.IsOpen() {
		switch a.menu.Update() {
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

	if req := a.browser.Update(); req != nil {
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
	if !a.firstFrameLogged {
		bootProfile("ebiten.first-draw")
		a.firstFrameLogged = true
	}

	if a.splash != nil {
		a.splash.Draw(screen)
		return
	}
	if !a.launcherFirstDrawLogged {
		bootProfile("launcher.first-draw")
		a.launcherFirstDrawLogged = true
	}

	if a.monitor != nil && a.monitor.State().HDMI && a.drawHDMI(screen) {
		return
	}

	// Base screen: the paused/running game, else the launcher carousel.
	if a.session != nil {
		a.session.Draw(screen)
	} else {
		a.browser.Draw(screen)
	}
	a.drawOverlays(screen, a.session == nil)
}

// drawHDMI presents the launcher and menu through a 640x480 logical canvas
// scaled to the TV output. Gameplay frames go straight to the screen so cores
// keep their native resolution; the canvas then only carries overlays.
func (a *app) drawHDMI(screen *ebiten.Image) bool {
	if a.uiCanvas == nil {
		a.uiCanvas = ebiten.NewImage(defaultWidth, defaultHeight)
	}
	browserBase := a.session == nil
	if browserBase {
		a.browser.Draw(a.uiCanvas)
	} else {
		a.session.Draw(screen)
		a.uiCanvas.Clear()
	}
	a.drawOverlays(a.uiCanvas, browserBase)

	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	scale, ox, oy := fitRect(defaultWidth, defaultHeight, w, h, fitContain)
	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
	opts.GeoM.Scale(scale, scale)
	opts.GeoM.Translate(float64(ox), float64(oy))
	screen.DrawImage(a.uiCanvas, opts)
	return true
}

// drawOverlays renders everything above the base screen: pause label, menu,
// launcher chrome, FPS readout, dialog and OSD.
func (a *app) drawOverlays(dst *ebiten.Image, browserBase bool) {
	// The pause shortcut freezes the game under a small label; the menu has
	// its own paused card, so only draw this while no overlay is open.
	if a.paused && (a.menu == nil || !a.menu.IsOpen()) {
		drawText(dst, "Paused", 24, 24, TextOptions{Size: textBody, Weight: weightSemiBold})
	}

	if a.menu != nil && a.menu.IsOpen() {
		a.menu.Draw(dst)
	}

	// Launcher chrome: status bar on every launcher-context screen, and over
	// the full-screen in-game menu so the tray stays put there too.
	if browserBase || (a.menu != nil && a.menu.IsOpen()) {
		a.drawLauncherChrome(dst)
	}

	if a.showFPS {
		drawFPSOverlay(dst)
	}
	if a.dialog != nil {
		a.dialog.draw(dst)
	}
	a.osd.draw(dst)
}

// updateDialog routes one input poll through the open dialog, plays the matching
// interface sound and runs its answer when it closes.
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

// drawLauncherChrome renders the launcher status bar (mockup 01): Wi-Fi,
// Bluetooth, battery and clock at the top-right. Gameplay frames don't show
// launcher chrome.
func (a *app) drawLauncherChrome(screen *ebiten.Image) {
	var s StatusBar
	if a.menu != nil {
		if a.menu.wifi != nil {
			s.WiFi = a.menu.wifi.State().ConnectedSSID != ""
		}
		if a.menu.bt != nil {
			for _, d := range a.menu.bt.State().Devices {
				if d.Connected {
					s.Bluetooth = true
					break
				}
			}
		}
	}
	if a.platform != nil {
		bat := a.platform.State().Battery
		s.Battery = bat.Percent
		s.Charging = bat.Charging
	}
	s.Time = time.Now().Format("15:04")
	// The menu covers the launcher with its palette backdrop, so the tray
	// switches to the menu's foreground colors while it is open.
	s.OnScrim = a.menu != nil && a.menu.IsOpen()
	drawStatusBar(screen, screen.Bounds().Dx(), s)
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

// appRoot returns the persistent app directory root: /mnt/sdcard on handhelds, "." elsewhere.
