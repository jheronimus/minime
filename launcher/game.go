package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"github.com/ebitengine/oto/v3"
	"github.com/hajimehoshi/ebiten/v2"
)

// SessionConfig provides the dependencies needed to execute an emulation session.
type SessionConfig struct {
	CorePath  string
	ROMPath   string
	SystemDir string
	SaveDir   string
	Platform  *PlatformService
	Input     *InputService
	Audio     *AudioService
	Settings  *SettingsStore
}

// GameSession coordinates execution of an active Libretro core and ROM.
type GameSession struct {
	title    string
	core     *Core
	platform *PlatformService
	input    *InputService
	renderer FrameRenderer
	frame    *FrameController

	audioBuf    *AudioBuffer
	audioPlayer *oto.Player
	videoConv   VideoConverter
	prof        *frameProfiler

	fps         float64
	aspectRatio float64
	latestFrame Frame
	tempDir     string

	// drawn reports whether the last Update's frame reached the screen; Ebiten
	// runs extra Updates to catch up after an overrun and those must not do
	// per-present work. inputState is latched once per core frame by the core's
	// input poll so button queries are a shift instead of a device scan.
	drawn      bool
	presenting bool
	inputState uint16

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
}

func (s *GameSession) applyGeometry(geom GameGeometry) {
	if geom.AspectRatio > 0 {
		s.aspectRatio = geom.AspectRatio
	} else if geom.BaseWidth > 0 && geom.BaseHeight > 0 {
		s.aspectRatio = float64(geom.BaseWidth) / float64(geom.BaseHeight)
	}
}

// NewGameSession loads the core and ROM, binding all subsystems for execution.
func NewGameSession(cfg SessionConfig) (*GameSession, error) {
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

	if !sysInfo.BlockExtract && strings.EqualFold(filepath.Ext(cfg.ROMPath), ".zip") {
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
	} else if sysInfo.NeedFullpath {
		entryPath, err = filepath.Abs(cfg.ROMPath)
		if err != nil {
			return fail(fmt.Errorf("resolve ROM path %s: %w", cfg.ROMPath, err))
		}
	} else {
		romData, entryPath, err = loadROMFile(cfg.ROMPath)
		if err != nil {
			return fail(fmt.Errorf("read ROM %s: %w", cfg.ROMPath, err))
		}
	}

	title := gameTitle(cfg.ROMPath)
	s := &GameSession{
		title:       title,
		core:        core,
		platform:    cfg.Platform,
		input:       cfg.Input,
		audioBuf:    NewAudioBuffer(),
		tempDir:     tempDir,
		coreName:    coreName(cfg.CorePath),
		settings:    cfg.Settings,
		coreOptions: make(map[string]string),
		prof:        newFrameProfiler(),
	}

	pixelFormat := PixelFormat0RGB1555

	core.SetEnvironment(func(cmd uint32, data unsafe.Pointer) bool {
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
				s.coreOptions[v.Key()] = v.DefaultValue()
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
				s.coreOptions[d.Key()] = d.DefaultValue()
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
				ebiten.SetTPS(ebiten.SyncWithFPS)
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
		case EnvironmentGetLogInterface:
			core.BindLogCallback(data)
			return true
		}
		return false
	})

	core.SetVideoRefresh(func(data unsafe.Pointer, width, height, pitch int32) {
		if data == nil || width <= 0 || height <= 0 {
			return
		}
		// A catch-up frame never reaches the screen; converting it would only
		// spend a sixth of the frame budget on pixels nobody sees.
		if !s.presenting {
			return
		}
		start := s.prof.now()
		s.latestFrame = s.videoConv.Convert(data, int(width), int(height), int(pitch), pixelFormat)
		s.prof.record(&s.prof.convert, start)
	})
	core.SetAudioSample(func(left, right int16) {
		start := s.prof.now()
		s.audioBuf.WriteSamples([]int16{left, right})
		s.prof.record(&s.prof.audio, start)
	})
	core.SetAudioSampleBatch(func(buf []byte, frames int32) int32 {
		if len(buf) == 0 || frames <= 0 {
			return 0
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
		s.inputState = s.input.State()
		s.prof.record(&s.prof.input, start)
	})
	core.SetInputState(func(port uint, device uint32, index, id uint) int16 {
		if s.input == nil || port != 0 || device != DeviceJoypad {
			return 0
		}
		// Cores that know the frontend supports bitmasks ask for all 16 buttons
		// in one query instead of one callback per button.
		if id == uint(DeviceIDJoypadMask) {
			return int16(s.inputState)
		}
		if id > 15 {
			return 0
		}
		if (s.inputState & (1 << id)) != 0 {
			return 1
		}
		return 0
	})

	core.Init()
	initCalled = true
	core.SetControllerPortDevice(0, DeviceJoypad)

	gi := GameInfo{
		Path: entryPath,
		Size: int64(len(romData)),
	}
	if len(romData) > 0 {
		gi.Data = unsafe.Pointer(&romData[0])
	}
	if !core.LoadGame(gi) {
		return fail(fmt.Errorf("core failed to load game: %s", entryPath))
	}

	// Apply persisted per-core option overrides on top of the captured
	// defaults; the changed flag makes the core re-read variables through
	// GetVariable on its first frames.
	if cfg.Settings != nil {
		for key, val := range cfg.Settings.Snapshot().CoreOptions[s.coreName] {
			if _, known := s.coreOptions[key]; known {
				s.coreOptions[key] = val
				s.optionsChanged = true
			}
		}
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

	s.frame = NewFrameController(FrameConfig{
		Core:     core,
		Input:    cfg.Input,
		FPS:      s.fps,
		Title:    title,
		SaveDir:  cfg.SaveDir,
		Snapshot: func() Frame { return s.latestFrame },
		SetTPS:   ebiten.SetTPS,
		BaseTPS:  ebiten.SyncWithFPS,
		Prof:     s.prof,

		SuspendAudio: s.suspendPlayback,
		RestoreAudio: s.restorePlayback,
	})

	return s, nil
}

// Run executes the emulation loop until the user exits or an error occurs.
func (s *GameSession) Run() error {
	defer func() {
		_ = s.Close()
	}()

	w, h := defaultWidth, defaultHeight
	if s.platform != nil {
		st := s.platform.State()
		if st.DisplayWidth > 0 && st.DisplayHeight > 0 {
			w, h = st.DisplayWidth, st.DisplayHeight
		}
	}

	ebiten.SetWindowTitle("Minime")
	ebiten.SetWindowSize(w, h)
	ebiten.SetWindowResizingMode(ebiten.WindowResizingModeEnabled)
	// One core frame per presented frame: the display paces emulation and a
	// slow frame costs one dropped frame, never a second core run.
	ebiten.SetTPS(ebiten.SyncWithFPS)

	if err := ebiten.RunGame(s); err != nil && !errors.Is(err, ebiten.Termination) {
		return fmt.Errorf("game loop: %w", err)
	}
	return nil
}

// Title returns the display title of the running ROM.
func (s *GameSession) Title() string {
	return s.title
}

// Pause halts audio playback and switches TPS to 60 for menu navigation.
func (s *GameSession) Pause() {
	s.frame.OnPause()
	s.PauseAudio()
	ebiten.SetTPS(60)
}

// Resume restores frame pacing and audio playback after closing the menu.
func (s *GameSession) Resume() {
	ebiten.SetTPS(ebiten.SyncWithFPS)
	s.ResumeAudio()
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

// SetOutputVolume scales the desktop player's volume to the platform mixer
// level. Handhelds own volume in the ALSA mixer and keep the player at unity
// gain, so this is a no-op on Linux.
func (s *GameSession) SetOutputVolume(percent int) {
	if runtime.GOOS == "linux" || s.audioPlayer == nil {
		return
	}
	s.audioPlayer.SetVolume(float64(percent) / 100.0)
}

// suspendPlayback pauses the player and drops buffered samples so a held
// fast-forward/rewind never plays stale sound.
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

// Options returns a snapshot of the options the core declared, with current
// values filled in and options the core hides omitted.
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

// SetOption applies an option change to the running core and persists it for
// this core. Unknown keys are ignored.
func (s *GameSession) SetOption(key, value string) {
	if _, known := s.coreOptions[key]; !known {
		return
	}
	s.coreOptions[key] = value
	s.optionsChanged = true
	if s.settings != nil {
		_ = s.settings.Update(func(cfg *Settings) {
			if cfg.CoreOptions == nil {
				cfg.CoreOptions = make(map[string]map[string]string)
			}
			overrides := cfg.CoreOptions[s.coreName]
			if overrides == nil {
				overrides = make(map[string]string)
				cfg.CoreOptions[s.coreName] = overrides
			}
			overrides[key] = value
		})
	}
}

// ResetOption restores an option's default and clears its persisted override.
// Unknown keys are ignored.
func (s *GameSession) ResetOption(key string) {
	if _, known := s.coreOptions[key]; !known {
		return
	}
	for _, def := range s.optionDefs {
		if def.Key == key {
			s.coreOptions[key] = def.Default
			s.optionsChanged = true
			break
		}
	}
	if s.settings != nil {
		_ = s.settings.Update(func(cfg *Settings) {
			if overrides := cfg.CoreOptions[s.coreName]; overrides != nil {
				delete(overrides, key)
			}
		})
	}
}

// Update implements ebiten.Game.
func (s *GameSession) Update() error {
	if ebiten.IsKeyPressed(ebiten.KeyEscape) {
		return ebiten.Termination
	}
	// Exactly one core frame per presented frame: the first Update after a Draw
	// is the visible one, any further Updates in the same window are Ebiten's
	// catch-up ticks and skip per-present work. Without this, a frame that
	// overruns makes the next frame run two core frames and the loop never
	// recovers.
	s.presenting = s.drawn
	s.drawn = false
	s.prof.updates++
	s.prof.tick()
	s.frame.Tick(s.presenting)
	s.prof.frames++
	s.prof.report()
	return nil
}

// Draw implements ebiten.Game.
func (s *GameSession) Draw(screen *ebiten.Image) {
	s.drawn = true
	s.prof.draws++
	start := s.prof.now()
	s.renderer.Draw(screen, s.latestFrame, s.aspectRatio)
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
	if s.frame != nil {
		s.frame.Close()
	}
	if s.audioPlayer != nil {
		s.audioPlayer.PauseAndStopReading()
	}
	s.renderer.Close()
	if s.core != nil {
		s.core.UnloadGame()
		s.core.Deinit()
	}
	if s.tempDir != "" {
		_ = os.RemoveAll(s.tempDir)
	}
	return nil
}

// --- SavestatesBackend, consumed by the menu ---

// SaveState serializes the game into the next auto-rotated slot.
func (s *GameSession) SaveState() (int, error) { return s.frame.SaveSavestate() }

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

func extractZipToTemp(romPath string) (string, string, error) {
	data, virtualPath, err := loadROMFile(romPath)
	if err != nil {
		return "", "", err
	}
	dir, err := os.MkdirTemp("", "minime-rom-*")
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

// coreName derives the core identifier used for settings storage from a core
// library path, e.g. "/usr/lib/libretro/genesis_plus_gx_libretro.so" → "genesis_plus_gx".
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
