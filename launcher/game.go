package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/oto/v3"
	"github.com/hajimehoshi/ebiten/v2"
)

// SessionConfig provides the dependencies needed to execute an emulation session.
// Title is the clean display name for the menu; empty falls back to a cleaned
// ROM filename.
type SessionConfig struct {
	CorePath  string
	ROMPath   string
	Title     string
	System    string // system folder, used to pick bezel artwork
	SystemDir string
	SaveDir   string
	RomsDir   string // card's roms/ folder; game-scoped settings live in its library
	Video     *Video
	Input     *InputService
	Audio     *Audio
	Settings  *SettingsStore
}

// GameSession coordinates execution of an active Libretro core and ROM.
type GameSession struct {
	title        string // storage key for savestates and screenshots
	displayTitle string // clean name shown in the menu
	core         *Core
	video        *Video
	input        *InputService
	renderer     FrameRenderer
	effects      *Effects
	frame        *FrameController

	audio       *Audio
	audioBuf    *AudioBuffer
	audioPlayer *oto.Player
	videoConv   VideoConverter
	prof        *frameProfiler

	fps       float64
	emuFrames atomic.Int64 // retro_run frames since the last FPS sample
	emuFPS    float64      // smoothed emulation rate for the FPS overlay
	fpsSample time.Time    // last emuFPS sample; app goroutine only
	saveDir   string
	tempDir   string
	system    string // roms/ folder name
	gameTitle string // clean title, the identity that joins all versions
	romsDir   string

	// The core runs on its own goroutine and hands finished frames to the app
	// loop through frames; aspect is published for the presenter because the
	// core's environment callbacks set it from the emulation goroutine.
	frames      *frameQueue
	aspect      atomic.Uint64
	latestFrame Frame
	frameMu     sync.Mutex

	coreStop chan struct{}
	coreDone chan struct{}
	running  bool

	// hw is the EGL/GLES context a hardware-rendering core negotiated through
	// SET_HW_RENDER. It is nil for software cores. hwFrames counts presented
	// readbacks for the one-time first-frame log.
	hw       *hwGL
	hwFrames int

	// inputStates are latched once per core frame by the core's input poll so
	// button queries are a shift instead of a device scan. Index is the
	// libretro player port (built-in pad 0, external pads 1-3).
	inputStates [4]uint16

	// Core options. coreOptions holds current values and is the single source
	// of truth served to the core; optionDefs/optionHidden mirror the
	// definitions the core declared at load. All three live only on the Ebiten
	// goroutine: env callbacks fire inside NewGameSession/core.Run, which is
	// never interleaved with menu access.
	coreOptions    map[string]string
	optionDefs     []CoreOption
	optionHidden   map[string]bool
	optionsChanged bool
	coreName       string
	settings       *SettingsStore
	// persistedOptions is the saved override snapshot for this core, captured
	// before the core declares its options so load-time reads see user values.
	persistedOptions map[string]string
}

func (s *GameSession) applyGeometry(geom GameGeometry) {
	if geom.AspectRatio > 0 {
		s.aspect.Store(math.Float64bits(geom.AspectRatio))
	} else if geom.BaseWidth > 0 && geom.BaseHeight > 0 {
		s.aspect.Store(math.Float64bits(float64(geom.BaseWidth) / float64(geom.BaseHeight)))
	}
	w, h := geom.MaxWidth, geom.MaxHeight
	if w <= 0 {
		w = geom.BaseWidth
	}
	if h <= 0 {
		h = geom.BaseHeight
	}
	if s.hw != nil {
		s.hw.geometry(w, h)
	}
}

// aspectRatio is the geometry the core most recently published.
func (s *GameSession) aspectRatio() float64 {
	return math.Float64frombits(s.aspect.Load())
}

// snapshot returns the frame the core converted most recently.
func (s *GameSession) snapshot() Frame {
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	return s.latestFrame
}

// NewGameSession loads the core and ROM, binding all subsystems for execution.
func NewGameSession(cfg SessionConfig) (*GameSession, error) {
	// A HW core's EGL context is current on an OS thread, and Go goroutines
	// migrate between threads: without pinning, retro_load_game could bind the
	// context on one thread while release() below runs on another, leaving it
	// stranded (the emulation thread then sees EGL_BAD_ACCESS and renders
	// nothing). Pin this goroutine for the whole load.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	core, err := Load(cfg.CorePath)
	if err != nil {
		return nil, fmt.Errorf("load core %s: %w", cfg.CorePath, err)
	}

	sysInfo := core.GetSystemInfo()

	var (
		romData   []byte
		entryPath string
		tempDir   string
	)
	// fail releases the core and any extracted ROM on every load error path.
	initCalled := false
	fail := func(err error) (*GameSession, error) {
		if initCalled {
			core.Deinit()
		} else {
			core.UnloadHandle()
		}
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, err
	}

	switch {
	case !sysInfo.BlockExtract && strings.EqualFold(filepath.Ext(cfg.ROMPath), ".zip"):
		entryPath, tempDir, err = extractZipToTemp(cfg.ROMPath)
		if err != nil {
			return fail(fmt.Errorf("extract ROM %s: %w", cfg.ROMPath, err))
		}
		if !sysInfo.NeedFullpath {
			romData, err = os.ReadFile(entryPath)
			if err != nil {
				return fail(fmt.Errorf("read extracted ROM %s: %w", entryPath, err))
			}
		}
	case sysInfo.NeedFullpath:
		entryPath, err = filepath.Abs(cfg.ROMPath)
		if err != nil {
			return fail(fmt.Errorf("resolve ROM path %s: %w", cfg.ROMPath, err))
		}
	default:
		romData, entryPath, err = loadROMFile(cfg.ROMPath)
		if err != nil {
			return fail(fmt.Errorf("read ROM %s: %w", cfg.ROMPath, err))
		}
	}

	title := gameTitle(cfg.ROMPath)
	displayTitle := cfg.Title
	if displayTitle == "" {
		displayTitle = parseBaseTitle(filepath.Base(cfg.ROMPath))
	}
	coreID := coreName(cfg.CorePath)
	s := &GameSession{
		title:            title,
		displayTitle:     displayTitle,
		core:             core,
		video:            cfg.Video,
		input:            cfg.Input,
		audio:            cfg.Audio,
		audioBuf:         NewAudioBuffer(),
		saveDir:          cfg.SaveDir,
		tempDir:          tempDir,
		system:           cfg.System,
		gameTitle:        displayTitle,
		romsDir:          cfg.RomsDir,
		coreName:         coreID,
		settings:         cfg.Settings,
		coreOptions:      make(map[string]string),
		persistedOptions: persistedCoreOptions(cfg.Settings, cfg.RomsDir, cfg.System, displayTitle, coreID),
		prof:             newFrameProfiler(),
		frames:           newFrameQueue(),
	}

	pixelFormat := PixelFormat0RGB1555

	core.SetEnvironment(func(cmd uint32, data unsafe.Pointer) (ret bool) {
		// Cores issue environment calls from inside retro_run; their cost would
		// otherwise be charged to emulation. Recorded so the emu figure is the
		// core's own work.
		start := s.prof.now()
		defer func() { s.prof.record(&s.prof.env, start) }()
		if data == nil {
			return false
		}
		switch cmd {
		case EnvironmentSetPixelFormat:
			format := GetPixelFormat(data)
			if format <= PixelFormatRGB565 {
				pixelFormat = format
				return true
			}
		case EnvironmentGetCanDupe:
			SetBool(data, true)
			return true
		case EnvironmentGetSystemDirectory:
			SetString(data, cfg.SystemDir)
			return true
		case EnvironmentGetSaveDirectory:
			SetString(data, cfg.SaveDir)
			return true
		case EnvironmentSetVariables:
			for _, v := range GetVariables(data) {
				s.coreOptions[v.Key()] = s.optionValue(v.Key(), v.DefaultValue())
				s.optionDefs = append(s.optionDefs, coreOptionFromVariable(&v))
			}
			return true
		case EnvironmentSetCoreOptions, EnvironmentSetCoreOptionsIntl:
			// Intl data is a {us, local} header, not a definition array, so each
			// command must be parsed with its own layout.
			var defs []CoreOptionDefinition
			if cmd == EnvironmentSetCoreOptionsIntl {
				defs = GetCoreOptionsIntl(data)
			} else {
				defs = GetCoreOptionDefinitions(data)
			}
			for _, d := range defs {
				s.coreOptions[d.Key()] = s.optionValue(d.Key(), d.DefaultValue())
				s.optionDefs = append(s.optionDefs, coreOptionFromDefinition(&d))
			}
			return true
		case EnvironmentSetCoreOptionsDisplay:
			key, visible := GetCoreOptionDisplay(data)
			if s.optionHidden == nil {
				s.optionHidden = make(map[string]bool)
			}
			if visible {
				delete(s.optionHidden, key)
			} else {
				s.optionHidden[key] = true
			}
			return true
		case EnvironmentGetVariable:
			v := GetVariable(data)
			if val, ok := s.coreOptions[v.Key()]; ok {
				v.SetValue(val)
				return true
			}
		case EnvironmentSetGeometry:
			s.applyGeometry(GetGeometry(data))
			return true
		case EnvironmentSetSystemAVInfo:
			av := GetSystemAVInfo(data)
			s.applyGeometry(av.Geometry)
			if av.Timing.SampleRate > 0 {
				s.audioBuf.SetRates(int(av.Timing.SampleRate), outputSampleRate)
			}
			if av.Timing.FPS > 0 {
				s.fps = av.Timing.FPS
				if s.frame != nil {
					s.frame.SetFPS(av.Timing.FPS)
				}
			}
			return true
		case EnvironmentGetVariableUpdate:
			SetBool(data, s.optionsChanged)
			s.optionsChanged = false
			return true
		case EnvironmentGetFastforwarding:
			ff := false
			if s.frame != nil {
				ff = s.frame.FastForwarding()
			}
			SetBool(data, ff)
			return true
		case EnvironmentGetInputBitmasks:
			SetBool(data, true)
			return true
		case EnvironmentGetCoreOptionsVersion:
			SetUint(data, 1)
			return true
		case EnvironmentSetDiskControlInterface:
			// Registered during retro_init, before load_game fills in the disc
			// count, so the menu queries it on demand rather than caching it.
			core.SetDiskControlCallback(data)
			return true
		case EnvironmentGetLogInterface:
			core.BindLogCallback(data)
			return true
		case EnvironmentSetHWRender:
			return s.setupHWRender(data)
		}
		return false
	})

	core.SetVideoRefresh(func(data unsafe.Pointer, width, height, pitch int32) {
		// RETRO_HW_FRAME_BUFFER_VALID ((void*)-1) means the core finished a
		// hardware frame: there is no CPU buffer, the pixels sit in the FBO.
		if data != nil && uintptr(unsafe.Pointer(data)) == hwFrameBufferValid {
			s.hwFrame(int(width), int(height))
			return
		}
		if data == nil || width <= 0 || height <= 0 {
			return
		}
		start := s.prof.now()
		slot, buf := s.frames.Begin(int(width), int(height))
		if slot >= 0 {
			frame := s.videoConv.convertInto(buf, data, int(width), int(height), int(pitch), pixelFormat)
			s.frames.End(slot, int(width), int(height))
			s.frameMu.Lock()
			s.latestFrame = frame
			s.frameMu.Unlock()
		}
		s.prof.record(&s.prof.convert, start)
	})
	core.SetAudioSample(func(left, right int16) {
		if !audioSinkEnabled {
			return
		}
		start := s.prof.now()
		s.audioBuf.WriteSamples([]int16{left, right})
		s.prof.record(&s.prof.audio, start)
	})
	core.SetAudioSampleBatch(func(buf []byte, frames int32) int32 {
		if len(buf) == 0 || frames <= 0 {
			return 0
		}
		if !audioSinkEnabled {
			return int32(len(buf))
		}
		samples := unsafe.Slice((*int16)(unsafe.Pointer(&buf[0])), int(frames)*2)
		start := s.prof.now()
		s.audioBuf.WriteSamples(samples)
		s.prof.record(&s.prof.audio, start)
		return int32(len(buf))
	})
	core.SetInputPoll(func() {
		if s.input == nil {
			return
		}
		start := s.prof.now()
		for port := range s.inputStates {
			s.inputStates[port] = s.input.StateForPort(port)
		}
		s.prof.record(&s.prof.input, start)
	})
	core.SetInputState(func(port uint, device uint32, index, id uint) int16 {
		if s.input == nil || port >= uint(len(s.inputStates)) || device != DeviceJoypad {
			return 0
		}
		// Cores that know the frontend supports bitmasks ask for all 16 buttons
		// in one query instead of one callback per button.
		if id == uint(DeviceIDJoypadMask) {
			return int16(s.inputStates[port])
		}
		if id > 15 {
			return 0
		}
		if (s.inputStates[port] & (1 << id)) != 0 {
			return 1
		}
		return 0
	})

	core.Init()
	initCalled = true
	// Every port is a joypad; disconnected pads simply report no buttons.
	for port := range s.inputStates {
		core.SetControllerPortDevice(uint(port), DeviceJoypad)
	}

	gi := GameInfo{
		Path: entryPath,
		Size: int64(len(romData)),
	}
	if len(romData) > 0 {
		gi.Data = unsafe.Pointer(&romData[0])
	}
	if !core.LoadGame(gi) {
		if s.hw != nil {
			s.hw.contextDestroy()
		}
		session, err := fail(fmt.Errorf("core failed to load game: %s", entryPath))
		if s.hw != nil {
			s.hw.close()
		}
		return session, err
	}
	av := core.GetSystemAVInfo()
	s.applyGeometry(av.Geometry)
	fps := av.Timing.FPS
	if fps <= 0 {
		fps = 60.0
	}
	s.fps = fps

	sampleRate := int(av.Timing.SampleRate)
	if sampleRate <= 0 {
		sampleRate = 44100
	}
	s.audioBuf.SetRates(sampleRate, outputSampleRate)

	if cfg.Audio != nil {
		s.audioPlayer = cfg.Audio.NewPlayer(s.audioBuf)
		if s.audioPlayer != nil {
			s.audioPlayer.Play()
		}
	}

	s.renderer.prof = s.prof

	panelW, panelH := defaultWidth, defaultHeight
	// Bezel art belongs to the handheld panel. A hotplug re-execs the launcher,
	// so the HDMI state captured here stays valid for the whole session.
	internal := true
	if cfg.Video != nil {
		panelW, panelH = cfg.Video.PanelSize()
		internal = !cfg.Video.HDMI()
	}
	s.effects = NewEffects(cfg.Settings, cfg.System, panelW, panelH, internal)
	s.renderer.effects = s.effects

	s.frame = NewFrameController(FrameConfig{
		Core:     core,
		Input:    cfg.Input,
		FPS:      s.fps,
		Title:    title,
		SaveDir:  cfg.SaveDir,
		Snapshot: s.snapshot,
		Prof:     s.prof,

		SuspendAudio: s.suspendPlayback,
		RestoreAudio: s.restorePlayback,
	})

	// Load ran on this thread with the GL context current; release it so the
	// emulation goroutine can acquire it for retro_run. This stays last:
	// applyGeometry above may still trigger a context reset.
	if s.hw != nil {
		s.hw.release()
	}

	return s, nil
}

// hwFrameBufferValid is RETRO_HW_FRAME_BUFFER_VALID ((void*)-1): the video
// refresh signal a HW core emits instead of a CPU framebuffer pointer.
const hwFrameBufferValid = ^uintptr(0)

// setupHWRender answers RETRO_ENVIRONMENT_SET_HW_RENDER: it creates the EGL/GLES
// context the core will render into and runs the core's context_reset so its GL
// objects initialize against our framebuffer. Called inside retro_load_game,
// so the context binds to the calling thread.
func (s *GameSession) setupHWRender(data unsafe.Pointer) bool {
	cb := (*cHWRenderCallback)(data)
	hw, err := newHWGL()
	if err != nil {
		fmt.Fprintf(os.Stderr, "hw render: %v\n", err)
		return false
	}
	if err := hw.accept(cb); err != nil {
		hw.close()
		fmt.Fprintf(os.Stderr, "hw render: %v\n", err)
		return false
	}
	if hw.coreReset != nil {
		hw.coreReset()
	}
	s.hw = hw
	return true
}

// hwFrame handles a RETRO_HW_FRAME_BUFFER_VALID video refresh: the core's
// finished frame is read back from the GL framebuffer into the normal frame
// queue. Runs on the emulation goroutine with the GL context current.
func (s *GameSession) hwFrame(width, height int) {
	if s.hw == nil || width <= 0 || height <= 0 {
		return
	}
	start := s.prof.now()
	slot, buf := s.frames.Begin(width, height)
	if slot >= 0 {
		if s.hw.readFrame(buf, width, height) {
			if s.hwFrames == 0 {
				fmt.Fprintf(os.Stderr, "hwgl: first frame %dx%d\n", width, height)
			}
			s.hwFrames++
			s.frames.End(slot, width, height)
			s.frameMu.Lock()
			s.latestFrame = Frame{Width: width, Height: height, RGBA: buf[:width*height*4]}
			s.frameMu.Unlock()
		}
	}
	s.prof.record(&s.prof.convert, start)
}

// Run executes the emulation loop until the user exits or an error occurs.
func (s *GameSession) Run() error {
	defer func() {
		_ = s.Close()
	}()

	w, h := defaultWidth, defaultHeight
	if s.video != nil {
		w, h = s.video.PanelSize()
	}

	ebiten.SetWindowTitle("Minime")
	ebiten.SetWindowSize(w, h)
	ebiten.SetWindowResizingMode(ebiten.WindowResizingModeEnabled)
	// The app loop only presents; the core paces itself on its own goroutine.
	ebiten.SetTPS(ebiten.SyncWithFPS)
	s.Start()

	if err := ebiten.RunGame(s); err != nil && !errors.Is(err, ebiten.Termination) {
		return fmt.Errorf("game loop: %w", err)
	}
	return nil
}

// Effects exposes the session's video effects to the menu.
func (s *GameSession) Effects() *Effects { return s.effects }

// Title returns the clean display title of the running ROM.
func (s *GameSession) Title() string {
	if s.displayTitle != "" {
		return s.displayTitle
	}
	return s.title
}

// Start begins emulation on its own goroutine. Everything that touches the core from the app loop (menu options, savestates) must happen before Start or between Pause and Resume.
func (s *GameSession) Start() {
	if s.running {
		return
	}
	s.coreStop = make(chan struct{})
	s.coreDone = make(chan struct{})
	s.running = true
	go func(stop <-chan struct{}, done chan struct{}) {
		defer close(done)
		s.coreLoop(stop)
	}(s.coreStop, s.coreDone)
}

// stopCore waits for the emulation goroutine to finish its current frame.
func (s *GameSession) stopCore() {
	if !s.running {
		return
	}
	close(s.coreStop)
	<-s.coreDone
	s.running = false
}

// coreLoop runs the core on its own clock. The presenter samples the newest completed frame, so a frame that overruns its period costs one repeated picture instead of a stall of the whole pipeline.
func (s *GameSession) coreLoop(stop <-chan struct{}) {
	// The EGL context must stay current on one OS thread for the whole run;
	// goroutine migration would silently drop every GL call the core makes.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// A HW core needs its EGL context current for the whole run; it was
	// released after retro_load_game so this goroutine can acquire it.
	if s.hw != nil {
		if err := s.hw.ensureCurrent(); err != nil {
			fmt.Fprintf(os.Stderr, "hw render: %v\n", err)
		} else {
			defer s.hw.release()
		}
	}
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	next := time.Now()
	for {
		s.prof.emuIters++
		s.frame.Tick()
		s.emuFrames.Add(1)
		s.prof.report()

		period := time.Duration(float64(time.Second) / s.frame.Rate())
		if period <= 0 {
			period = time.Second / 60
		}
		next = next.Add(period)
		now := time.Now()
		if now.After(next.Add(period)) {
			// More than a frame behind: restart the clock rather than bursting
			// core frames to catch up.
			next = now
		}
		if wait := next.Sub(now); wait > 0 {
			timer.Reset(wait)
			select {
			case <-stop:
				return
			case <-timer.C:
			}
		}
		select {
		case <-stop:
			return
		default:
		}
	}
}

// Pause stops emulation so the menu can touch core state, and switches the app loop to 60 Hz for navigation.
func (s *GameSession) Pause() {
	s.stopCore()
	s.frame.OnPause()
	s.PauseAudio()
	ebiten.SetTPS(60)
}

// Resume restarts emulation and audio playback after the menu closes.
func (s *GameSession) Resume() {
	ebiten.SetTPS(ebiten.SyncWithFPS)
	s.ResumeAudio()
	s.Start()
}

// PauseAudio halts playback without touching pacing; used around suspend.
func (s *GameSession) PauseAudio() {
	if s.audioPlayer != nil {
		s.audioPlayer.Pause()
	}
}

// ResumeAudio resumes playback; the counterpart of PauseAudio.
func (s *GameSession) ResumeAudio() {
	if s.audioPlayer != nil {
		s.audioPlayer.Play()
	}
}

// suspendPlayback pauses the player and drops buffered samples so a held fast-forward/rewind never plays stale sound.
func (s *GameSession) suspendPlayback() {
	s.PauseAudio()
	s.audioBuf.Reset()
}

// restorePlayback drops buffered samples and resumes normal-speed playback.
func (s *GameSession) restorePlayback() {
	s.PauseAudio()
	s.audioBuf.Reset()
	s.ResumeAudio()
}

// Options returns a snapshot of the options the core declared, with current values filled in and options the core hides omitted.
func (s *GameSession) Options() []CoreOption {
	if len(s.optionDefs) == 0 {
		return nil
	}
	opts := make([]CoreOption, 0, len(s.optionDefs))
	for _, def := range s.optionDefs {
		if s.optionHidden[def.Key] {
			continue
		}
		opt := def
		opt.Value = s.coreOptions[def.Key]
		opts = append(opts, opt)
	}
	return opts
}

// optionValue returns the saved override for key, or the core's default. It runs while the core declares its options, so load-time reads already see user values instead of only the live menu changes.
func (s *GameSession) optionValue(key, def string) string {
	if val, ok := s.persistedOptions[key]; ok && val != def {
		s.optionsChanged = true
		return val
	}
	return def
}

// CoreOptionScope selects where a saved core-option change is persisted.
type CoreOptionScope int

const (
	// CoreOptionsForGame applies the change to this game only, across all of
	// its versions. It lives in the card's library.json.
	CoreOptionsForGame CoreOptionScope = iota
	// CoreOptionsForCore applies the change to every game using this core,
	// regardless of system. It lives in settings.json.
	CoreOptionsForCore
)

// persistedCoreOptions merges the overrides that apply when this game's core declares its options: per-core settings first, then this game's overrides on top. The game identity is the clean title, so every version resolves to the same record.
func persistedCoreOptions(settings *SettingsStore, romsDir, system, title, coreID string) map[string]string {
	merged := make(map[string]string)
	if settings != nil {
		maps.Copy(merged, settings.Snapshot().CoreOptions[coreID])
	}
	if romsDir != "" && title != "" {
		if lib, err := loadLibrary(romsDir); err == nil {
			if record, ok := lib.game(system, title); ok {
				maps.Copy(merged, record.CoreOptions[coreID])
			}
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

// ApplyOptions persists the staged changes at the chosen scope and then hands them to the running core. Nothing reaches the core before this call: the Emulation page edits a draft, so an abandoned edit is simply dropped. Unknown keys are ignored.
func (s *GameSession) ApplyOptions(values map[string]string, scope CoreOptionScope) error {
	changed := make(map[string]string, len(values))
	for key, value := range values {
		if _, known := s.coreOptions[key]; known {
			changed[key] = value
		}
	}
	if len(changed) == 0 {
		return nil
	}

	switch scope {
	case CoreOptionsForGame:
		if err := s.persistGameOptions(changed); err != nil {
			return err
		}
	case CoreOptionsForCore:
		if err := s.persistCoreOptions(changed); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown core option scope %d", scope)
	}

	maps.Copy(s.coreOptions, changed)
	s.optionsChanged = true
	return nil
}

// persistGameOptions stores overrides in the game's library record.
func (s *GameSession) persistGameOptions(values map[string]string) error {
	if s.romsDir == "" || s.gameTitle == "" {
		return errors.New("no game library to store settings in")
	}
	return libraryUpdate(s.romsDir, s.system, s.gameTitle, func(record *LibraryGame) {
		if record.CoreOptions == nil {
			record.CoreOptions = make(map[string]map[string]string)
		}
		options := record.CoreOptions[s.coreName]
		if options == nil {
			options = make(map[string]string)
			record.CoreOptions[s.coreName] = options
		}
		maps.Copy(options, values)
	})
}

// persistCoreOptions stores overrides in settings.json and removes the same keys from this game's record, so an earlier game-only choice cannot shadow the new always-on value.
func (s *GameSession) persistCoreOptions(values map[string]string) error {
	if s.settings != nil {
		if err := s.settings.Update(func(cfg *Settings) {
			if cfg.CoreOptions == nil {
				cfg.CoreOptions = make(map[string]map[string]string)
			}
			overrides := cfg.CoreOptions[s.coreName]
			if overrides == nil {
				overrides = make(map[string]string)
				cfg.CoreOptions[s.coreName] = overrides
			}
			maps.Copy(overrides, values)
		}); err != nil {
			return fmt.Errorf("persist core options: %w", err)
		}
	}
	if s.romsDir == "" || s.gameTitle == "" {
		return nil
	}
	return libraryUpdate(s.romsDir, s.system, s.gameTitle, func(record *LibraryGame) {
		options := record.CoreOptions[s.coreName]
		if options == nil {
			return
		}
		for key := range values {
			delete(options, key)
		}
		if len(options) == 0 {
			delete(record.CoreOptions, s.coreName)
		}
		if len(record.CoreOptions) == 0 {
			record.CoreOptions = nil
		}
	})
}

// --- DiscsBackend, consumed by the menu ---

// DiskCount reports how many discs the loaded game exposes. Cores without disk control, and single-disc games, report 0 or 1.
func (s *GameSession) DiskCount() int {
	dc := s.core.DiskControlCallback
	if dc == nil || dc.GetNumImages == nil {
		return 0
	}
	return int(dc.GetNumImages())
}

// CurrentDisk reports the index of the inserted disc.
func (s *GameSession) CurrentDisk() int {
	dc := s.core.DiskControlCallback
	if dc == nil || dc.GetImageIndex == nil {
		return 0
	}
	return int(dc.GetImageIndex())
}

// SwapDisk ejects the tray, selects the given disc and closes it again. The menu calls this only while the session is paused.
func (s *GameSession) SwapDisk(index int) error {
	dc := s.core.DiskControlCallback
	if dc == nil || dc.SetImageIndex == nil || dc.GetNumImages == nil {
		return errors.New("core does not support disc changes")
	}
	n := int(dc.GetNumImages())
	if index < 0 || index >= n {
		return fmt.Errorf("disc %d out of range (0-%d)", index, n-1)
	}
	if dc.SetEjectState != nil {
		dc.SetEjectState(true)
	}
	ok := dc.SetImageIndex(uint(index))
	if dc.SetEjectState != nil {
		dc.SetEjectState(false)
	}
	if !ok {
		return errors.New("core refused the disc change")
	}
	return nil
}

// Update implements ebiten.Game. Emulation runs on its own goroutine, so the app loop has nothing to advance here.
func (s *GameSession) Update() error {
	if s.prof.enabled && s.audioBuf != nil {
		s.prof.noteAudio(s.audioBuf.Fill())
	}
	s.sampleEmuFPS()
	return nil
}

// sampleEmuFPS folds the emulation goroutine's frame count into a smoothed
// rate for the FPS overlay. Update and Draw share the Ebiten goroutine, so
// the sampled value needs no synchronization.
func (s *GameSession) sampleEmuFPS() {
	now := time.Now()
	if s.fpsSample.IsZero() {
		s.fpsSample = now
		return
	}
	dt := now.Sub(s.fpsSample).Seconds()
	s.fpsSample = now
	frames := s.emuFrames.Swap(0)
	if dt <= 0 {
		return
	}
	inst := float64(frames) / dt
	if s.emuFPS == 0 {
		s.emuFPS = inst
	} else {
		s.emuFPS = s.emuFPS*0.9 + inst*0.1
	}
}

// EmuFPS returns the measured emulation rate in frames per second.
func (s *GameSession) EmuFPS() float64 { return s.emuFPS }

// Profiling A/B switches: audioSinkEnabled is false under MINIME_NOAUDIO, so core
// samples never reach the audio device, and presentEnabled is false under
// MINIME_NOPRESENT, leaving the scaled screen blit out of the frame. Either
// isolates that stage's cost from the rest of the pipeline.
var (
	audioSinkEnabled = os.Getenv("MINIME_NOAUDIO") == ""
	presentEnabled   = os.Getenv("MINIME_NOPRESENT") == ""
)

// Draw implements ebiten.Game: upload the newest completed frame, if one arrived, and present it.
func (s *GameSession) Draw(screen *ebiten.Image) {
	// MINIME_NOPRESENT is a profiling A/B switch: it leaves the GPU blit out of
	// the frame so the fixed present cost can be measured on its own.
	if !presentEnabled {
		return
	}
	s.prof.draws++
	start := s.prof.now()
	// The screen is not cleared between frames, and Present letterboxes, so
	// the backdrop has to be painted here or stale pixels show around the game.
	screen.Fill(color.Black)
	if frame, ok := s.frames.Take(); ok {
		s.renderer.Upload(frame)
	}
	s.renderer.Present(screen, s.aspectRatio())
	s.prof.record(&s.prof.draw, start)
}

// Layout implements ebiten.Game.
func (s *GameSession) Layout(w, h int) (int, int) {
	if w <= 0 || h <= 0 {
		return defaultWidth, defaultHeight
	}
	return w, h
}

// Close gracefully releases session resources.
func (s *GameSession) Close() error {
	s.stopCore()
	if s.frame != nil {
		s.frame.Close()
	}
	if s.audioBuf != nil {
		// Unblock the player's parked Read first: PauseAndStopReading waits
		// for an in-flight read to finish, and a closed buffer is what ends it.
		s.audioBuf.Close()
	}
	if s.audioPlayer != nil {
		s.audioPlayer.PauseAndStopReading()
	}
	s.renderer.Close()
	if s.effects != nil {
		s.effects.Close()
	}
	// GL teardown must stay on one OS thread: the context is re-acquired here
	// and every glDelete/glDestroy call below depends on it remaining current.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if s.hw != nil {
		// The core's GL teardown must run while its context is still valid,
		// before unload/deinit; the EGL objects go away after deinit.
		s.hw.contextDestroy()
	}
	if s.core != nil {
		s.core.UnloadGame()
		s.core.Deinit()
	}
	if s.hw != nil {
		s.hw.close()
	}
	if s.tempDir != "" {
		_ = os.RemoveAll(s.tempDir)
	}
	return nil
}

// --- SavestatesBackend, consumed by the menu ---

// SaveState serializes the game into the active slot, then advances the active slot to the next empty one.
func (s *GameSession) SaveState() (int, error) { return s.frame.SaveSavestate() }

// SaveStateSlot serializes the game into the given slot, used by menu saves where the player picked the slot.
func (s *GameSession) SaveStateSlot(slot int) error { return s.frame.SaveSavestateSlot(slot) }

// SaveOnQuit stores the current state in the active slot before teardown.
func (s *GameSession) SaveOnQuit() error {
	s.Pause()
	_, err := s.frame.SaveSavestate()
	return err
}

// ActiveStateSlot returns the slot shortcut saves write to.
func (s *GameSession) ActiveStateSlot() int { return s.frame.ActiveSlot() }

// SetActiveStateSlot moves the shortcut save target.
func (s *GameSession) SetActiveStateSlot(slot int) { s.frame.SetActiveSlot(slot) }

// NewestStateSlot returns the most recently written slot, or -1 when the game has no savestates.
func (s *GameSession) NewestStateSlot() int { return s.frame.NewestSlot() }

// Slots reports the savestate slots of the running game.
func (s *GameSession) Slots() []SavestateSlot { return s.frame.Slots() }

// LoadState restores a savestate slot into the core.
func (s *GameSession) LoadState(slot int) error { return s.frame.LoadSavestate(slot) }

// DeleteState removes a savestate slot and its thumbnail.
func (s *GameSession) DeleteState(slot int) error { return s.frame.DeleteSavestate(slot) }

// Thumbnail decodes a slot's thumbnail, if present.
func (s *GameSession) Thumbnail(slot int) (image.Image, bool) { return s.frame.Thumbnail(slot) }

// gameTitle derives the display and savestate-storage title from a ROM path.
func gameTitle(romPath string) string {
	return strings.TrimSuffix(filepath.Base(romPath), filepath.Ext(romPath))
}

// tempROMDirPrefix names the ROM extraction directories. The owner's pid is part
// of the name so a sweep can tell a stale directory from one a running instance
// still needs.
const tempROMDirPrefix = "minime-rom-"

func extractZipToTemp(romPath string) (string, string, error) {
	data, virtualPath, err := loadROMFile(romPath)
	if err != nil {
		return "", "", err
	}
	dir, err := os.MkdirTemp("", fmt.Sprintf("%s%d-*", tempROMDirPrefix, os.Getpid()))
	if err != nil {
		return "", "", err
	}
	outPath := filepath.Join(dir, filepath.Base(virtualPath))
	if err := os.WriteFile(outPath, data, 0644); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", err
	}
	return outPath, dir, nil
}

// sweepStaleTempROMs removes extraction directories left behind by a run that was killed before it could clean up. Without it a 32 MB /tmp fills after a few power losses. Directories are tagged with their owner's pid, so a live instance is never disturbed; an untagged directory predates the tag and is stale by definition.
func sweepStaleTempROMs() {
	tmp := os.TempDir()
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !strings.HasPrefix(name, tempROMDirPrefix) {
			continue
		}
		if pid, ok := tempROMOwner(name); ok && (pid == os.Getpid() || processAlive(pid)) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(tmp, name))
	}
}

// tempROMOwner extracts the pid from a minime-rom-<pid>-<random> directory name.
func tempROMOwner(name string) (int, bool) {
	pidText, _, ok := strings.Cut(strings.TrimPrefix(name, tempROMDirPrefix), "-")
	if !ok {
		return 0, false
	}
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// processAlive reports whether pid names a process this user may signal.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, os.ErrPermission)
}

// coreName derives the core identifier used for settings storage from a core library path, e.g. "/usr/lib/libretro/genesis_plus_gx_libretro.so" → "genesis_plus_gx".
func coreName(corePath string) string {
	base := filepath.Base(corePath)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	return strings.TrimSuffix(base, "_libretro")
}

// loadROMFile extracts ROM data from zip archives or reads flat binary files.
func loadROMFile(romPath string) ([]byte, string, error) {
	absPath, err := filepath.Abs(romPath)
	if err != nil {
		return nil, "", fmt.Errorf("resolve rom path %s: %w", romPath, err)
	}

	if !strings.EqualFold(filepath.Ext(absPath), ".zip") {
		data, err := os.ReadFile(absPath)
		if err != nil {
			return nil, "", fmt.Errorf("read rom: %w", err)
		}
		return data, absPath, nil
	}

	zr, err := zip.OpenReader(absPath)
	if err != nil {
		return nil, "", fmt.Errorf("open zip %s: %w", absPath, err)
	}
	defer func() {
		_ = zr.Close()
	}()

	if len(zr.File) == 0 {
		return nil, "", fmt.Errorf("empty zip archive: %s", romPath)
	}

	first := zr.File[0]
	entryReader, err := first.Open()
	if err != nil {
		return nil, "", fmt.Errorf("open zip entry %s: %w", first.Name, err)
	}
	defer func() {
		_ = entryReader.Close()
	}()

	data, err := io.ReadAll(entryReader)
	if err != nil {
		return nil, "", fmt.Errorf("read zip entry %s: %w", first.Name, err)
	}

	virtualPath := filepath.Join(filepath.Dir(absPath), first.Name)
	return data, virtualPath, nil
}
