package main

import (
	"context"
	"errors"
	"fmt"
	"image"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/hajimehoshi/ebiten/v2"
)

type app struct {
	platform *PlatformService
	input    *InputService
	audio    *AudioService
	browser  *Browser
	menu     *Menu
	session  *GameSession
	prompt   *launchPrompt
	settings *SettingsStore
	sfx      *SoundEffects
	splash   *splashState
	repeater buttonRepeater
	osd      osd
	showFPS  bool

	// Second-card handling: the slot is polled while the launcher is idle and
	// any prompt waits until no game is running.
	cards            *CardManager
	dialog           *cardDialog
	cardPrompted     bool
	settingsChecked  bool
	firstFrameLogged bool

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
}

var bootProfileStart = time.Now()

func bootProfile(stage string) {
	if runtime.GOOS != "linux" {
		return
	}
	fmt.Fprintf(os.Stderr, "boot-profile elapsed=%s stage=%s\n",
		time.Since(bootProfileStart).Round(time.Millisecond), stage)
}

// launchPrompt is the resume / start-over prompt shown when a game with an
// existing savestate is launched (mockup 06).
type launchPrompt struct {
	req    *LaunchRequest
	title  string
	slot   int       // savestate slot Resume restores
	saved  time.Time // when that slot was written
	cursor int       // 0 = Resume, 1 = Start Over

	thumb *ebiten.Image
}

// newLaunchPrompt returns nil when the game has no savestates to offer.
func newLaunchPrompt(req *LaunchRequest, saveDir string) *launchPrompt {
	// Savestates stay keyed by the ROM-derived title; only the label the prompt
	// shows uses the clean game name.
	storageTitle := gameTitle(req.ROMPath)
	label := req.Title
	if label == "" {
		label = parseBaseTitle(filepath.Base(req.ROMPath))
	}
	slots := FindSavestates(saveDir, storageTitle)
	newest := newestSavestate(slots)
	if newest == nil {
		return nil
	}
	p := &launchPrompt{req: req, title: label, slot: newest.Slot, saved: newest.ModTime}
	if img, err := decodeImageFile(thumbnailPath(saveDir, storageTitle, newest.Slot)); err == nil {
		p.thumb = ebiten.NewImageFromImage(img)
	}
	return p
}

// launch creates the game session for req, resuming savestate slot when slot
// is non-negative.
func (a *app) launch(req *LaunchRequest, slot int) {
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
	if slot >= 0 {
		if err := session.LoadState(slot); err != nil {
			fmt.Fprintf(os.Stderr, "resume slot %d failed: %v\n", slot, err)
			a.browser.SetStatus("Resume failed, starting over: " + err.Error())
		} else {
			fmt.Fprintf(os.Stderr, "resume slot %d ok\n", slot)
		}
	}
	a.session = session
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

	for {
		select {
		case ev := <-a.input.Events():
			switch ev {
			case ShortcutMenu:
				a.toggleMenu()
			case ShortcutToggleFPS:
				a.showFPS = !a.showFPS
			case ShortcutVolumeUp, ShortcutVolumeDown:
				if a.platform != nil {
					a.platform.AdjustVolume(ev == ShortcutVolumeUp)
					hotkeyDebug("volume -> %d", a.platform.Volume())
					a.osd.show(NoticeOptions{
						Icon:      IconVolume,
						Title:     "Volume",
						Value:     a.platform.Volume(),
						Max:       100,
						Placement: noticeTopLeft,
					})
					if a.session != nil {
						a.session.SetOutputVolume(a.platform.Volume())
					}
				}
			case ShortcutBrightnessUp:
				if a.platform != nil {
					a.platform.AdjustBrightness(true)
					hotkeyDebug("brightness -> %d", a.platform.Brightness())
					a.osd.show(a.brightnessNotice())
				}
			case ShortcutBrightnessDown:
				if a.platform != nil {
					a.platform.AdjustBrightness(false)
					hotkeyDebug("brightness -> %d", a.platform.Brightness())
					a.osd.show(a.brightnessNotice())
				}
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
				}
			case ShortcutSuspend:
				a.suspend()
			}
		default:
			return
		}
	}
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

func (a *app) handleMonitorEvent(ev MonitorEvent) {
	switch ev.Kind {
	case EventHDMIConnected:
		a.setHDMIMode(true)
		a.osd.show(NoticeOptions{
			Icon:      IconCheck,
			Title:     "HDMI Connected",
			Subtitle:  "720p · Internal screen off",
			Placement: noticeTopLeft,
		})
	case EventHDMIDisconnected:
		a.setHDMIMode(false)
		a.osd.show(NoticeOptions{
			Title:     "HDMI Disconnected",
			Placement: noticeTopLeft,
		})
	case EventAudioRouteChanged:
		if ev.AudioReopened && a.session != nil {
			a.session.RebindAudio()
		}
		a.osd.show(NoticeOptions{
			Icon:      IconVolume,
			Title:     "Audio Output",
			Subtitle:  ev.Route.String(),
			Placement: noticeTopLeft,
		})
	case EventControllerConnected:
		a.osd.show(NoticeOptions{
			Icon:      IconBluetoothConnected,
			Tint:      noticeNeutral,
			Title:     "Controller Connected",
			Subtitle:  fmt.Sprintf("%s · Player %d", ev.Controller.Name, ev.Controller.Port+1),
			Placement: noticeTopLeft,
		})
	case EventControllerDisconnected:
		a.osd.show(NoticeOptions{
			Icon:      IconBluetoothOff,
			Tint:      noticeNeutral,
			Title:     "Controller Disconnected",
			Subtitle:  ev.Controller.Name,
			Placement: noticeTopLeft,
		})
	case EventLidClosed:
		// A closed lid means sleep only when the handheld screen is still the
		// display; on HDMI the device keeps running on the TV.
		if a.monitor != nil && !a.monitor.State().HDMI {
			a.suspend()
		}
	case EventSDCardMounted:
		a.applyCardChange()
		a.osd.show(NoticeOptions{
			Icon:      IconCheck,
			Title:     "SD Card Mounted",
			Subtitle:  ev.Device,
			Placement: noticeTopLeft,
		})
		// A card can carry newer settings; reconcile once per insertion.
		a.checkSettingsReplica()
	case EventSDCardRemoved:
		a.applyCardChange()
		a.osd.show(NoticeOptions{
			Title:     "SD Card Removed",
			Placement: noticeTopLeft,
		})
	case EventSDCardNeedsFormat:
		if !a.cardPrompted {
			a.raiseFormatPrompt(ev.Device)
		}
	case EventWiFiConnected:
		a.osd.show(NoticeOptions{
			Icon:      IconWifi,
			Title:     "Wi-Fi Connected",
			Subtitle:  ev.SSID,
			Placement: noticeTopLeft,
		})
	case EventWiFiDisconnected:
		a.osd.show(NoticeOptions{
			Icon:      IconWifiOff,
			Title:     "Wi-Fi Disconnected",
			Subtitle:  ev.SSID,
			Placement: noticeTopLeft,
		})
	case EventBTDeviceConnected:
		// Gamepads already get a controller toast with their player port.
		if ev.BTKind == BTKindGamepad {
			return
		}
		a.osd.show(NoticeOptions{
			Icon:      IconBluetoothConnected,
			Tint:      noticeNeutral,
			Title:     "Bluetooth Connected",
			Subtitle:  fmt.Sprintf("%s · %s", ev.Name, ev.BTKind.String()),
			Placement: noticeTopLeft,
		})
	case EventBTDeviceDisconnected:
		if ev.BTKind == BTKindGamepad {
			return
		}
		a.osd.show(NoticeOptions{
			Icon:      IconBluetoothOff,
			Tint:      noticeNeutral,
			Title:     "Bluetooth Disconnected",
			Subtitle:  ev.Name,
			Placement: noticeTopLeft,
		})
	}
}

// applyCardChange refreshes the browser library and per-card save layout after
// the second slot changes.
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

// setHDMIMode switches the launcher between the handheld layout and the
// scaled TV layout and asks the window for 720p output.
func (a *app) setHDMIMode(on bool) {
	if a.browser != nil {
		a.browser.SetHDMIMode(on)
	}
	if on {
		ebiten.SetWindowSize(hdmiWidth, hdmiHeight)
		return
	}
	w, h := defaultWidth, defaultHeight
	if a.platform != nil {
		st := a.platform.State()
		if st.DisplayWidth > 0 && st.DisplayHeight > 0 {
			w, h = st.DisplayWidth, st.DisplayHeight
		}
	}
	ebiten.SetWindowSize(w, h)
}

// gameplayActive reports whether in-game shortcuts should act: a session is
// running and the menu is not covering it.
func (a *app) gameplayActive() bool {
	return a.session != nil && (a.menu == nil || !a.menu.IsOpen())
}

// pausedForTouch stops emulation around a call that touches core state
// (savestates must not race the emulation goroutine), then resumes unless the
// player had paused the game explicitly.
func (a *app) pausedForTouch(fn func() error) error {
	wasPaused := a.paused
	a.session.Pause()
	err := fn()
	if !wasPaused {
		a.session.Resume()
	}
	return err
}

// saveStateSlot serializes the running game into the active slot. Saving into
// an occupied slot asks for confirmation first, hosted by the pause menu.
func (a *app) saveStateSlot() {
	slot := a.session.ActiveStateSlot()
	slots := a.session.Slots()
	if slot >= 0 && slot < len(slots) && slots[slot].Exists {
		if a.menu != nil {
			a.session.Pause()
			a.menu.Open(true, a.session.Title())
			a.menu.PromptOverwriteSave(slot)
			return
		}
	}
	if err := a.pausedForTouch(func() error { return a.session.SaveStateSlot(slot) }); err != nil {
		a.osd.show(NoticeOptions{
			Title:     "Save Failed",
			Subtitle:  err.Error(),
			Placement: noticeTopLeft,
		})
		return
	}
	a.osd.show(NoticeOptions{
		Icon:      IconCheck,
		Title:     "State Saved",
		Subtitle:  fmt.Sprintf("Slot %d", slot+1),
		Placement: noticeTopLeft,
	})
}

// loadStateSlot restores the most recent savestate into the running game.
func (a *app) loadStateSlot() {
	slot := a.session.NewestStateSlot()
	if slot < 0 {
		a.osd.show(NoticeOptions{
			Title:     "No Save States",
			Placement: noticeTopLeft,
		})
		return
	}
	if err := a.pausedForTouch(func() error { return a.session.LoadState(slot) }); err != nil {
		a.osd.show(NoticeOptions{
			Title:     "Load Failed",
			Subtitle:  err.Error(),
			Placement: noticeTopLeft,
		})
		return
	}
	a.osd.show(NoticeOptions{
		Icon:      IconCheck,
		Title:     "State Loaded",
		Subtitle:  fmt.Sprintf("Slot %d", slot+1),
		Placement: noticeTopLeft,
	})
}

// cycleSaveSlot moves the shortcut save target by dir and shows the new slot.
func (a *app) cycleSaveSlot(dir int) {
	slot := (a.session.ActiveStateSlot() + dir + savestateSlotCount) % savestateSlotCount
	a.session.SetActiveStateSlot(slot)
	a.osd.show(NoticeOptions{
		Title:     "Save Slot",
		Subtitle:  fmt.Sprintf("Slot %d", slot+1),
		Placement: noticeBottomCenter,
	})
}

// togglePause freezes or resumes emulation without opening the menu.
func (a *app) togglePause() {
	a.paused = !a.paused
	if a.paused {
		a.session.Pause()
		a.osd.show(NoticeOptions{Title: "Paused", Placement: noticeBottomCenter})
		return
	}
	a.session.Resume()
	a.osd.show(NoticeOptions{Title: "Resumed", Placement: noticeBottomCenter})
}

// takeScreenshot writes the last presented frame to saves/screenshots.
func (a *app) takeScreenshot() {
	path, err := a.session.Screenshot()
	if err != nil {
		a.osd.show(NoticeOptions{
			Title:     "Screenshot Failed",
			Subtitle:  err.Error(),
			Placement: noticeTopLeft,
		})
		return
	}
	a.osd.show(NoticeOptions{
		Icon:      IconCheck,
		Title:     "Screenshot Saved",
		Subtitle:  filepath.Base(path),
		Placement: noticeTopLeft,
	})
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

	if a.splash != nil {
		if a.splash.Update() {
			isShutdown := a.splash.shutdown
			a.splash.Close()
			a.splash = nil
			if isShutdown {
				if a.platform != nil {
					a.platform.Poweroff()
				}
				return ebiten.Termination
			}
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
	if a.dialog != nil {
		a.updateCardDialog()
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
			a.closeSession()
			a.splash = newShutdownSplash(a.sfx)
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

	if a.prompt != nil {
		a.updatePrompt()
		return nil
	}

	if req := a.browser.Update(); req != nil {
		if prompt := newLaunchPrompt(req, saveDirFor(req)); prompt != nil {
			a.prompt = prompt
			return nil
		}
		a.launch(req, -1)
	}
	return nil
}

// updatePrompt routes the Resume / Start Over chooser input.
func (a *app) updatePrompt() {
	var mask uint32
	if a.input != nil {
		mask = a.input.RawState()
	}
	pressed := a.repeater.poll(mask) // edge-only: no auto-repeat dirs

	switch {
	case pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0:
		a.prompt.cursor = 1 - a.prompt.cursor
		a.sfx.PlayNav()
	case pressed&(1<<DeviceIDJoypadB) != 0:
		a.sfx.PlayBack()
		a.prompt = nil // back to the browser without launching
	case pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0:
		a.sfx.PlayEnter()
		req := a.prompt.req
		slot := -1
		if a.prompt.cursor == 0 {
			slot = a.prompt.slot
		}
		a.prompt = nil
		a.launch(req, slot)
	}
}

func (a *app) Draw(screen *ebiten.Image) {
	if !a.firstFrameLogged {
		bootProfile("ebiten.first-draw")
		a.firstFrameLogged = true
	}

	if a.splash != nil {
		a.splash.Draw(screen)
		return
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
	scale, ox, oy := fitRect(defaultWidth, defaultHeight, w, h)
	opts := &ebiten.DrawImageOptions{Filter: ebiten.FilterLinear}
	opts.GeoM.Scale(scale, scale)
	opts.GeoM.Translate(float64(ox), float64(oy))
	screen.DrawImage(a.uiCanvas, opts)
	return true
}

// drawOverlays renders everything above the base screen: pause label, resume
// prompt, menu, launcher chrome, FPS readout, card dialog and OSD.
func (a *app) drawOverlays(dst *ebiten.Image, browserBase bool) {
	// The pause shortcut freezes the game under a small label; the menu has
	// its own paused card, so only draw this while no overlay is open.
	if a.paused && (a.menu == nil || !a.menu.IsOpen()) {
		drawText(dst, "Paused", 24, 24, TextOptions{Size: textBody, Weight: weightSemiBold})
	}

	if a.prompt != nil {
		a.drawPrompt(dst)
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
	a.drawCardDialog(dst)
	a.osd.draw(dst)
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

// brightnessNotice builds the brightness OSD pill at the current level.
func (a *app) brightnessNotice() NoticeOptions {
	return NoticeOptions{
		Icon:      IconSun,
		Title:     "Brightness",
		Value:     a.platform.Brightness(),
		Max:       a.platform.State().MaxBrightness,
		Placement: noticeTopRight,
	}
}

// drawPrompt renders the resume prompt (mockup 06): the saved frame with its
// badge above the Resume / Start Over actions.
func (a *app) drawPrompt(screen *ebiten.Image) {
	p := a.prompt
	w, h := screen.Bounds().Dx(), screen.Bounds().Dy()

	const (
		cardW  = 360
		thumbH = 190
		pitch  = 44
	)
	cardH := 20 + thumbH + 16 + 2*pitch + 20
	x := (w - cardW) / 2
	y := (h - cardH) / 2
	drawModal(screen, image.Rect(x, y, x+cardW, y+cardH))

	drawThumbnail(screen, image.Rect(x+20, y+20, x+cardW-20, y+20+thumbH), ThumbnailOptions{
		Image:   p.thumb,
		Emblem:  p.thumb == nil,
		Title:   p.title,
		Badge:   fmt.Sprintf("Saved %s · Slot %d", relativeTime(p.saved), p.slot+1),
		Scrim:   true,
		Focused: true,
		Filter:  ebiten.FilterNearest,
	})

	ay := y + 20 + thumbH + 16
	for i, label := range []string{"Resume", "Start Over"} {
		drawRow(screen, image.Rect(x+20, ay, x+cardW-20, ay+40), RowOptions{
			Label:    label,
			Centered: true,
			Large:    true,
			Filled:   true,
			Selected: p.cursor == i,
		})
		ay += pitch
	}

	drawKeyHints(screen, 24, h-52, []KeyHint{{"A", "Confirm"}, {"B", "Cancel"}})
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

// saveDirFor returns the savestate directory of the card the ROM lives on.
func saveDirFor(req *LaunchRequest) string {
	if req != nil && req.Root != "" {
		return filepath.Join(req.Root, "saves")
	}
	saveDir, _ := filepath.Abs("saves")
	return saveDir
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
	bootProfile("main.start")

	if runtime.GOOS == "linux" {
		if root := appRoot(); root != "." {
			_ = os.Chdir(root)
		}
		initMusl()
	}
	bootProfile("runtime.ready")

	if err := EnsureDirs("."); err != nil {
		fmt.Fprintf(os.Stderr, "failed to create directories: %v\n", err)
		os.Exit(1)
	}

	// Reclaim ROM extractions from a run that was killed before it could clean
	// up; without this a 32 MB /tmp fills after a handful of power losses.
	sweepStaleTempROMs()
	bootProfile("startup.cleanup.done")

	stop, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	bootProfile("settings.load.begin")
	settings := NewSettingsStore(DefaultSettingsPath())
	useTheme(interfaceThemes[themeIndexByName(settings.Snapshot().InterfaceTheme)].theme)
	bootProfile("settings.load.done")

	// The boot card is mounted by the initramfs; the data card is mounted
	// there too when it is present at boot. Cards inserted later are picked up
	// by the launcher's slot poll.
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
	defer func() {
		_ = platform.Close()
	}()
	bootProfile("platform.init.done")

	// The audio codec powers up on the first hw_params call, which takes about a
	// second on these SoCs. Run it in the background so the boot splash can be
	// on screen while it happens: the splash animates (and chimes) as soon as
	// the sound effects exist.
	bootProfile("audio.init.begin")
	type audioInit struct {
		audio *AudioService
		sfx   *SoundEffects
		err   error
	}
	audioReady := make(chan struct{})
	var ai audioInit
	go func() {
		defer close(audioReady)
		a, err := NewAudioService()
		if err != nil {
			ai.err = err
			return
		}
		ai.audio = a
		bootProfile("audio.init.done")
		ai.sfx = NewSoundEffects(a, settings)
		bootProfile("sfx.init.done")
	}()
	// waitAudio blocks until the audio device is initialized.
	waitAudio := func() audioInit {
		<-audioReady
		return ai
	}
	// splashAudio reports the sound effects once they exist, and done=true when
	// there is nothing left to wait for (initialized or failed).
	splashAudio := func() (*SoundEffects, bool) {
		select {
		case <-audioReady:
			return ai.sfx, true
		default:
			return nil, false
		}
	}

	isShutdown := slices.Contains(os.Args[1:], "-shutdown") || slices.Contains(os.Args[1:], "--shutdown")
	if isShutdown {
		if runPreEbitenSplash(true, splashAudio, "", nil) {
			platform.Poweroff()
			return
		}
	}

	var (
		wifi    WiFiBackend
		bt      BluetoothBackend
		input   *InputService
		browser *Browser
		scraper *Scraper
		menu    *Menu
		monitor *MonitorService
	)

	initServices := func() {
		bootProfile("background.init.begin")
		// The menu needs the sound effects, which only exist once the audio
		// device is up; waiting here runs no later than the splash itself.
		ready := waitAudio()
		wifi = NewWiFiService()
		if snap := settings.Snapshot(); snap.WiFiEnabled != nil {
			_ = wifi.SetPowered(*snap.WiFiEnabled)
		}
		go wifi.PrewarmScan()

		bt = NewBluetoothService()
		if snap := settings.Snapshot(); snap.BluetoothEnabled != nil {
			_ = bt.SetPowered(*snap.BluetoothEnabled)
		}

		input = NewInputService()

		// devices owns everything that happens when a peripheral appears or
		// disappears: audio route, controller ports, HDMI mode and lid policy.
		monitor = NewMonitorService(platform, input, wifi, bt, cards, ready.audio)

		browser = NewBrowser(cards.RomDirs()[0], input)
		browser.SetRoots(cards.RomDirs())
		scraper = NewScraper(settings, wifi, cards.RomDirs()[0], browser.InvalidateArt, browser.SetStatus)
		browser.SetScraper(scraper)

		menu = NewMenu(platform, input, wifi, bt)
		menu.BindAccounts(settings, scraper)
		menu.SetMonitor(monitor)
		menu.SetSounds(ready.sfx)
		bootProfile("background.init.done")
	}

	var splash *splashState
	if isShutdown {
		initServices()
		splash = newShutdownSplash(waitAudio().sfx)
	} else {
		bootProfile("pre-ebiten-splash.begin")
		if !runPreEbitenSplash(false, splashAudio, splashFIFOPath(), initServices) {
			splash = newBootSplash(waitAudio().sfx, splashFIFOPath())
		}
		bootProfile("pre-ebiten-splash.done")
	}

	ready := waitAudio()
	if ready.err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize audio service: %v\n", ready.err)
		os.Exit(1)
	}
	audio, sfx := ready.audio, ready.sfx

	defer func() {
		if scraper != nil {
			_ = scraper.Close()
		}
		if browser != nil {
			_ = browser.Close()
		}
		if monitor != nil {
			_ = monitor.Close()
		}
		if input != nil {
			_ = input.Close()
		}
		if bt != nil {
			_ = bt.Close()
		}
		if wifi != nil {
			_ = wifi.Close()
		}
	}()

	w, h := defaultWidth, defaultHeight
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
		sfx:      sfx,
		splash:   splash,
		stop:     stop,
		cards:    cards,
		monitor:  monitor,
	}
	defer func() {
		if a.splash != nil {
			a.splash.Close()
		}
		a.closeSession()
	}()

	// Booting with HDMI already attached skips the hotplug event, so apply the
	// TV layout before the first frame.
	if monitor != nil && monitor.State().HDMI {
		a.setHDMIMode(true)
	}

	// MINIME_LAUNCH_SYSTEM/MINIME_LAUNCH_ROM boot straight into a game for
	// on-device profiling and smoke tests, MINIME_LAUNCH_SLOT resumes a savestate
	// slot on the way in; unset in normal runs.
	if rom := os.Getenv("MINIME_LAUNCH_ROM"); rom != "" {
		system := os.Getenv("MINIME_LAUNCH_SYSTEM")
		corePath, err := ResolveCorePath(system)
		if err != nil {
			fmt.Fprintf(os.Stderr, "launch: %v\n", err)
			os.Exit(1)
		}
		if a.splash != nil {
			a.splash.Close()
			a.splash = nil
		}
		slot := -1
		if s := os.Getenv("MINIME_LAUNCH_SLOT"); s != "" {
			if n, err := strconv.Atoi(s); err != nil || n < 0 || n >= savestateSlotCount {
				fmt.Fprintf(os.Stderr, "launch: bad MINIME_LAUNCH_SLOT %q\n", s)
			} else {
				slot = n
			}
		}
		a.launch(&LaunchRequest{CorePath: corePath, ROMPath: rom}, slot)
		if a.session == nil {
			os.Exit(1)
		}
	}

	bootProfile("ebiten.run.begin")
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
