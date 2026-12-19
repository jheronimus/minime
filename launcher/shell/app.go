package shell

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/util"

	"github.com/hajimehoshi/ebiten/v2"
)

// SplashScreen is the bootsplash animation the App draws while its services
// start; implemented by boot.SplashState. shell never imports boot, so the
// runtime talks to the splash through this interface.
type SplashScreen interface {
	Update() bool
	Draw(*ebiten.Image)
	Close()
}

// AppConfig is what main hands the shell runtime: the process stop signal,
// the already-probed card manager and settings store, the audio warm-up's
// readiness call, the running bootsplash (if any) and the OTA updater factory.
type AppConfig struct {
	Stop       context.Context
	Cards      *platform.CardManager
	Settings   *platform.SettingsStore
	AudioWait  func() (*platform.Audio, *SoundEffects, error)
	Splash     SplashScreen
	SplashStop chan struct{}
	// NewUpdater builds the interactive OTA updater for the menu's update
	// page; nil leaves the page reporting updates as unavailable.
	NewUpdater func(onMain func(fn func()), setStatus func(string), setBusy func(bool)) Updater
}

// App is the Ebiten loop main launches: it owns the launcher services, the
// running game session and the screen order (splash, game, launcher, menu,
// dialog, OSD). Behavior lives in the domain modules; this type routes.
type App struct {
	power    *platform.Power
	video    *platform.Video
	input    *platform.InputService
	audio    *platform.Audio
	browser  *Browser
	menu     *Menu
	scraper  *game.Scraper
	wifi     platform.WiFiBackend
	bt       platform.BluetoothBackend
	session  *game.GameSession
	settings *platform.SettingsStore
	sfx      *SoundEffects
	splash   SplashScreen
	uiPoll   platform.PadState
	osd      OSD
	showFPS  bool
	// suppressUI drops one frame's buttons after a system chord consumed them
	// (the B in Menu+B must not also reach the open menu as a Back/close).
	suppressUI bool
	// screenshotRequested is set by the Menu+B chord and fulfilled in Draw,
	// after the whole frame (including menus and OSD chrome) is composited.
	screenshotRequested bool

	// restartForDisplay is set when HDMI is plugged or unplugged. Ebiten's
	// GBM backend has no runtime output switch, so the launcher re-executes
	// itself and lets prepareDisplayOutput pick the new connector.
	restartForDisplay bool
	// currentLaunch is the request that started the running session, used to
	// resume the game after that re-exec.
	currentLaunch *game.LaunchRequest

	// Second-card handling: the slot is polled while the launcher is idle and
	// any prompt waits until no game is running.
	cards                   *platform.CardManager
	replica                 *platform.SettingsReplica
	dialog                  *Dialog
	cardPrompted            bool
	firstFrameLogged        bool
	launcherFirstDrawLogged bool

	// frameWillPresent reports whether this frame changed anything worth a
	// buffer swap. An idle launcher writes nothing and the engine skips the
	// page flip.
	frameWillPresent bool

	// paused reports whether the pause shortcut froze the session (the menu's
	// pause is separate).
	paused bool

	// chrome is this frame's status bar content, resolved once in draw so the
	// present decision and the painting share a single read; chromeShown is
	// what is currently on screen. The tray forces a presented frame when the
	// two differ, which is the only thing that ever changes there.
	chrome      StatusBar
	chromeShown StatusBar
	// overlaysActive tracks whether the previous frame presented with an
	// overlay up, so the frame that clears it still gets presented.
	overlaysActive bool
	// stop is cancelled when the service asks the process to shut down.
	stop context.Context

	// dispatch carries functions posted by background workers (settings sync,
	// update download) onto the main goroutine, drained once per Update.
	dispatch Dispatcher

	// audioWait and ready let Ebiten start while the services are still being
	// wired behind the splash; ready closes once initServices finishes.
	audioWait func() (*platform.Audio, *SoundEffects, error)
	ready     chan struct{}

	// newUpdater builds the menu's interactive OTA updater; nil leaves the
	// update page reporting updates as unavailable.
	newUpdater func(onMain func(fn func()), setStatus func(string), setBusy func(bool)) Updater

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

// NewApp creates the loop's app shell immediately and wires the services in the background, so Ebiten and the framebuffer splash can start without waiting for audio, the browser scan or the D-Bus clients. The splash stays up until both the animation and initServices are done.
func NewApp(cfg AppConfig) *App {
	ebiten.SetWindowTitle("Minime")
	ebiten.SetWindowResizingMode(ebiten.WindowResizingModeEnabled)
	ebiten.SetTPS(60)
	// Draw only presents frames that changed something; the screen keeps its
	// last content between presents. Every draw path fully covers the screen
	// (the game session fills its own backdrop), so nothing relies on the
	// per-frame clear.
	ebiten.SetScreenClearedEveryFrame(false)

	a := &App{
		settings:   cfg.Settings,
		stop:       cfg.Stop,
		cards:      cfg.Cards,
		audioWait:  cfg.AudioWait,
		newUpdater: cfg.NewUpdater,
		splash:     cfg.Splash,
		splashStop: cfg.SplashStop,
		ready:      make(chan struct{}),
		dispatch:   NewDispatcher(),
	}
	// The replica owns when the data card's settings mirror is pushed or
	// adopted; the app only supplies the dialogs and status line it needs.
	a.replica = platform.NewSettingsReplica(cfg.Cards, cfg.Settings)
	a.replica.Prompt = a.promptSettingsSync
	a.replica.Status = func(msg string) { a.dispatch.Post(func() { a.browser.SetStatus(msg) }) }
	a.replica.Adopted = func() { a.dispatch.Post(a.confirmSettingsAdoption) }
	// The video domain probes the panel and HDMI and applies the boot-time
	// window layout before the loop starts.
	a.video = platform.NewVideo(platform.VideoDeps{
		OnLayout: func(on bool) {
			if a.browser != nil {
				a.browser.SetHDMIMode(on)
			}
		},
		Reexec: func() { a.restartForDisplay = true },
		Notify: a.notify,
	})
	a.power = platform.NewPower(platform.PowerDeps{
		Settings: cfg.Settings,
		// A closed lid means sleep only when the handheld screen is still the
		// display; on HDMI the device keeps running on the TV.
		HDMIActive:      a.video.HDMI,
		OnMain:          a.dispatch.Post,
		FrozenPlayback:  a.withFrozenPlayback,
		BankState:       a.bankStateForPowerOff,
		Notify:          a.notify,
		PowerOffRequest: a.requestPowerOff,
	})
	go a.initServices()
	return a
}

// drawBase renders the bottom layer: the running game or the browser, plus
// the pause label. On HDMI with a session the game already went to the screen
// at native resolution, so the base stays empty. It reports whether it wrote
// the base, so chrome is painted only over a fresh frame and not composited
// over itself on idle frames.
func (a *App) drawBase(dst *ebiten.Image) bool {
	painted := false
	if a.session != nil {
		if a.video.HDMI() {
			return false
		}
		a.session.Draw(dst)
		painted = true
	} else if a.browser != nil {
		painted = a.browser.Draw(dst, a.frameWillPresent)
	}
	// The pause shortcut freezes the game under a small label; the menu has
	// its own paused card, so only draw this while no overlay is open.
	if a.paused && (a.menu == nil || !a.menu.IsOpen()) {
		DrawText(dst, "Paused", 24, 24, TextOptions{Size: TextBody, Weight: WeightSemiBold})
	}
	return painted
}

// drawMenuSurface renders the open system menu.
func (a *App) drawMenuSurface(dst *ebiten.Image) {
	if a.menu != nil && a.menu.IsOpen() {
		a.menu.Draw(dst)
	}
}

// drawChromeSurface renders the launcher status bar and the FPS readout.
// painted reports whether the base layer was rewritten below it.
func (a *App) drawChromeSurface(dst *ebiten.Image, painted bool) {
	menuOpen := a.menu != nil && a.menu.IsOpen()
	// Launcher chrome: status bar on every launcher-context screen, and over
	// the full-screen in-game menu so the tray stays put there too. On an
	// idle frame the base is untouched, so redrawing the tray would blend
	// its antialiased edges over the copy already on screen.
	if (a.session == nil && painted) || menuOpen {
		DrawStatusBar(dst, dst.Bounds().Dx(), a.chrome)
		a.chromeShown = a.chrome
	}
	if a.showFPS {
		fps := ebiten.ActualFPS()
		if a.session != nil {
			fps = a.session.EmuFPS()
		}
		DrawFPSOverlay(dst, fps)
	}
}

// drawDialogSurface renders the modal dialog (card format, settings sync).
func (a *App) drawDialogSurface(dst *ebiten.Image) {
	if a.dialog != nil {
		a.dialog.Draw(dst)
	}
}

// drawSurfaces composites every screen layer in order: base, menu, chrome,
// dialog, OSD.
func (a *App) drawSurfaces(dst *ebiten.Image) {
	// The base is always offered the frame: the browser advances its carousel
	// glide and drains artwork here, and reports whether it wrote anything. It
	// declines only when it is settled and nothing needs presenting, so an idle
	// launcher still writes nothing and the engine skips the buffer swap.
	painted := a.drawBase(dst)
	if !painted && !a.frameWillPresent {
		return
	}
	a.drawMenuSurface(dst)
	a.drawChromeSurface(dst, painted)
	a.drawDialogSurface(dst)
	a.osd.Draw(dst)
}

// initServices builds every launcher service and publishes it to the app. It runs off the main goroutine, so the splash owns the screen while this work and Ebiten's own initialization proceed in parallel.
func (a *App) initServices() {
	audioSvc, sfx, err := a.audioWait()
	if err != nil {
		// A wedged sound server must not keep the UI on a blank screen:
		// run silent instead. Every consumer below tolerates nil audio.
		fmt.Fprintf(os.Stderr, "audio unavailable, continuing silent: %v\n", err)
		audioSvc, sfx = nil, nil
	}

	wifi := platform.NewWiFiService(a.notify)
	if snap := a.settings.Snapshot(); snap.WiFiEnabled != nil {
		_ = wifi.SetPowered(*snap.WiFiEnabled)
	}
	wifi.PrewarmScan()

	bt := platform.NewBluetoothService(a.notify)
	if snap := a.settings.Snapshot(); snap.BluetoothEnabled != nil {
		_ = bt.SetPowered(*snap.BluetoothEnabled)
	}

	input := platform.NewInputService(a.notify)

	// The domains wire their own loops; main only connects their inputs and
	// consumers. The input listeners report the raw lid and jack switches, the
	// power domain applies the sleep policy, the audio domain owns the route,
	// and the cards domain owns the slot transitions.
	if audioSvc != nil {
		audioSvc.SetNotify(a.notify)
		audioSvc.SetRouteInputs(bt, a.video.HDMI)
	}
	input.SetSwitchHandler(func(code uint16, value int32) {
		switch code {
		case platform.SwitchLid:
			a.power.LidClosed(value == 1)
		case platform.SwitchHeadphoneInsert:
			if audioSvc != nil {
				audioSvc.SetHeadphones(value == 1)
			}
		}
	})
	a.cards.SetNotify(a.notify)
	a.cards.SetOnChange(func(state platform.DataCardState, device string) {
		a.dispatch.Post(func() {
			a.applyCardChange()
			switch state {
			case platform.DataCardMounted:
				// A card can carry newer settings; reconcile once per insertion.
				a.replica.OnCardInserted()
			case platform.DataCardNeedsFormat:
				if !a.cardPrompted {
					a.raiseFormatPrompt()
				}
			}
		})
	})
	if audioSvc != nil {
		audioSvc.Watch()
	}
	a.cards.Watch()

	browser := NewBrowser(BrowserConfig{
		Roots:    a.cards.RomDirs(),
		Sounds:   sfx,
		Settings: a.settings,
	})
	scraper := game.NewScraper(a.settings, wifi, a.cards.RomDirs()[0], browser.InvalidateArt, browser.SetStatus)
	browser.SetScraper(scraper)

	menu := NewMenu(MenuConfig{
		Audio:      audioSvc,
		Input:      input,
		WiFi:       wifi,
		BT:         bt,
		Settings:   a.settings,
		Scraper:    scraper,
		Sounds:     sfx,
		NewUpdater: a.newUpdater,
	})
	menu.OnRestart = a.requestRestart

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
func (a *App) stopFramebufferSplash() {
	if a.splashStop == nil {
		return
	}
	a.splashStopOnce.Do(func() { close(a.splashStop) })
}

// PowerRequest is a pending power transition the loop reported to main, which
// runs the shutdown splash and releases the card before init unmounts it.
type PowerRequest int32

const (
	PowerRequestNone PowerRequest = iota
	PowerRequestOff
	PowerRequestRestart
)

// requestPowerOff asks for a clean shutdown; safe from a worker goroutine.
func (a *App) requestPowerOff() { a.powerReq.Store(int32(PowerRequestOff)) }

// requestRestart asks for a clean restart, used by the update and card-settings paths; safe from a worker goroutine.
func (a *App) requestRestart() { a.powerReq.Store(int32(PowerRequestRestart)) }

// PowerRequest reports the pending transition, PowerRequestNone while the
// loop should keep running.
func (a *App) PowerRequest() PowerRequest { return PowerRequest(a.powerReq.Load()) }

// RestartForDisplay reports that HDMI hotplug asked for a re-exec; main reads
// it after the loop ends and hands the launch request to the next process.
func (a *App) RestartForDisplay() bool { return a.restartForDisplay }

// Session returns the running game session, nil in the launcher, for main's
// post-loop restart handoff.
func (a *App) Session() *game.GameSession { return a.session }

// CurrentLaunch returns the request that started the running session.
func (a *App) CurrentLaunch() *game.LaunchRequest { return a.currentLaunch }

func (a *App) Close() {
	a.closeOnce.Do(a.close)
}

func (a *App) close() {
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

// LaunchFromEnv applies the boot-time launch switches: MINIME_LAUNCH_SYSTEM and MINIME_LAUNCH_ROM boot straight into a game for on-device profiling and smoke tests, MINIME_LAUNCH_SLOT resumes a savestate slot on the way in. MINIME_LAUNCH_CORE/TITLE and MINIME_RESTART_SLOT are set by the display restart so the replacement process can resume and then delete its temporary slot. All are unset in normal runs.
func (a *App) LaunchFromEnv() {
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
		corePath, err = game.ResolveCorePath(os.Getenv("MINIME_LAUNCH_SYSTEM"))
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
	a.launch(&game.LaunchRequest{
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
func (a *App) launch(req *game.LaunchRequest) {
	// The data card's BIOS files are merged into the boot card's bios/ when the
	// card mounts, so the cores keep one real system directory.
	sysDir, _ := filepath.Abs("bios")
	saveDir := game.SaveDirFor(req)
	session, err := game.NewGameSession(game.SessionConfig{
		CorePath:  req.CorePath,
		ROMPath:   req.ROMPath,
		Title:     req.Title,
		System:    req.System,
		SystemDir: sysDir,
		SaveDir:   saveDir,
		RomsDir:   game.RomsDirFor(req),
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

func (a *App) closeSession() {
	if a.session == nil {
		return
	}
	// Quitting the game banks the current state in the next empty slot, so
	// leaving a game never loses progress that was not saved by hand.
	if err := a.session.SaveOnQuit(); err != nil {
		a.osd.Show(platform.Notice{
			Title:     "Save failed",
			Subtitle:  err.Error(),
			Placement: platform.PlacementTopLeft,
		})
	}
	a.menu.SetCoreOptions(nil)
	a.menu.SetSavestates(nil)
	a.menu.SetDiscs(nil)
	a.menu.SetEffects(nil)
	_ = a.session.Close()
	a.session = nil
	// The quit game becomes the launcher's boot focus for next time.
	if req := a.currentLaunch; req != nil && req.Title != "" {
		root := req.Root
		if root == "" {
			root = util.AppRoot()
		}
		last := platform.LastGame{Root: root, System: req.System, Title: req.Title}
		if err := a.settings.Update(func(s *platform.Settings) { s.LastGame = &last }); err == nil && a.browser != nil {
			a.browser.SetSettings(a.settings)
		}
	}
	a.currentLaunch = nil
	a.paused = false
	// The browser's retained screen still shows the last game frame; the
	// browser canvas has to repaint before presents can resume. Buttons held
	// through the handoff need no reseed: the input arbiter polls every frame,
	// so they never register as fresh presses.
	if a.browser != nil {
		a.browser.Invalidate()
	}
	ebiten.SetTPS(60)
}

func (a *App) toggleMenu() {
	if a.menu.IsOpen() {
		a.menu.Close()
		a.paused = false
		if a.session != nil {
			a.session.Resume()
		}
		return
	}
	title := "System menu"
	if a.session != nil {
		a.session.Pause()
		// The menu owns the paused state while it is open.
		a.paused = false
		title = a.session.Title()
	}
	a.menu.Open(a.session != nil, title)
}

// repeatDirs resolves how much auto-repeat the surface owning this frame's
// buttons gets, in the same priority order update() routes them: dialogs, the
// menu, then the browser. A session with no overlay consumes nothing — the core
// reads the published port masks instead.
func (a *App) repeatDirs() uint32 {
	switch {
	case a.dialog != nil:
		return 0
	case a.menu != nil && a.menu.IsOpen():
		return platform.UIRepeatDirs
	case a.session != nil:
		return 0
	case a.browser != nil:
		return a.browser.RepeatDirs()
	}
	return 0
}

// pollInput publishes the port masks for the core, dispatches this frame's
// shortcut chords and returns the pressed buttons for the owning surface. It
// runs every frame — including gameplay — so the tracker never loses sync.
func (a *App) pollInput() uint32 {
	if a.input == nil {
		return 0
	}
	// The emulation goroutine reads the published per-port snapshot instead of
	// the live node masks, which the evdev listeners update off-thread.
	a.input.Publish()
	a.pollGlobalHotkeys()

	pressed, _ := a.uiPoll.Poll(a.input.RawState(), a.repeatDirs())
	if a.suppressUI {
		// Drop this frame's buttons, including any edge still pending: the
		// surface that acted on the press may not be the one still open.
		a.suppressUI = false
		a.uiPoll.Presses(a.input.RawState())
		return 0
	}
	return pressed
}

func (a *App) pollGlobalHotkeys() {
	if a.input == nil {
		return
	}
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
			case platform.ShortcutMenu:
				a.toggleMenu()
			case platform.ShortcutToggleFPS:
				a.showFPS = !a.showFPS
			case platform.ShortcutVolumeUp, platform.ShortcutVolumeDown:
				if a.audio != nil {
					step := 5
					if ev == platform.ShortcutVolumeDown {
						step = -5
					}
					a.audio.AddVolume(step)
				}
			case platform.ShortcutBrightnessUp, platform.ShortcutBrightnessDown:
				a.power.AdjustBrightness(ev == platform.ShortcutBrightnessUp)
			case platform.ShortcutSaveState:
				if a.gameplayActive() {
					a.saveStateSlot()
				}
			case platform.ShortcutLoadState:
				if a.gameplayActive() {
					a.loadStateSlot()
				}
			case platform.ShortcutNextSaveSlot:
				if a.gameplayActive() {
					a.cycleSaveSlot(1)
				}
			case platform.ShortcutPrevSaveSlot:
				if a.gameplayActive() {
					a.cycleSaveSlot(-1)
				}
			case platform.ShortcutPause:
				if a.gameplayActive() {
					a.togglePause()
				}
			case platform.ShortcutScreenshot:
				if a.gameplayActive() {
					a.takeScreenshot()
				} else {
					// Launcher and menus are Ebiten screens; capture them after
					// Draw composites the frame. Suppress this frame's UI input
					// so the B in Menu+B does not also reach the open surface.
					a.suppressUI = true
					a.requestSystemScreenshot()
				}
			case platform.ShortcutSuspend:
				a.power.Suspend()
			}
		default:
			return
		}
	}
}

// notify shows an OSD notice; safe from domain goroutines, which must not touch UI state the frame loop reads.
func (a *App) notify(o platform.Notice) {
	a.dispatch.Post(func() { a.osd.Show(o) })
}

// withFrozenPlayback pauses session audio around fn, used by the power domain around hardware suspend so the DAC does not hold the codec awake.
func (a *App) withFrozenPlayback(fn func()) {
	if a.session != nil {
		a.session.PauseAudio()
	}
	fn()
	if a.session != nil {
		a.session.ResumeAudio()
	}
}

// bankStateForPowerOff banks the running game before a power-off and returns the OSD subtitle describing the outcome. It runs on the main goroutine.
func (a *App) bankStateForPowerOff() string {
	subtitle := "Powering off..."
	if a.session != nil {
		a.session.Pause()
		slot := game.NextEmptySlot(a.session.Slots(), a.session.ActiveStateSlot())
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

// gameplayActive reports whether in-game shortcuts should act: a session is running and the menu is not covering it.
func (a *App) gameplayActive() bool {
	return a.session != nil && (a.menu == nil || !a.menu.IsOpen())
}

func (a *App) Update() error {
	return a.update()
}

func (a *App) update() error {
	// An init system stop or Ctrl-C ends the loop through Ebiten so the session
	// closes its core, player and extracted ROM instead of being killed.
	if a.stop != nil && a.stop.Err() != nil {
		return ebiten.Termination
	}

	// A requested power-off or restart wins over everything else, including the
	// low-battery countdown that raised it: main runs the shutdown splash.
	if a.PowerRequest() != PowerRequestNone {
		a.closeSession()
		return ebiten.Termination
	}

	// The power domain's low-battery countdown holds the frame, so nothing
	// overwrites its message or races the session save before the power-off
	// request fires.
	if a.power.ShuttingDown() {
		return nil
	}

	a.dispatch.Drain()

	if a.splash != nil {
		if a.splash.Update() {
			// Hold the finished logo until every service exists; the browser
			// and menu are not safe to draw before initServices publishes them.
			select {
			case <-a.ready:
			default:
				return nil
			}
			util.BootProfile("splash.done")
			a.stopFramebufferSplash()
			a.splash.Close()
			a.splash = nil
		}
		return nil
	}

	pressed := a.pollInput()
	// SD work pauses while a game, splash or card dialog owns the slot.
	a.cards.SetPolling(a.session == nil && a.splash == nil && a.dialog == nil)
	if a.restartForDisplay {
		return ebiten.Termination
	}
	if a.dialog != nil {
		a.updateDialog(pressed)
		return nil
	}

	if a.menu != nil && a.menu.IsOpen() {
		action := a.menu.Update(pressed)
		switch action {
		case SignalClose:
			if a.session != nil {
				a.session.Resume()
			}
		case SignalDiscSwapped:
			if a.session != nil {
				a.session.Resume()
			}
			a.osd.Show(platform.Notice{
				Icon:      platform.IconCheck,
				Title:     "Disc inserted",
				Subtitle:  fmt.Sprintf("Disc %d", a.menu.SwappedDisc()),
				Placement: platform.PlacementTopLeft,
			})
		case SignalQuitGame:
			a.closeSession()
		case SignalPoweroff:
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

	req := a.browser.Update(pressed)
	if req != nil {
		a.launch(req)
	}
	return nil
}

func (a *App) Draw(screen *ebiten.Image) {
	a.stopFramebufferSplash()
	a.draw(screen)
	if a.screenshotRequested {
		a.screenshotRequested = false
		a.captureSystemScreenshot(screen)
	}
}

func (a *App) draw(screen *ebiten.Image) {
	if !a.firstFrameLogged {
		util.BootProfile("ebiten.first-draw")
		a.firstFrameLogged = true
	}

	if a.splash != nil {
		a.splash.Draw(screen)
		return
	}
	if !a.launcherFirstDrawLogged {
		util.BootProfile("launcher.first-draw")
		a.launcherFirstDrawLogged = true
	}

	// Decide before drawing whether this frame is worth presenting. Ebiten
	// keeps the last presented frame when nothing is drawn, so an idle frame
	// writes nothing and the engine skips the buffer swap, the page flip and
	// the render-thread wake-up. A frame presents when an overlay is up or was
	// just dismissed (the frozen frame still shows it), when a chrome value
	// moved, or when a screenshot asked for the composited frame.
	// A running game presents every frame: its frames arrive on the core's own
	// clock and must be composited whatever the launcher chrome is doing.
	a.chrome = a.chromeStatus()
	if a.session != nil {
		a.frameWillPresent = true
	} else {
		menuOpen := a.menu != nil && a.menu.IsOpen()
		overlayActive := menuOpen || a.dialog != nil || a.showFPS || a.osd.Visible() ||
			(a.paused && !menuOpen)
		clearing := a.overlaysActive && !overlayActive
		a.overlaysActive = overlayActive
		a.frameWillPresent = overlayActive || clearing || a.chrome != a.chromeShown ||
			a.screenshotRequested
	}

	// A running game on a TV output draws itself at native resolution and
	// the launcher contributes only its overlay layers.
	if a.session != nil && a.video.HDMI() {
		a.session.Draw(screen)
		a.video.UIPresent(screen, func(dst *ebiten.Image) {
			a.drawMenuSurface(dst)
			a.drawChromeSurface(dst, true)
			a.drawDialogSurface(dst)
			a.osd.Draw(dst)
		})
		return
	}
	a.video.UIPresent(screen, a.drawSurfaces)
}

// updateDialog routes one input poll through the open dialog, plays the matching interface Sound and runs its answer when it closes. pressed is edge-only: the arbiter gives dialog owners no auto-repeat.
func (a *App) updateDialog(pressed uint32) {
	d := a.dialog
	switch d.Update(pressed) {
	case DialogMoved:
		a.sfx.PlayNav()
	case DialogConfirmed:
		a.sfx.PlayEnter()
	case DialogCancelled:
		a.sfx.PlayBack()
	default:
		return
	}
	a.dialog = nil
	if d.OnAnswer != nil {
		d.OnAnswer(d.Cursor())
	}
}

// chromeStatus reads the live status-bar inputs (mockup 01): Wi-Fi, Bluetooth,
// battery and clock at the top-right. Gameplay frames don't show launcher
// chrome. The menu covers the launcher with its palette backdrop, so the tray
// switches to the menu's foreground colors while it is open.
func (a *App) chromeStatus() StatusBar {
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

func (a *App) Layout(w, h int) (int, int) {
	if a.session != nil {
		return a.session.Layout(w, h)
	}
	if w <= 0 || h <= 0 {
		return platform.DefaultWidth, platform.DefaultHeight
	}
	return w, h
}

// --- platform.Card dialogs ---
//
// The cards domain reports data-card transitions through onChange; the app
// answers them with the format and settings-replica dialogs below. The modal
// itself is a ListDialog MenuList, drawn through the one render path in ui.go.

// raiseFormatPrompt offers to prepare an unusable card. Formatting erases the card, so it always takes an explicit yes.
func (a *App) raiseFormatPrompt() {
	a.cardPrompted = true
	a.dialog = &Dialog{}
	*a.dialog = NewDialog("TF2 is not FAT32",
		"Format it as a Minime TF2 card?\nEverything on it will be erased.",
		"Format", "Cancel")
	a.dialog.OnAnswer = func(choice int) {
		if choice != 0 {
			return
		}
		if err := a.cards.FormatPending(); err != nil {
			a.browser.SetStatus("Format failed: " + err.Error())
			return
		}
		a.browser.SetRoots(a.cards.RomDirs())
		if err := a.replica.Rebuild(); err != nil {
			a.browser.SetStatus("Settings: " + err.Error())
		}
		a.browser.SetStatus("TF2 ready")
	}
}

// promptSettingsSync asks whether to adopt the data card's settings. It blocks
// until the user has answered, so it runs on the replica's sync goroutine.
func (a *App) promptSettingsSync(d platform.SyncDecision) bool {
	answer := make(chan int, 1)
	a.dispatch.Post(func() {
		a.cardPrompted = true
		dlg := NewDialog(d.Title, d.Body, "Apply TF2's", "Keep TF1's")
		dlg.OnAnswer = func(choice int) { answer <- choice }
		a.dialog = &dlg
	})
	return <-answer == 0
}

// confirmSettingsAdoption offers a reboot after the TF2 card's settings were
// applied: they only take effect on a fresh boot, and the store reloads the
// adopted file so a pre-reboot save cannot write the stale copy back.
func (a *App) confirmSettingsAdoption() {
	_ = a.settings.Reload()
	a.dialog = &Dialog{}
	*a.dialog = NewDialog("Settings applied", "Reboot the device to take effect?", "Reboot", "Later")
	a.dialog.OnAnswer = func(choice int) {
		if choice == 0 {
			a.requestRestart()
		}
	}
}

// applyCardChange refreshes the browser library after the second slot changes.
func (a *App) applyCardChange() {
	if a.cards == nil {
		return
	}
	if a.browser != nil {
		a.browser.SetRoots(a.cards.RomDirs())
	}
	a.cardPrompted = false
	a.replica.Reset()
}

// fatal reports a startup failure and exits.
func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
