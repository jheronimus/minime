package main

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

	"github.com/hajimehoshi/ebiten/v2"
)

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
	prof    *frameProfiler
	uiPoll  uiInputPoll
	osd     osd
	showFPS bool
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
	currentLaunch *LaunchRequest

	// Second-card handling: the slot is polled while the launcher is idle and
	// any prompt waits until no game is running.
	cards        *CardManager
	dialog       *dialog
	cardPrompted bool
	// settingsChecked gates the once-per-insertion replica reconcile;
	// settingsSyncActive/settingsSyncAgain coalesce on-save mirror pushes.
	settingsChecked         bool
	settingsSyncActive      atomic.Bool
	settingsSyncAgain       atomic.Bool
	firstFrameLogged        bool
	launcherFirstDrawLogged bool

	// frameWillPresent tells the browser whether this frame is worth
	// presenting, so an idle launcher skips the canvas blit and buffer swap.
	frameWillPresent bool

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

// drawBase renders the bottom layer: the running game or the browser, plus
// the pause label. On HDMI with a session the game already went to the screen
// at native resolution, so the base stays empty. It reports whether it wrote
// the base, so chrome is painted only over a fresh frame and not composited
// over itself on idle frames.
func (a *app) drawBase(dst *ebiten.Image) bool {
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
		drawText(dst, "Paused", 24, 24, TextOptions{Size: textBody, Weight: weightSemiBold})
	}
	return painted
}

// drawMenuSurface renders the open system menu.
func (a *app) drawMenuSurface(dst *ebiten.Image) {
	if a.menu != nil && a.menu.IsOpen() {
		a.menu.Draw(dst)
	}
}

// drawChromeSurface renders the launcher status bar and the FPS readout.
// painted reports whether the base layer was rewritten below it.
func (a *app) drawChromeSurface(dst *ebiten.Image, painted bool) {
	menuOpen := a.menu != nil && a.menu.IsOpen()
	// Launcher chrome: status bar on every launcher-context screen, and over
	// the full-screen in-game menu so the tray stays put there too. On an
	// idle frame the base is untouched, so redrawing the tray would blend
	// its antialiased edges over the copy already on screen.
	if (a.session == nil && painted) || menuOpen {
		drawStatusBar(dst, dst.Bounds().Dx(), a.chromeStatus())
	}
	if a.showFPS {
		fps := ebiten.ActualFPS()
		if a.session != nil {
			fps = a.session.EmuFPS()
		}
		drawFPSOverlay(dst, fps)
	}
}

// drawDialogSurface renders the modal dialog (card format, settings sync).
func (a *app) drawDialogSurface(dst *ebiten.Image) {
	if a.dialog != nil {
		a.dialog.draw(dst)
	}
}

// drawSurfaces composites every screen layer in order: base, menu, chrome,
// dialog, OSD.
func (a *app) drawSurfaces(dst *ebiten.Image) {
	painted := a.drawBase(dst)
	a.drawMenuSurface(dst)
	a.drawChromeSurface(dst, painted)
	a.drawDialogSurface(dst)
	a.osd.draw(dst)
}

// initServices builds every launcher service and publishes it to the app. It runs off the main goroutine, so the splash owns the screen while this work and Ebiten's own initialization proceed in parallel.
func (a *app) initServices() {
	a.settings.OnSaved = a.requestSettingsMirror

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

	browser := NewBrowser(a.cards.RomDirs()[0])
	browser.SetRoots(a.cards.RomDirs())
	browser.SetSounds(sfx)
	browser.SetSettings(a.settings)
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
	// The quit game becomes the launcher's boot focus for next time.
	if req := a.currentLaunch; req != nil && req.Title != "" {
		root := req.Root
		if root == "" {
			root = appRoot()
		}
		last := LastGame{Root: root, System: req.System, Title: req.Title}
		if err := a.settings.Update(func(s *Settings) { s.LastGame = &last }); err == nil && a.browser != nil {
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

// uiOwner identifies which surface consumes a frame's buttons; it selects the
// auto-repeat profile. The tracker polls every frame regardless of owner, so
// buttons held through any handoff (menu, dialog, game edit, session end)
// stay edge-detected and can never leak as fresh presses — the role the old
// per-screen repeaters and SeedInput calls played.
type uiOwner uint8

const (
	uiOwnerNone   uiOwner = iota // gameplay, splash, shutdown: no UI consumer
	uiOwnerDialog                // modal dialogs: edge-only, no auto-repeat
	uiOwnerList                  // scrolling lists: all directions auto-repeat
)

// uiInputPoll is the launcher's single button arbiter: it edge-detects the
// input service's raw mask once per frame and injects held-direction repeats
// for list surfaces.
type uiInputPoll struct {
	repeater buttonRepeater
}

// poll returns this frame's pressed buttons for owner. Every call advances the
// tracker, even for uiOwnerNone, so the edge state never goes stale.
func (p *uiInputPoll) poll(mask uint32, owner uiOwner) uint32 {
	if owner != uiOwnerList {
		return p.repeater.poll(mask) // edge-only
	}
	return p.repeater.poll(mask,
		DeviceIDJoypadUp, DeviceIDJoypadDown, DeviceIDJoypadLeft, DeviceIDJoypadRight)
}

// uiOwner resolves which surface owns this frame's buttons, in the same
// priority order update() routes them: dialogs, the menu, then the browser;
// a session with no overlay consumes nothing (the core reads the published
// port masks instead).
func (a *app) uiOwner() uiOwner {
	switch {
	case a.dialog != nil:
		return uiOwnerDialog
	case a.menu != nil && a.menu.IsOpen():
		return uiOwnerList
	case a.session != nil:
		return uiOwnerNone
	case a.browser != nil:
		return a.browser.inputOwner()
	}
	return uiOwnerNone
}

// pollInput publishes the port masks for the core, dispatches this frame's
// shortcut chords and returns the pressed buttons for the owning surface. It
// runs every frame — including gameplay — so the tracker never loses sync.
func (a *app) pollInput() uint32 {
	if a.input == nil {
		return 0
	}
	// The emulation goroutine reads the published per-port snapshot instead of
	// the live node masks, which the evdev listeners update off-thread.
	a.input.Publish()
	a.pollGlobalHotkeys()

	pressed := a.uiPoll.poll(a.input.RawState(), a.uiOwner())
	if a.suppressUI {
		a.suppressUI = false
		pressed = 0
	}
	return pressed
}

func (a *app) pollGlobalHotkeys() {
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
			case ShortcutMenu:
				a.toggleMenu()
			case ShortcutToggleFPS:
				a.showFPS = !a.showFPS
			case ShortcutVolumeUp, ShortcutVolumeDown:
				if a.audio != nil {
					a.audio.AdjustVolume(ev == ShortcutVolumeUp)
				}
			case ShortcutBrightnessUp, ShortcutBrightnessDown:
				a.power.AdjustBrightness(ev == ShortcutBrightnessUp)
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
					// Draw composites the frame. Suppress this frame's UI input
					// so the B in Menu+B does not also reach the open surface.
					a.suppressUI = true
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
	pressed := a.pollInput()
	prof.record(&prof.hotkeys, start)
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
		start = prof.now()
		action := a.menu.Update(pressed)
		prof.record(&prof.ui, start)
		switch action {
		case MenuResultClose:
			if a.session != nil {
				a.session.Resume()
			}
		case MenuResultDiscSwapped:
			if a.session != nil {
				a.session.Resume()
			}
			a.osd.show(NoticeOptions{
				Icon:      IconCheck,
				Title:     "Disc Inserted",
				Subtitle:  fmt.Sprintf("Disc %d", a.menu.SwappedDisc()),
				Placement: noticeTopLeft,
			})
		case MenuResultQuitGame:
			a.closeSession()
		case MenuResultPoweroff:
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
	req := a.browser.Update(pressed)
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
	chromeChanged := false
	if a.session == nil || menuOpen {
		status := a.chromeStatus()
		chromeChanged = status != a.lastChromeStatus
		a.lastChromeStatus = status
	}
	a.frameWillPresent = overlayActive || clearing || chromeChanged || a.screenshotRequested

	if a.video.HDMI() {
		a.drawHDMI(screen, prof)
		return
	}

	a.drawSurfaces(screen)
	prof.record(&prof.base, start)
}

// drawHDMI presents the UI through a 640x480 logical canvas scaled to the TV output. Gameplay frames go straight to the screen so cores keep their native resolution; the canvas then only carries the overlay layers.
func (a *app) drawHDMI(screen *ebiten.Image, prof *frameProfiler) {
	if a.uiCanvas == nil {
		a.uiCanvas = ebiten.NewImage(defaultWidth, defaultHeight)
	}
	a.frameWillPresent = true
	if a.session != nil {
		start := prof.now()
		a.session.Draw(screen)
		prof.record(&prof.base, start)
		a.uiCanvas.Clear()
		a.drawMenuSurface(a.uiCanvas)
		a.drawChromeSurface(a.uiCanvas, true)
		a.drawDialogSurface(a.uiCanvas)
		a.osd.draw(a.uiCanvas)
	} else {
		a.drawSurfaces(a.uiCanvas)
	}

	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	scale, ox, oy := fitRect(defaultWidth, defaultHeight, w, h, fitContain)
	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
	opts.GeoM.Scale(scale, scale)
	opts.GeoM.Translate(float64(ox), float64(oy))
	screen.DrawImage(a.uiCanvas, opts)
}

// updateDialog routes one input poll through the open dialog, plays the matching interface sound and runs its answer when it closes. pressed is edge-only: the arbiter gives dialog owners no auto-repeat.
func (a *app) updateDialog(pressed uint32) {
	d := a.dialog
	switch d.update(pressed) {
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

// --- Card dialogs ---
//
// The cards domain reports data-card transitions through onChange; the app
// answers them with the format and settings-replica dialogs below. The dialog
// primitive itself lives in ui.go.

// raiseFormatPrompt offers to prepare an unusable card. Formatting erases the card, so it always takes an explicit yes.
func (a *app) raiseFormatPrompt() {
	a.cardPrompted = true
	a.dialog = &dialog{
		Title:   "TF2 Is Not FAT32",
		Body:    "Format it as a Minime TF2 card?\nEverything on it will be erased.",
		Actions: []string{"Format", "Cancel"},
		onAnswer: func(choice int) {
			if choice != 0 {
				return
			}
			if err := a.cards.FormatPending(); err != nil {
				a.browser.SetStatus("Format failed: " + err.Error())
				return
			}
			a.browser.SetRoots(a.cards.RomDirs())
			if data, ok := a.cards.DataCard(); ok {
				if _, err := SyncSettings(a.cards.System(), data, nil); err != nil {
					a.browser.SetStatus("Settings: " + err.Error())
				}
			}
			a.settingsChecked = true
			a.browser.SetStatus("TF2 ready")
		},
	}
}

// requestSettingsMirror pushes the live config to a mounted TF2 replica after
// a settings save. SyncSettings with a nil prompt only mirrors when the
// replica is not newer, so it can never clobber settings awaiting a decision.
// Saves are coalesced: at most one sync runs at a time, and saves landing
// during it mark one more pass.
func (a *app) requestSettingsMirror() {
	a.settingsSyncAgain.Store(true)
	if !a.settingsSyncActive.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer a.settingsSyncActive.Store(false)
		for a.settingsSyncAgain.CompareAndSwap(true, false) {
			if data, ok := a.cards.DataCard(); ok {
				if _, err := SyncSettings(a.cards.System(), data, nil); err != nil && a.browser != nil {
					a.onMain(func() { a.browser.SetStatus("Settings sync: " + err.Error()) })
				}
			}
		}
	}()
}

// checkSettingsReplica reconciles the TF1 card's live settings with the TF2 card's mirror. It runs once per card change, on its own goroutine: the adoption prompt blocks until the user has answered.
func (a *app) checkSettingsReplica() {
	if a.settingsChecked {
		return
	}
	data, ok := a.cards.DataCard()
	if !ok {
		return
	}
	a.settingsChecked = true
	go func() {
		adopted, err := SyncSettings(a.cards.System(), data, a.promptSettingsSync)
		if err != nil {
			a.onMain(func() { a.browser.SetStatus("Settings: " + err.Error()) })
			return
		}
		if adopted {
			a.onMain(a.confirmSettingsAdoption)
		}
	}()
}

// promptSettingsSync asks whether to adopt the data card's settings. It blocks until the user has answered, so it runs on the sync goroutine.
func (a *app) promptSettingsSync(d SyncDecision) bool {
	answer := make(chan int, 1)
	a.onMain(func() {
		a.cardPrompted = true
		a.dialog = &dialog{
			Title:    d.Title,
			Body:     d.Body,
			Actions:  []string{"Apply TF2's", "Keep TF1's"},
			onAnswer: func(choice int) { answer <- choice },
		}
	})
	return <-answer == 0
}

// confirmSettingsAdoption offers a reboot after the TF2 card's settings were applied: they only take effect on a fresh boot, and the store reloads the adopted file so a pre-reboot save cannot write the stale copy back.
func (a *app) confirmSettingsAdoption() {
	_ = a.settings.Reload()
	a.dialog = &dialog{
		Title:   "Settings Applied",
		Body:    "Reboot the device to take effect?",
		Actions: []string{"Reboot", "Later"},
		onAnswer: func(choice int) {
			if choice == 0 {
				a.requestRestart()
			}
		},
	}
}

// applyCardChange refreshes the browser library and per-card save layout after the second slot changes.
func (a *app) applyCardChange() {
	if a.cards == nil {
		return
	}
	if a.browser != nil {
		a.browser.SetRoots(a.cards.RomDirs())
	}
	for _, card := range a.cards.Cards() {
		migrateSavestateLayout(card.SaveDir())
	}
	a.cardPrompted = false
	a.settingsChecked = false
}
