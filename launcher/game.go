package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/ebitengine/oto/v3"
	"github.com/ebitengine/purego"
	"github.com/hajimehoshi/ebiten/v2"
)

var coreLogCallback = purego.NewCallback(func(level uint32, format *byte) {
	// Intentionally minimal: cores like fceumm call log_cb.log unconditionally.
	// Keeping it a no-op avoids formatting variadic C varargs in Go.
})

// SessionConfig provides the dependencies needed to execute an emulation session.
type SessionConfig struct {
	CorePath  string
	ROMPath   string
	SystemDir string
	SaveDir   string
	Platform  *PlatformService
	Input     *InputService
	Audio     *AudioService
}

// GameSession coordinates execution of an active Libretro core and ROM.
type GameSession struct {
	title    string
	core     *Core
	platform *PlatformService
	input    *InputService
	renderer FrameRenderer

	audioBuf    *AudioBuffer
	audioPlayer *oto.Player
	videoConv   VideoConverter

	fps         float64
	aspectRatio float64
	latestFrame Frame
	tempDir     string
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
	fail := func(err error) (*GameSession, error) {
		core.Deinit()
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

	title := strings.TrimSuffix(filepath.Base(cfg.ROMPath), filepath.Ext(cfg.ROMPath))
	s := &GameSession{
		title:    title,
		core:     core,
		platform: cfg.Platform,
		input:    cfg.Input,
		audioBuf: NewAudioBuffer(),
		tempDir:  tempDir,
	}

	pixelFormat := PixelFormat0RGB1555
	coreOptions := make(map[string]string)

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
				coreOptions[v.Key()] = v.DefaultValue()
			}
			return true
		case EnvironmentSetCoreOptions:
			for _, d := range GetCoreOptionDefinitions(data) {
				coreOptions[d.Key()] = d.DefaultValue()
			}
			return true
		case EnvironmentSetCoreOptionsIntl:
			for _, d := range GetCoreOptionsIntl(data) {
				coreOptions[d.Key()] = d.DefaultValue()
			}
			return true
		case EnvironmentGetVariable:
			v := GetVariable(data)
			if val, ok := coreOptions[v.Key()]; ok {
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
				ebiten.SetTPS(int(s.fps + 0.5))
			}
			return true
		case EnvironmentGetVariableUpdate:
			SetBool(data, false)
			return true
		case EnvironmentGetCoreOptionsVersion:
			SetUint(data, 1)
			return true
		case EnvironmentGetLogInterface:
			*(*uintptr)(data) = coreLogCallback
			return true
		}
		return false
	})

	core.SetVideoRefresh(func(data unsafe.Pointer, width, height, pitch int32) {
		if data == nil || width <= 0 || height <= 0 {
			return
		}
		s.latestFrame = s.videoConv.Convert(data, int(width), int(height), int(pitch), pixelFormat)
	})
	core.SetAudioSample(func(left, right int16) {
		s.audioBuf.WriteSamples([]int16{left, right})
	})
	core.SetAudioSampleBatch(func(buf []byte, frames int32) int32 {
		if len(buf) == 0 || frames <= 0 {
			return 0
		}
		samples := unsafe.Slice((*int16)(unsafe.Pointer(&buf[0])), int(frames)*2)
		s.audioBuf.WriteSamples(samples)
		return int32(len(buf))
	})
	core.SetInputPoll(func() {})
	core.SetInputState(func(port uint, device uint32, index, id uint) int16 {
		if s.input == nil || port != 0 || device != DeviceJoypad || id > 15 {
			return 0
		}
		if (s.input.State() & (1 << id)) != 0 {
			return 1
		}
		return 0
	})

	core.Init()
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

	return s, nil
}

// Run executes the emulation loop until the user exits or an error occurs.
func (s *GameSession) Run() error {
	defer func() {
		_ = s.Close()
	}()

	w, h := 640, 480
	if s.platform != nil {
		st := s.platform.State()
		if st.DisplayWidth > 0 && st.DisplayHeight > 0 {
			w, h = st.DisplayWidth, st.DisplayHeight
		}
	}

	ebiten.SetWindowTitle("Minime")
	ebiten.SetWindowSize(w, h)
	ebiten.SetWindowResizingMode(ebiten.WindowResizingModeEnabled)
	ebiten.SetTPS(int(s.fps + 0.5))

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
	s.pauseAudio()
	ebiten.SetTPS(60)
}

// Resume restores core TPS and audio playback after closing the menu.
func (s *GameSession) Resume() {
	if s.fps > 0 {
		ebiten.SetTPS(int(s.fps + 0.5))
	}
	s.resumeAudio()
}

func (s *GameSession) pauseAudio() {
	if s.audioPlayer != nil {
		s.audioPlayer.Pause()
	}
}

func (s *GameSession) resumeAudio() {
	if s.audioPlayer != nil {
		s.audioPlayer.Play()
	}
}

// Update implements ebiten.Game.
func (s *GameSession) Update() error {
	if ebiten.IsKeyPressed(ebiten.KeyEscape) {
		return ebiten.Termination
	}
	s.core.Run()
	return nil
}

// Draw implements ebiten.Game.
func (s *GameSession) Draw(screen *ebiten.Image) {
	s.renderer.Draw(screen, s.latestFrame, s.aspectRatio)
}

// Layout implements ebiten.Game.
func (s *GameSession) Layout(w, h int) (int, int) {
	if w <= 0 || h <= 0 {
		return 640, 480
	}
	return w, h
}

// Close gracefully releases session resources.
func (s *GameSession) Close() error {
	if s.audioPlayer != nil {
		s.audioPlayer.PauseAndStopReading()
	}
	if s.core != nil {
		s.core.UnloadGame()
		s.core.Deinit()
	}
	if s.tempDir != "" {
		_ = os.RemoveAll(s.tempDir)
	}
	return nil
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
