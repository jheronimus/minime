// shell.go is the launcher: one Ebiten loop that owns the machine, the modals
// and the game list. It navigates between the menus.go and dialogs.go pages,
// runs the game session, and hands every frame to ui.go to paint.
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
	"github.com/jheronimus/minime/launcher/library"
	"github.com/jheronimus/minime/launcher/logger"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/settings"

	"github.com/hajimehoshi/ebiten/v2"
)

// SplashScreen is the bootsplash animation the Shell draws while its services
// start; implemented by boot.SplashState. shell never imports boot, so the
// runtime talks to the splash through this interface.
type SplashScreen interface {
	Update() bool
	Draw(*ebiten.Image)
	Close()
}

// Config is what main hands the shell: the process stop signal, the
// already-probed card manager and settings store, the audio warm-up's
// readiness call, the running bootsplash (if any) and the OTA updater factory.
type Config struct {
	Stop       context.Context
	Cards      *platform.CardManager
	Settings   *settings.SettingsStore
	AudioWait  func() (*platform.Audio, *SoundEffects, error)
	Splash     SplashScreen
	SplashStop chan struct{}
	// NewUpdater builds the interactive OTA updater for the menu's update
	// page; nil leaves the page reporting updates as unavailable.
	NewUpdater func(onMain func(fn func()), setStatus func(string), setBusy func(bool)) Updater
	// Monitor is the opt-in system profiler shared with the game session and
	// the scraper; nil or disabled leaves every consumer inert.
	Monitor *logger.Monitor
}

// Shell is the Ebiten loop: it owns the machine domains, the game session,
// the browser, the menu and the one dialog that may be up.
type Shell struct {
	power    *platform.Power
	video    *platform.Video
	input    *platform.InputService
	audio    *platform.Audio
	browser  *GameList
	menu     *Menu
	scraper  *library.Scraper
	wifi     platform.WiFiBackend
	bt       platform.BluetoothBackend
	session  *game.GameSession
	settings *settings.SettingsStore
	sfx      *SoundEffects
	splash   SplashScreen
	monitor  *logger.Monitor
	uiPoll   platform.PadState
	osd      OSD
	showFPS  bool

	// suppressUI drops one frame's buttons after a system chord consumed them
	// (the B in Menu+B must not also reach the open menu as a Back/close).
	suppressUI bool
	// screenshotRequested is set by the Menu+B chord and fulfilled in Draw,
	// after the whole frame (including menus and OSD chrome) is composited.
	screenshotRequested bool

	// restartForDisplay is set when HDMI is plugged or unplugged. Ebiten's GBM
	// backend has no runtime output switch, so the launcher re-executes itself
	// and lets prepareDisplayOutput pick the new connector.
	restartForDisplay bool
	// currentLaunch is the game that started the running session, used to
	// resume it after that re-exec.
	currentLaunch *library.Game

	// Second-card handling: the slot is polled while the launcher is idle and
	// any prompt waits until no game is running.
	cards                   *platform.CardManager
	replica                 *settings.SettingsReplica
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

	// powerReq holds a pending power transition. It ends the frame loop so main
	// can run the shutdown splash and release the card. It is atomic because the
	// update download and the low-battery timer can raise it from their own
	// goroutine; closeOnce lets that same path close twice safely.
	powerReq  atomic.Int32
	closeOnce sync.Once
}

// NewShell creates the loop's shell immediately and wires the services in the
// background, so Ebiten and the framebuffer splash can start without waiting
// for audio, the browser scan or the D-Bus clients.
func NewShell(cfg Config) *Shell {
	ebiten.SetWindowTitle("Minime")
	ebiten.SetWindowResizingMode(ebiten.WindowResizingModeEnabled)
	ebiten.SetTPS(60)
	// Draw only presents frames that changed something; the screen keeps its
	// last content between presents. Every draw path fully covers the screen,
	// so nothing relies on the per-frame clear.
	ebiten.SetScreenClearedEveryFrame(false)

	s := &Shell{
		settings:   cfg.Settings,
		stop:       cfg.Stop,
		cards:      cfg.Cards,
		audioWait:  cfg.AudioWait,
		newUpdater: cfg.NewUpdater,
		splash:     cfg.Splash,
		monitor:    cfg.Monitor,
		splashStop: cfg.SplashStop,
		ready:      make(chan struct{}),
		dispatch:   NewDispatcher(),
	}
	// The replica owns when the data card's settings mirror is pushed or
	// adopted; the shell only supplies the dialogs and status line it needs.
	s.replica = settings.NewSettingsReplica(cfg.Cards, cfg.Settings)
	s.replica.Prompt = s.promptSettingsSync
	s.replica.Status = func(msg string) { s.dispatch.Post(func() { s.browser.SetStatus(msg) }) }
	s.replica.Adopted = func() { s.dispatch.Post(s.confirmSettingsAdoption) }
	// The video domain probes the panel and HDMI and applies the boot-time
	// window layout before the loop starts.
	s.video = platform.NewVideo(platform.VideoDeps{
		OnLayout: func(on bool) {
			if s.browser != nil {
				s.browser.SetHDMIMode(on)
			}
		},
		Reexec: func() { s.restartForDisplay = true },
		Notify: s.notify,
		// Power is built below, so the panel is reached through s at call time.
		PanelOn: func(on bool) {
			if s.power != nil {
				s.power.SetPanelOn(on)
			}
		},
	})
	s.power = platform.NewPower(platform.PowerDeps{
		Settings: cfg.Settings,
		// A closed lid means sleep only when the handheld screen is still the
		// display; on HDMI the device keeps running on the TV.
		HDMIActive:      s.video.HDMI,
		OnMain:          s.dispatch.Post,
		FrozenPlayback:  s.withFrozenPlayback,
		BankState:       s.bankStateForPowerOff,
		Notify:          s.notify,
		PowerOffRequest: s.requestPowerOff,
	})
	// The persisted backlight level is restored once the probes inside
	// NewPower have clamped its range; power is the first service boot needs.
	cfg.Settings.Restore(settings.BootSinks{Brightness: s.power.SetBrightness})
	// NewVideo ran before Power existed, so its boot-time panel switch had no
	// receiver. Applying the current HDMI state now is what actually blanks the
	// handheld panel when the launcher starts on a TV.
	s.power.SetPanelOn(!s.video.HDMI())
	go s.initServices()
	return s
}

// drawBase renders the bottom layer: the running game or the browser, plus
// the pause label. On HDMI with a session the game already went to the screen
// at native resolution, so the base stays empty. It reports whether it wrote
// the base, so chrome is painted only over a fresh frame.
func (s *Shell) drawBase(dst *ebiten.Image) bool {
	painted := false
	if s.session != nil {
		if s.video.HDMI() {
			return false
		}
		s.session.Draw(dst)
		painted = true
	} else if s.browser != nil {
		painted = s.browser.Draw(dst, s.frameWillPresent)
	}
	// The pause shortcut freezes the game under a small label; the menu has
	// its own paused card, so only draw this while no overlay is open.
	if s.paused && (s.menu == nil || !s.menu.IsOpen()) {
		DrawText(dst, "Paused", 24, 24, TextOptions{Size: textBody, Weight: weightSemiBold})
	}
	return painted
}

// drawMenuSurface renders the open system menu.
func (s *Shell) drawMenuSurface(dst *ebiten.Image) {
	if s.menu != nil && s.menu.IsOpen() {
		s.menu.Draw(dst)
	}
}

// drawChromeSurface renders the launcher status bar and the FPS readout.
// painted reports whether the base layer was rewritten below it.
func (s *Shell) drawChromeSurface(dst *ebiten.Image, painted bool) {
	menuOpen := s.menu != nil && s.menu.IsOpen()
	// Launcher chrome: status bar on every launcher-context screen, and over
	// the full-screen in-game menu so the tray stays put there too. On an idle
	// frame the base is untouched, so redrawing the tray would blend its
	// antialiased edges over the copy already on screen.
	if (s.session == nil && painted) || menuOpen {
		w, _ := DesignSize(dst.Bounds().Dx(), dst.Bounds().Dy())
		DrawStatusBar(dst, w, s.chrome)
		s.chromeShown = s.chrome
	}
	fps := ebiten.ActualFPS()
	if s.session != nil {
		fps = s.session.EmuFPS()
	}
	s.monitor.FPS(fps)
	if s.showFPS {
		DrawFPSOverlay(dst, fps)
	}
}

// drawDialogSurface renders the one modal dialog (card format, settings sync).
func (s *Shell) drawDialogSurface(dst *ebiten.Image) {
	if s.dialog != nil {
		s.dialog.Draw(dst)
	}
}

// drawSurfaces composites every screen layer in order: base, menu, chrome,
// dialog, OSD.
func (s *Shell) drawSurfaces(dst *ebiten.Image) {
	// The base is always offered the frame: the browser advances its carousel
	// glide and drains artwork here, and reports whether it wrote anything. It
	// declines only when it is settled and nothing needs presenting, so an idle
	// launcher still writes nothing and the engine skips the buffer swap.
	painted := s.drawBase(dst)
	if !painted && !s.frameWillPresent {
		return
	}
	s.drawMenuSurface(dst)
	s.drawChromeSurface(dst, painted)
	s.drawDialogSurface(dst)
	s.osd.Draw(dst)
}

// initServices builds every launcher service and publishes it to the shell. It
// runs off the main goroutine, so the splash owns the screen while this work
// and Ebiten's own initialization proceed in parallel.
func (s *Shell) initServices() {
	audioSvc, sfx, err := s.audioWait()
	if err != nil {
		// A wedged sound server must not keep the UI on a blank screen: run
		// silent instead. Every consumer below tolerates nil audio.
		fmt.Fprintf(os.Stderr, "audio unavailable, continuing silent: %v\n", err)
		audioSvc, sfx = nil, nil
	}

	wifi := platform.NewWiFiService(s.notify)
	bt := platform.NewBluetoothService(s.notify)
	s.settings.Restore(settings.BootSinks{WiFi: wifi, Bluetooth: bt})
	wifi.PrewarmScan()
	// The auto time zone follows the network: refresh it whenever Wi-Fi is up.
	go s.settings.WatchAutoZone(func() bool { return wifi.State().ConnectedSSID != "" })

	input := platform.NewInputService(s.notify)

	// The domains wire their own loops; the shell only connects their inputs
	// and consumers. The input listeners report the raw lid and jack switches,
	// the power domain applies the sleep policy, the audio domain owns the
	// route, and the cards domain owns the slot transitions.
	if audioSvc != nil {
		audioSvc.SetNotify(s.notify)
		audioSvc.SetRouteInputs(bt, s.video.HDMI)
	}
	input.SetSwitchHandler(func(code uint16, value int32) {
		switch code {
		case platform.SwitchLid:
			s.power.LidClosed(value == 1)
		case platform.SwitchHeadphoneInsert:
			if audioSvc != nil {
				audioSvc.SetHeadphones(value == 1)
			}
		}
	})
	s.cards.SetNotify(s.notify)
	s.cards.SetOnChange(func(state platform.DataCardState, device string) {
		s.dispatch.Post(func() {
			if s.cards != nil {
				if s.browser != nil {
					s.browser.SetRoots(s.cards.RomDirs())
				}
				s.cardPrompted = false
				s.replica.Reset()
			}
			switch state {
			case platform.DataCardMounted:
				// A card can carry newer settings; reconcile once per insertion.
				s.replica.OnCardInserted()
			case platform.DataCardNeedsFormat:
				if !s.cardPrompted {
					s.raiseFormatPrompt()
				}
			}
		})
	})
	if audioSvc != nil {
		audioSvc.Watch()
	}
	s.cards.Watch()

	browser := NewGameList(GameListConfig{
		Roots:    s.cards.RomDirs(),
		Sounds:   sfx,
		Settings: s.settings,
		WiFi:     wifi,
	})
	scraper := library.NewScraper(s.settings, wifi, s.cards.RomDirs()[0], browser.InvalidateArt, browser.SetStatus, s.monitor)
	browser.SetScraper(scraper)

	menu := NewMenu(input, wifi, bt, s.settings, scraper, sfx, s.newUpdater)
	menu.OnRestart = s.requestRestart
	browser.openMenu = func(p menuPage) {
		menu.Open(false, "Settings")
		menu.openSetup(p)
	}

	s.input = input
	s.audio = audioSvc
	s.browser = browser
	s.menu = menu
	s.scraper = scraper
	s.wifi = wifi
	s.bt = bt
	s.sfx = sfx

	// Booting with HDMI already attached skips the hotplug event, so apply the
	// TV layout to the browser before the first frame.
	if s.video.HDMI() {
		s.browser.SetHDMIMode(true)
	}
	// The persisted last game seeds the browser cursor; the scan may still be
	// running, in which case the focus lands when it completes.
	s.settings.Restore(settings.BootSinks{LastGame: browser.FocusLastGame})
	close(s.ready)
}

// stopFramebufferSplash stops the fbdev splash renderer once Ebiten owns the panel.
func (s *Shell) stopFramebufferSplash() {
	if s.splashStop == nil {
		return
	}
	s.splashStopOnce.Do(func() { close(s.splashStop) })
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
func (s *Shell) requestPowerOff() { s.powerReq.Store(int32(PowerRequestOff)) }

// requestRestart asks for a clean restart, used by the update and card-settings paths; safe from a worker goroutine.
func (s *Shell) requestRestart() { s.powerReq.Store(int32(PowerRequestRestart)) }

// PowerRequest reports the pending transition, PowerRequestNone while the
// loop should keep running.
func (s *Shell) PowerRequest() PowerRequest { return PowerRequest(s.powerReq.Load()) }

// RestartForDisplay reports that HDMI hotplug asked for a re-exec; main reads
// it after the loop ends and hands the launch request to the next process.
func (s *Shell) RestartForDisplay() bool { return s.restartForDisplay }

// Session returns the running game session, nil in the launcher, for main's
// post-loop restart handoff.
func (s *Shell) Session() *game.GameSession { return s.session }

// CurrentLaunch returns the game that started the running session.
func (s *Shell) CurrentLaunch() *library.Game { return s.currentLaunch }

// Close shuts the services down in reverse boot order, after banking the running game's state.
func (s *Shell) Close() {
	s.closeOnce.Do(s.close)
}

func (s *Shell) close() {
	s.stopFramebufferSplash()
	// A shutdown or a signal can end the loop before the background services
	// finish; do not tear down half-built state.
	select {
	case <-s.ready:
	case <-time.After(2 * time.Second):
	}
	if s.splash != nil {
		s.splash.Close()
		s.splash = nil
	}
	s.closeSession()
	if s.scraper != nil {
		_ = s.scraper.Close()
	}
	if s.browser != nil {
		_ = s.browser.Close()
	}
	if s.audio != nil {
		_ = s.audio.Close()
	}
	if s.video != nil {
		s.video.Close()
	}
	if s.power != nil {
		s.power.Close()
	}
	if s.input != nil {
		_ = s.input.Close()
	}
	if s.bt != nil {
		_ = s.bt.Close()
	}
	if s.wifi != nil {
		_ = s.wifi.Close()
	}
	if s.monitor != nil {
		s.monitor.Stop()
		s.monitor.Dump()
	}
}

// LaunchFromEnv applies the boot-time launch switches: MINIME_LAUNCH_SYSTEM and
// MINIME_LAUNCH_ROM boot straight into a game for on-device profiling and smoke
// tests, MINIME_LAUNCH_SLOT resumes a savestate slot on the way in.
// MINIME_LAUNCH_CORE/TITLE and MINIME_RESTART_SLOT are set by the display
// restart so the replacement process can resume and then delete its temporary
// slot. All are unset in normal runs.
func (s *Shell) LaunchFromEnv() {
	rom := os.Getenv("MINIME_LAUNCH_ROM")
	if rom == "" {
		return
	}
	<-s.ready
	if s.splash != nil {
		s.stopFramebufferSplash()
		s.splash.Close()
		s.splash = nil
	}
	corePath := os.Getenv("MINIME_LAUNCH_CORE")
	if corePath == "" {
		var err error
		corePath, err = library.ResolveCorePath(os.Getenv("MINIME_LAUNCH_SYSTEM"))
		if err != nil {
			fmt.Fprintln(os.Stderr, fmt.Errorf("launch: %w", err))
			os.Exit(1)
		}
	}
	slot := -1
	if v := os.Getenv("MINIME_LAUNCH_SLOT"); v != "" {
		if n, err := strconv.Atoi(v); err != nil || n < 0 {
			fmt.Fprintf(os.Stderr, "launch: bad MINIME_LAUNCH_SLOT %q\n", v)
		} else {
			slot = n
		}
	}
	launch := library.Game{System: os.Getenv("MINIME_LAUNCH_SYSTEM"), Title: os.Getenv("MINIME_LAUNCH_TITLE")}
	s.launch(launch.Launch(corePath, rom, slot))
	if s.session == nil {
		os.Exit(1)
	}
}

// launch creates the game session for g, resuming its savestate slot when one is set.
func (s *Shell) launch(g library.Game) {
	// The data card's BIOS files are merged into the boot card's bios/ when the
	// card mounts, so the cores keep one real system directory.
	sysDir, _ := filepath.Abs("bios")
	session, err := game.NewGameSession(game.SessionConfig{
		Game:      g,
		SystemDir: sysDir,
		Video:     s.video,
		Input:     s.input,
		Audio:     s.audio,
		Settings:  s.settings,
		Monitor:   s.monitor,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "launch error: %v\n", err)
		s.browser.SetStatus(err.Error())
		return
	}
	if g.Slot >= 0 {
		if err := session.LoadState(g.Slot); err != nil {
			fmt.Fprintf(os.Stderr, "resume slot %d failed: %v\n", g.Slot, err)
			s.browser.SetStatus("Resume failed, starting over: " + err.Error())
		} else {
			fmt.Fprintf(os.Stderr, "resume slot %d ok\n", g.Slot)
			// The display restart's temporary state has done its job.
			if v := os.Getenv("MINIME_RESTART_SLOT"); v != "" {
				if n, convErr := strconv.Atoi(v); convErr == nil && n == g.Slot {
					_ = session.DeleteState(n)
					_ = os.Unsetenv("MINIME_RESTART_SLOT")
				}
			}
		}
	}
	s.session = session
	s.currentLaunch = &g
	s.menu.BindRun(session)
	// The app loop presents the newest frame; the session paces the core on its
	// own goroutine from here on.
	ebiten.SetTPS(ebiten.SyncWithFPS)
	session.Start()
}

func (s *Shell) closeSession() {
	if s.session == nil {
		return
	}
	// Quitting the game banks the current state in the next empty slot, so
	// leaving a game never loses progress that was not saved by hand.
	if err := s.session.SaveOnQuit(); err != nil {
		s.flashErr("Save failed", err)
	}
	s.menu.BindRun(nil)
	_ = s.session.Close()
	s.session = nil
	// The quit game becomes the launcher's boot focus for next time.
	if last := s.currentLaunch; last != nil && last.Title != "" {
		root := last.Root
		if root == "" {
			root = settings.AppRoot()
		}
		focus := settings.LastGame{Root: root, System: last.System, Title: last.Title}
		if err := s.settings.Update(func(cfg *settings.Settings) { cfg.LastGame = &focus }); err == nil && s.browser != nil {
			s.browser.SetSettings(s.settings)
		}
	}
	s.currentLaunch = nil
	s.paused = false
	// The browser's retained screen still shows the last game frame; the
	// browser canvas has to repaint before presents can resume. Buttons held
	// through the handoff need no reseed: the input arbiter polls every frame,
	// so they never register as fresh presses.
	if s.browser != nil {
		s.browser.Invalidate()
	}
	ebiten.SetTPS(60)
}

func (s *Shell) toggleMenu() {
	if s.menu.IsOpen() {
		s.menu.Close()
		s.paused = false
		if s.session != nil {
			s.session.Resume()
		}
		return
	}
	title := "Settings"
	if s.session != nil {
		s.session.Pause()
		// The menu owns the paused state while it is open.
		s.paused = false
		title = s.session.Title()
	}
	s.menu.Open(s.session != nil, title)
}

// repeatDirs resolves how much auto-repeat the surface owning this frame's
// buttons gets, in the same priority order update() routes them: dialogs, the
// menu, then the browser. A session with no overlay consumes nothing — the core
// reads the published port masks instead.
func (s *Shell) repeatDirs() uint32 {
	switch {
	case s.dialog != nil:
		return 0
	case s.menu != nil && s.menu.IsOpen():
		return platform.UIRepeatDirs
	case s.session != nil:
		return 0
	case s.browser != nil:
		return s.browser.RepeatDirs()
	}
	return 0
}

// pollInput publishes the port masks for the core, dispatches this frame's
// shortcut chords and returns the pressed buttons for the owning surface. It
// runs every frame — including gameplay — so the tracker never loses sync.
func (s *Shell) pollInput() uint32 {
	if s.input == nil {
		return 0
	}
	// The emulation goroutine reads the published per-port snapshot instead of
	// the live node masks, which the evdev listeners update off-thread.
	s.input.Publish()
	s.pollGlobalHotkeys()

	raw := s.input.RawState()
	// The idle timers only run while the device sits untouched in the launcher:
	// any button restarts them, and a running game holds them off outright so a
	// game left on a title screen never sleeps or powers the device off under
	// the player.
	if raw != 0 || s.session != nil {
		s.power.TouchActivity()
	}
	pressed, _ := s.uiPoll.Poll(raw, s.repeatDirs())
	if s.suppressUI {
		// Drop this frame's buttons, including any edge still pending: the
		// surface that acted on the press may not be the one still open.
		s.suppressUI = false
		s.uiPoll.Presses(s.input.RawState())
		return 0
	}
	return pressed
}

func (s *Shell) pollGlobalHotkeys() {
	// While the key tester is open it owns the raw input state; drop pending
	// global shortcuts so B, MENU and the other system chords cannot act on
	// the launcher behind it.
	if s.menu != nil && s.menu.CapturesInput() {
		for {
			select {
			case <-s.input.Events():
			default:
				return
			}
		}
	}

	for {
		select {
		case ev := <-s.input.Events():
			switch ev {
			case platform.ShortcutMenu:
				s.toggleMenu()
			case platform.ShortcutToggleFPS:
				s.showFPS = !s.showFPS
			case platform.ShortcutVolumeUp, platform.ShortcutVolumeDown:
				if s.audio != nil {
					step := 5
					if ev == platform.ShortcutVolumeDown {
						step = -5
					}
					s.audio.AddVolume(step)
				}
			case platform.ShortcutBrightnessUp, platform.ShortcutBrightnessDown:
				s.power.AdjustBrightness(ev == platform.ShortcutBrightnessUp)
			case platform.ShortcutSaveState:
				if s.gameplayActive() {
					s.saveStateSlot()
				}
			case platform.ShortcutLoadState:
				if s.gameplayActive() {
					s.loadStateSlot()
				}
			case platform.ShortcutNextSaveSlot:
				if s.gameplayActive() {
					s.cycleSaveSlot(1)
				}
			case platform.ShortcutPrevSaveSlot:
				if s.gameplayActive() {
					s.cycleSaveSlot(-1)
				}
			case platform.ShortcutPause:
				if s.gameplayActive() {
					s.togglePause()
				}
			case platform.ShortcutScreenshot:
				if s.gameplayActive() {
					s.takeScreenshot()
				} else {
					// Launcher and menus are Ebiten screens; capture them after
					// Draw composites the frame. Suppress this frame's UI input
					// so the B in Menu+B does not also reach the open surface.
					s.suppressUI = true
					s.screenshotRequested = true
				}
			case platform.ShortcutSuspend:
				s.power.Suspend()
			}
		default:
			return
		}
	}
}

// notify shows an OSD notice; safe from domain goroutines, which must not touch UI state the frame loop reads.
func (s *Shell) notify(o platform.Notice) {
	s.dispatch.Post(func() { s.osd.Show(o) })
}

// withFrozenPlayback pauses session audio around fn, used by the power domain around hardware suspend so the DAC does not hold the codec awake.
func (s *Shell) withFrozenPlayback(fn func()) {
	if s.session != nil {
		s.session.PauseAudio()
	}
	fn()
	if s.session != nil {
		s.session.ResumeAudio()
	}
}

// bankStateForPowerOff banks the running game before a power-off and returns the OSD subtitle describing the outcome. It runs on the main goroutine.
func (s *Shell) bankStateForPowerOff() string {
	subtitle := "Powering off..."
	if s.session != nil {
		s.session.Pause()
		slot := library.NextEmptySlot(s.session.Slots(), s.session.ActiveStateSlot())
		err := s.pausedForTouch(func() error { return s.session.SaveStateSlot(slot) })
		if err != nil {
			subtitle = "Could not save state. Powering off..."
		} else {
			s.session.SetActiveStateSlot(slot)
			subtitle = fmt.Sprintf("State saved to slot %d. Powering off...", slot+1)
		}
	}
	return subtitle
}

// gameplayActive reports whether in-game shortcuts should act: a session is running and the menu is not covering it.
func (s *Shell) gameplayActive() bool {
	return s.session != nil && (s.menu == nil || !s.menu.IsOpen())
}

func (s *Shell) Update() error {
	// An init system stop or Ctrl-C ends the loop through Ebiten so the session
	// closes its core, player and extracted ROM instead of being killed.
	if s.stop != nil && s.stop.Err() != nil {
		return ebiten.Termination
	}

	// A requested power-off or restart wins over everything else, including the
	// low-battery countdown that raised it: main runs the shutdown splash.
	if s.PowerRequest() != PowerRequestNone {
		s.closeSession()
		return ebiten.Termination
	}

	// The power domain's low-battery countdown holds the frame, so nothing
	// overwrites its message or races the session save before the power-off
	// request fires.
	if s.power.ShuttingDown() {
		return nil
	}

	s.dispatch.Drain()

	if s.splash != nil {
		if s.splash.Update() {
			// Hold the finished logo until every service exists; the browser
			// and menu are not safe to draw before initServices publishes them.
			select {
			case <-s.ready:
			default:
				return nil
			}
			logger.Stage("splash.done")
			s.stopFramebufferSplash()
			s.splash.Close()
			s.splash = nil
		}
		return nil
	}

	pressed := s.pollInput()
	// SD work pauses while a game, splash or card dialog owns the slot.
	s.cards.SetPolling(s.session == nil && s.splash == nil && s.dialog == nil)
	if s.restartForDisplay {
		return ebiten.Termination
	}
	if s.dialog != nil {
		s.updateDialog(pressed)
		return nil
	}

	if s.menu != nil && s.menu.IsOpen() {
		switch s.menu.Update(pressed) {
		case SignalClose:
			if s.session != nil {
				s.session.Resume()
			}
		case SignalDiscSwapped:
			if s.session != nil {
				s.session.Resume()
			}
			s.osd.Show(platform.Notice{
				Icon:      platform.IconCheck,
				Title:     "Disc inserted",
				Subtitle:  fmt.Sprintf("Disc %d", s.menu.SwappedDisc()),
				Placement: platform.PlacementTopLeft,
			})
		case SignalQuitGame:
			s.closeSession()
		case SignalPoweroff:
			s.requestPowerOff()
		}
		return nil
	}

	if s.session != nil {
		err := s.session.Update()
		if errors.Is(err, ebiten.Termination) {
			s.closeSession()
			return nil
		}
		return err
	}

	if g := s.browser.Update(pressed); g != nil {
		s.launch(*g)
	}
	return nil
}

func (s *Shell) Draw(screen *ebiten.Image) {
	s.stopFramebufferSplash()
	s.draw(screen)
	if s.screenshotRequested {
		s.screenshotRequested = false
		s.captureSystemScreenshot(screen)
	}
}

func (s *Shell) draw(screen *ebiten.Image) {
	if !s.firstFrameLogged {
		logger.Stage("ebiten.first-draw")
		s.firstFrameLogged = true
	}

	if s.splash != nil {
		s.splash.Draw(screen)
		return
	}
	if !s.launcherFirstDrawLogged {
		logger.Stage("launcher.first-draw")
		s.launcherFirstDrawLogged = true
	}

	// Decide before drawing whether this frame is worth presenting. Ebiten
	// keeps the last presented frame when nothing is drawn, so an idle frame
	// writes nothing and the engine skips the buffer swap, the page flip and
	// the render-thread wake-up. A frame presents when an overlay is up or was
	// just dismissed (the frozen frame still shows it), when a chrome value
	// moved, or when a screenshot asked for the composited frame.
	// A running game presents every frame: its frames arrive on the core's own
	// clock and must be composited whatever the launcher chrome is doing.
	s.chrome = s.chromeStatus()
	if s.session != nil {
		s.frameWillPresent = true
	} else {
		menuOpen := s.menu != nil && s.menu.IsOpen()
		overlayActive := menuOpen || s.dialog != nil || s.showFPS || s.osd.Visible() ||
			(s.paused && !menuOpen)
		clearing := s.overlaysActive && !overlayActive
		s.overlaysActive = overlayActive
		s.frameWillPresent = overlayActive || clearing || s.chrome != s.chromeShown ||
			s.screenshotRequested
	}

	// A running game on a TV output draws itself at native resolution and
	// the launcher contributes only its overlay layers.
	if s.session != nil && s.video.HDMI() {
		s.session.Draw(screen)
		s.drawMenuSurface(screen)
		s.drawChromeSurface(screen, true)
		s.drawDialogSurface(screen)
		s.osd.Draw(screen)
		return
	}
	s.drawSurfaces(screen)
}

// updateDialog routes one input poll through the open dialog, plays the
// matching interface sound and runs its answer when it closes. pressed is
// edge-only: the arbiter gives dialog owners no auto-repeat.
func (s *Shell) updateDialog(pressed uint32) {
	d := s.dialog
	ev := d.Classify(pressed)
	if !playDialogEvent(s.sfx, ev) {
		return
	}
	s.dialog = nil
	if d.onAnswer != nil {
		d.onAnswer(d.Cursor(), ev)
	}
}

// chromeStatus reads the live status-bar inputs: Wi-Fi, Bluetooth, battery and
// clock at the top-right. Gameplay frames don't show launcher chrome.
func (s *Shell) chromeStatus() StatusBar {
	var bar StatusBar
	if s.wifi != nil {
		st := s.wifi.State()
		bar.WiFi = st.ConnectedSSID != ""
		if bar.WiFi {
			for _, n := range st.Networks {
				if n.Connected {
					bar.WiFiSignal = n.Signal
					break
				}
			}
		}
	}
	if s.bt != nil {
		for _, d := range s.bt.State().Devices {
			if d.Connected {
				bar.Bluetooth = true
				break
			}
		}
	}
	if s.power != nil {
		bat := s.power.Battery()
		bar.Battery = bat.Percent
		bar.Charging = bat.Charging
	}
	if s.settings != nil {
		if clock := s.settings.Snapshot().Clock; clock.ShowTime() {
			bar.Time = clockText(clock, time.Now())
		}
	}
	return bar
}

func (s *Shell) Layout(w, h int) (int, int) {
	if s.session != nil {
		return s.session.Layout(w, h)
	}
	if w <= 0 || h <= 0 {
		return platform.DefaultWidth, platform.DefaultHeight
	}
	return w, h
}

// flash shows a top-left confirmation toast; flashErr shows the failure
// variant with the error as its subtitle.
func (s *Shell) flash(title, subtitle string) {
	s.osd.Show(platform.Notice{Icon: platform.IconCheck, Title: title, Subtitle: subtitle, Placement: platform.PlacementTopLeft})
}

func (s *Shell) flashErr(title string, err error) {
	s.osd.Show(platform.Notice{Title: title, Subtitle: err.Error(), Placement: platform.PlacementTopLeft})
}

// --- In-game shortcuts ---

// pausedForTouch stops emulation around a call that touches core state
// (savestates must not race the emulation goroutine), then resumes unless the
// player had paused the game explicitly.
func (s *Shell) pausedForTouch(fn func() error) error {
	wasPaused := s.paused
	s.session.Pause()
	err := fn()
	if !wasPaused {
		s.session.Resume()
	}
	return err
}

// saveStateSlot serializes the running game into the active slot. Saving into
// an occupied slot asks for confirmation first, hosted by the pause menu.
func (s *Shell) saveStateSlot() {
	slot := s.session.ActiveStateSlot()
	if _, exists := s.session.Game().Save(slot); exists {
		if s.menu != nil {
			s.session.Pause()
			s.menu.Open(true, s.session.Title())
			s.menu.PromptOverwriteSave(slot)
			return
		}
	}
	if err := s.pausedForTouch(func() error { return s.session.SaveStateSlot(slot) }); err != nil {
		s.flashErr("Save failed", err)
		return
	}
	s.flash("State saved", fmt.Sprintf("Slot %d", slot+1))
}

// loadStateSlot restores the most recent savestate into the running game.
func (s *Shell) loadStateSlot() {
	slot := s.session.NewestStateSlot()
	if slot < 0 {
		s.osd.Show(platform.Notice{Title: "No save states", Placement: platform.PlacementTopLeft})
		return
	}
	// Loading discards everything since the state was written, so the shortcut
	// asks first; the menu hosts the prompt while the game stays paused.
	if s.menu != nil {
		s.session.Pause()
		s.menu.Open(true, s.session.Title())
		s.menu.PromptLoadState(slot)
		return
	}
	if err := s.pausedForTouch(func() error { return s.session.LoadState(slot) }); err != nil {
		s.flashErr("Load failed", err)
		return
	}
	s.flash("State loaded", fmt.Sprintf("Slot %d", slot+1))
}

// cycleSaveSlot moves the shortcut save target by dir and shows the new slot.
func (s *Shell) cycleSaveSlot(dir int) {
	// Walk the used slots plus the next free one; with no states yet that is
	// just slot 0.
	count := len(s.session.Slots()) + 1
	slot := (s.session.ActiveStateSlot() + dir + count) % count
	s.session.SetActiveStateSlot(slot)
	s.osd.Show(platform.Notice{
		Title:     "Save slot",
		Subtitle:  fmt.Sprintf("Slot %d", slot+1),
		Placement: platform.PlacementBottomCenter,
	})
}

// togglePause freezes or resumes emulation without opening the menu.
func (s *Shell) togglePause() {
	s.paused = !s.paused
	if s.paused {
		s.session.Pause()
		s.osd.Show(platform.Notice{Title: "Paused", Placement: platform.PlacementBottomCenter})
		return
	}
	s.session.Resume()
	s.osd.Show(platform.Notice{Title: "Resumed", Placement: platform.PlacementBottomCenter})
}

// --- Screenshots ---

// takeScreenshot stores a running game's frame. Menus and the launcher use the
// system path because their content lives in the Ebiten screen, not the core
// frame queue.
func (s *Shell) takeScreenshot() {
	path, err := s.session.Screenshot()
	if err != nil {
		s.flashErr("Screenshot failed", err)
		return
	}
	s.flash("Screenshot saved", filepath.Base(filepath.Dir(path))+"/"+filepath.Base(path))
}

// captureSystemScreenshot runs in Draw, after every overlay has been
// composited. The toast is shown only once the pixels are safely on disk.
func (s *Shell) captureSystemScreenshot(screen *ebiten.Image) {
	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()
	if w <= 0 || h <= 0 {
		return
	}
	pixels := make([]byte, w*h*4)
	screen.ReadPixels(pixels)
	path, err := game.NextScreenshotPath(game.ScreenshotRoot(settings.AppRoot()))
	if err == nil {
		err = game.WriteScreenshotPNG(path, game.Frame{Width: w, Height: h, RGBA: pixels})
	}
	if err != nil {
		s.flashErr("Screenshot failed", err)
		return
	}
	s.flash("Screenshot saved", filepath.Base(path))
}

// --- platform.Card dialogs ---
//
// The cards domain reports data-card transitions through onChange; the shell
// answers them with the format and settings-replica dialogs below. Each modal
// is a Dialog, drawn through the one render path in ui.go.

// raiseFormatPrompt offers to prepare an unusable card. Formatting erases the
// card, so it always takes an explicit yes.
func (s *Shell) raiseFormatPrompt() {
	s.cardPrompted = true
	s.dialog = NewDialog("TF2 is not FAT32",
		"Format it as a Minime TF2 card?\nEverything on it will be erased.",
		"Format", "Cancel")
	s.dialog.onAnswer = func(choice int, ev DialogEvent) {
		if choice != 0 {
			return
		}
		if err := s.cards.FormatPending(); err != nil {
			s.browser.SetStatus("Format failed: " + err.Error())
			return
		}
		s.browser.SetRoots(s.cards.RomDirs())
		if err := s.replica.Rebuild(); err != nil {
			s.browser.SetStatus("Settings: " + err.Error())
		}
		s.browser.SetStatus("TF2 ready")
	}
}

// promptSettingsSync asks whether to adopt the data card's settings. It blocks
// until the user has answered, so it runs on the replica's sync goroutine.
func (s *Shell) promptSettingsSync(d settings.SyncDecision) bool {
	answer := make(chan int, 1)
	s.dispatch.Post(func() {
		s.cardPrompted = true
		dlg := NewDialog(d.Title, d.Body, "Apply TF2's", "Keep TF1's")
		dlg.onAnswer = func(choice int, ev DialogEvent) { answer <- choice }
		s.dialog = dlg
	})
	return <-answer == 0
}

// confirmSettingsAdoption offers a reboot after the TF2 card's settings were
// applied: they only take effect on a fresh boot, and the store reloads the
// adopted file so a pre-reboot save cannot write the stale copy back.
func (s *Shell) confirmSettingsAdoption() {
	_ = s.settings.Reload()
	s.dialog = NewDialog("Settings applied", "Reboot the device to take effect?", "Reboot", "Later")
	s.dialog.onAnswer = func(choice int, ev DialogEvent) {
		if choice == 0 {
			s.requestRestart()
		}
	}
}
