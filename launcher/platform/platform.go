// Package platform reports the device as it is: what is attached, what the user
// chose, and where the picture and the sound go.
//
// It is split by endpoint, not by feature: hdmi.go answers "what happens when a
// TV appears", jack.go answers the 3.5mm socket. The package imports nothing
// from the launcher and owns no output device: the audio context and the render
// target belong to the domains that consume them.
package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

const interval = time.Second

// Route is where the picture or the sound goes. The prefixes keep the two lists
// apart: video and audio both have an "hdmi" destination, and a bare string
// would make them indistinguishable in a log.
type Route string

const (
	AudioSpeakers   Route = "audio/speakers"
	AudioHeadphones Route = "audio/headphones"
	AudioBluetooth  Route = "audio/bluetooth"
	AudioHDMI       Route = "audio/hdmi"
	VideoPanel      Route = "video/panel"
	VideoHDMI       Route = "video/hdmi"
)

type Card struct {
	Root   string
	Device string
	Data   bool
}

type Pad struct {
	Device string
	Name   string
}

// Platform is the device as it is now. It is one record because every field
// describes the same device, so the field-count rule does not apply here.
//
// Only the first four fields persist. Everything below them is re-read from the
// OS and re-derived on every refresh, and never written to the settings file.
type Platform struct {
	Brightness int  `json:"brightness"`
	Volume     int  `json:"volume"`
	WiFi       bool `json:"wifi"`
	Bluetooth  bool `json:"bluetooth"`

	HDMI           bool   `json:"-"`
	Headphones     bool   `json:"-"`
	BluetoothAudio bool   `json:"-"`
	Charger        bool   `json:"-"`
	Battery        int    `json:"-"`
	Storage        []Card `json:"-"`
	Controls       []Pad  `json:"-"`

	Audio Route `json:"-"`
	Video Route `json:"-"`
}

// Load reads the persisted preferences. A missing file is a first boot, not an
// error; a corrupt file is an error, so the caller can decide to start over.
func Load(path string) (*Platform, error) {
	p := &Platform{Brightness: 60, Volume: 50}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, fmt.Errorf("platform: read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, p); err != nil {
		return p, fmt.Errorf("platform: parse %s: %w", path, err)
	}
	return p, nil
}

// Save writes the preferences through a temporary file, so a power loss leaves
// either the old file or the new one.
func (p *Platform) Save(path string) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("platform: encode: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("platform: create %s: %w", filepath.Dir(path), err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("platform: write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("platform: rename %s: %w", path, err)
	}
	return nil
}

// Refresh re-reads the endpoints, re-derives both routes, and reports whether
// anything a caller acts on changed. It is called from the frame loop, so it
// takes no lock and runs on one goroutine.
func (p *Platform) Refresh() bool {
	prev := *p
	p.HDMI = probeHDMI()
	p.Headphones = probeJack()
	p.BluetoothAudio = probeBluetoothAudio()
	p.Charger = probeCharger()
	p.Battery = probeBattery()
	p.Storage = probeCards()
	p.Controls = probePads()
	p.Audio = resolveAudio(p)
	p.Video = resolveVideo(p)

	return prev.Audio != p.Audio || prev.Video != p.Video ||
		prev.HDMI != p.HDMI || prev.Headphones != p.Headphones ||
		prev.Charger != p.Charger || prev.Battery != p.Battery ||
		!slices.Equal(prev.Storage, p.Storage) || !slices.Equal(prev.Controls, p.Controls)
}

// Loop refreshes the device twice a second until ctx is done, and calls onChange
// only when something changed. The frame loop may call Refresh itself instead.
func Loop(ctx context.Context, p *Platform, onChange func()) {
	for {
		if p.Refresh() {
			onChange()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// resolveAudio keeps the order the rules require: wired headphones are
// deliberate and win, then Bluetooth, and the speakers are unreachable while a
// TV is connected.
func resolveAudio(p *Platform) Route {
	switch {
	case p.Headphones:
		return AudioHeadphones
	case p.BluetoothAudio:
		return AudioBluetooth
	case p.HDMI:
		return AudioHDMI
	default:
		return AudioSpeakers
	}
}

// resolveVideo is a boot-time answer: Ebiten's GBM backend has no runtime output
// switch, so a change here means re-exec, not a redraw.
func resolveVideo(p *Platform) Route {
	if p.HDMI {
		return VideoHDMI
	}
	return VideoPanel
}

func readTrimmed(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(trimSpace(data)), nil
}

func trimSpace(data []byte) []byte {
	for len(data) > 0 && (data[len(data)-1] == '\n' || data[len(data)-1] == ' ' || data[len(data)-1] == '\t') {
		data = data[:len(data)-1]
	}
	return data
}

func atoi(data []byte) (int, bool) {
	n, err := strconv.Atoi(string(trimSpace(data)))
	return n, err == nil
}
