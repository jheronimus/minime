package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"github.com/ebitengine/oto/v3"
	"github.com/hajimehoshi/ebiten/v2"
	"github.com/jheronimus/minime/launcher/libretro"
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
}

// GameSession coordinates execution of an active Libretro core and ROM.
type GameSession struct {
	core     *libretro.Core
	platform *PlatformService
	input    *InputService
	renderer FrameRenderer

	audioBuf    *AudioBuffer
	audioPlayer *oto.Player
	videoConv   VideoConverter

	fps         float64
	latestFrame Frame
}

// startLibretroCore loads a libretro core, binds environment/AV/input callbacks, and loads the ROM.
func startLibretroCore(
	corePath, systemDir, saveDir, romPath string,
	romData []byte,
	onVideo func(data unsafe.Pointer, width, height, pitch int, format uint32),
	onAudio func(samples []int16),
	onInput func(port, id uint32) int16,
) (*libretro.Core, libretro.SystemAVInfo, error) {
	core, err := libretro.Load(corePath)
	if err != nil {
		return nil, libretro.SystemAVInfo{}, fmt.Errorf("load core %s: %w", corePath, err)
	}

	pixelFormat := libretro.PixelFormat0RGB1555

	core.SetEnvironment(func(cmd uint32, data unsafe.Pointer) bool {
		if data == nil {
			return false
		}
		switch cmd {
		case libretro.EnvironmentSetPixelFormat:
			format := libretro.GetPixelFormat(data)
			if format <= libretro.PixelFormatRGB565 {
				pixelFormat = format
				return true
			}
		case libretro.EnvironmentGetCanDupe:
			libretro.SetBool(data, true)
			return true
		case libretro.EnvironmentGetSystemDirectory:
			libretro.SetString(data, systemDir)
			return true
		case libretro.EnvironmentGetSaveDirectory:
			libretro.SetString(data, saveDir)
			return true
		case libretro.EnvironmentGetVariableUpdate:
			libretro.SetBool(data, false)
			return true
		case libretro.EnvironmentGetCoreOptionsVersion:
			libretro.SetUint(data, 0)
			return true
		}
		return false
	})

	core.SetVideoRefresh(func(data unsafe.Pointer, width, height, pitch int32) {
		if onVideo == nil || data == nil || width <= 0 || height <= 0 {
			return
		}
		onVideo(data, int(width), int(height), int(pitch), pixelFormat)
	})
	core.SetAudioSample(func(left, right int16) {})
	core.SetAudioSampleBatch(func(buf []byte, frames int32) int32 {
		if onAudio == nil || len(buf) == 0 || frames <= 0 {
			return 0
		}
		samples := unsafe.Slice((*int16)(unsafe.Pointer(&buf[0])), int(frames)*2)
		onAudio(samples)
		return int32(len(buf))
	})
	core.SetInputPoll(func() {})
	core.SetInputState(func(port uint, device uint32, index, id uint) int16 {
		if onInput == nil || port != 0 || device != libretro.DeviceJoypad || id > 15 {
			return 0
		}
		return onInput(uint32(port), uint32(id))
	})

	core.Init()
	core.SetControllerPortDevice(0, libretro.DeviceJoypad)

	gi := libretro.GameInfo{
		Path: romPath,
		Size: int64(len(romData)),
	}
	if len(romData) > 0 {
		gi.Data = unsafe.Pointer(&romData[0])
	}
	if !core.LoadGame(gi) {
		core.Deinit()
		return nil, libretro.SystemAVInfo{}, fmt.Errorf("core failed to load game: %s", romPath)
	}

	return core, core.GetSystemAVInfo(), nil
}

// NewGameSession loads the core and ROM, binding all subsystems for execution.
func NewGameSession(cfg SessionConfig) (*GameSession, error) {
	romData, entryPath, err := loadROMFile(cfg.ROMPath)
	if err != nil {
		return nil, fmt.Errorf("read ROM %s: %w", cfg.ROMPath, err)
	}

	s := &GameSession{
		platform: cfg.Platform,
		input:    cfg.Input,
		audioBuf: NewAudioBuffer(),
	}

	core, av, err := startLibretroCore(
		cfg.CorePath,
		cfg.SystemDir,
		cfg.SaveDir,
		entryPath,
		romData,
		func(data unsafe.Pointer, width, height, pitch int, format uint32) {
			s.latestFrame = s.videoConv.Convert(data, width, height, pitch, format)
		},
		func(samples []int16) {
			s.audioBuf.WriteSamples(samples)
		},
		func(port, id uint32) int16 {
			if s.input != nil && (s.input.State()&(1<<id)) != 0 {
				return 1
			}
			return 0
		},
	)
	if err != nil {
		return nil, err
	}
	s.core = core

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

// Update implements ebiten.Game.
func (s *GameSession) Update() error {
	if ebiten.IsKeyPressed(ebiten.KeyEscape) {
		return ebiten.Termination
	}
	s.pollHotkeys()
	s.core.Run()
	return nil
}

// Draw implements ebiten.Game.
func (s *GameSession) Draw(screen *ebiten.Image) {
	s.renderer.Draw(screen, s.latestFrame)
}

// Layout implements ebiten.Game.
func (s *GameSession) Layout(w, h int) (int, int) {
	if w <= 0 || h <= 0 {
		return 640, 480
	}
	return w, h
}

func (s *GameSession) pollHotkeys() {
	if s.input == nil {
		return
	}

	select {
	case ev := <-s.input.Events():
		switch ev {
		case HotkeyVolumeUp:
			if s.platform != nil {
				s.platform.AdjustVolume(true)
				if runtime.GOOS != "linux" && s.audioPlayer != nil {
					s.audioPlayer.SetVolume(float64(s.platform.Volume()) / 100.0)
				}
			}
		case HotkeyVolumeDown:
			if s.platform != nil {
				s.platform.AdjustVolume(false)
				if runtime.GOOS != "linux" && s.audioPlayer != nil {
					s.audioPlayer.SetVolume(float64(s.platform.Volume()) / 100.0)
				}
			}
		case HotkeyBrightnessUp:
			if s.platform != nil {
				s.platform.AdjustBrightness(true)
			}
		case HotkeyBrightnessDown:
			if s.platform != nil {
				s.platform.AdjustBrightness(false)
			}
		case HotkeyPowerSuspend:
			if s.platform != nil {
				if s.audioPlayer != nil {
					s.audioPlayer.Pause()
				}
				_ = s.platform.Suspend()
				if s.audioPlayer != nil {
					s.audioPlayer.Play()
				}
			}
		}
	default:
	}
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
	return nil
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
