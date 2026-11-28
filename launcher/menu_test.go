package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSettingsPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".minime", "config", "settings.json")
	s1 := NewSettingsStore(path)

	on := true
	off := false
	s1.Update(func(cfg *Settings) {
		cfg.WiFiEnabled = &on
		cfg.BluetoothEnabled = &off
	})

	ps := NewPlatformService()
	defer func() { _ = ps.Close() }()
	ps.BindSettings(s1)
	ps.SetVolume(65)
	_ = ps.SetBrightness(7)

	s2 := NewSettingsStore(path)
	snap := s2.Snapshot()
	if snap.WiFiEnabled == nil || !*snap.WiFiEnabled {
		t.Fatalf("expected WiFiEnabled=true, got %v", snap.WiFiEnabled)
	}
	if snap.BluetoothEnabled == nil || *snap.BluetoothEnabled {
		t.Fatalf("expected BluetoothEnabled=false, got %v", snap.BluetoothEnabled)
	}
	if snap.Volume == nil || *snap.Volume != 65 {
		t.Fatalf("expected Volume=65, got %v", snap.Volume)
	}
	if snap.Brightness == nil || *snap.Brightness != 7 {
		t.Fatalf("expected Brightness=7, got %v", snap.Brightness)
	}

	ps2 := NewPlatformService()
	defer func() { _ = ps2.Close() }()
	ps2.BindSettings(s2)
	if ps2.Volume() != 65 || ps2.Brightness() != 7 {
		t.Fatalf("expected restored vol=65 bright=7, got %d/%d", ps2.Volume(), ps2.Brightness())
	}
}

func TestClassifyBTDevice(t *testing.T) {
	if got := classifyBTDevice(0x240404, "", nil); got != BTKindAudio {
		t.Errorf("expected BTKindAudio for audio class, got %v", got)
	}
	if got := classifyBTDevice(0x002508, "", nil); got != BTKindGamepad {
		t.Errorf("expected BTKindGamepad for gamepad class, got %v", got)
	}
	if got := classifyBTDevice(0, "audio-headset", nil); got != BTKindAudio {
		t.Errorf("expected BTKindAudio for icon, got %v", got)
	}
	if got := classifyBTDevice(0, "input-gaming", nil); got != BTKindGamepad {
		t.Errorf("expected BTKindGamepad for icon, got %v", got)
	}
	if got := classifyBTDevice(0, "", []string{"0000110b-0000-1000-8000-00805f9b34fb"}); got != BTKindAudio {
		t.Errorf("expected BTKindAudio for A2DP UUID, got %v", got)
	}
	if got := classifyBTDevice(0, "", []string{"00001812-0000-1000-8000-00805f9b34fb"}); got != BTKindGamepad {
		t.Errorf("expected BTKindGamepad for HOGP UUID, got %v", got)
	}
	if got := classifyBTDevice(0x5A020C, "phone", nil); got != BTKindUnknown {
		t.Errorf("expected BTKindUnknown for phone, got %v", got)
	}
}

func TestOSKCoversAllPrintableASCII(t *testing.T) {
	seen := make(map[rune]bool)
	for _, layer := range oskLayers {
		for _, row := range layer {
			for _, label := range row {
				switch label {
				case "BS", "SHF", "shf", "abc", "123", "OK":
					continue
				case "SPC":
					seen[' '] = true
				default:
					for _, r := range label {
						seen[r] = true
					}
				}
			}
		}
	}
	for r := rune(0x20); r <= 0x7E; r++ {
		if !seen[r] {
			t.Errorf("OSK missing printable ASCII char %q (%#x)", r, r)
		}
	}
}

func TestMenuContextSwitching(t *testing.T) {
	m := NewMenu(nil, nil, newStubWiFi(nil), newStubBluetooth(nil))

	m.Open(false, "")
	sysItems := m.mainItems()
	if len(sysItems) != 3 || sysItems[0].id != mainItemWiFi || sysItems[2].id != mainItemUpdate {
		t.Fatalf("unexpected in-system items: %+v", sysItems)
	}

	m.Open(true, "Super Mario")
	gameItems := m.mainItems()
	if len(gameItems) != 4 || gameItems[0].id != mainItemResume || gameItems[3].id != mainItemQuitGame {
		t.Fatalf("unexpected in-game items: %+v", gameItems)
	}

	m.cursor = 3
	if act := m.updateMain(1 << DeviceIDJoypadA); act != MenuActionQuitGame {
		t.Fatalf("expected MenuActionQuitGame, got %v", act)
	}
	if m.IsOpen() {
		t.Fatalf("expected menu to close on Quit Game")
	}
}

func TestCheckUpdateWithMockServer(t *testing.T) {
	root := t.TempDir()
	minimeDir := filepath.Join(root, ".minime")
	if err := os.MkdirAll(minimeDir, 0755); err != nil {
		t.Fatal(err)
	}

	localTime := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	manifest, _ := json.Marshal(Manifest{
		Board:        "h700",
		Release:      "testing",
		MinimeCommit: "abc123",
		Timestamp:    localTime.Format(time.RFC3339),
	})
	if err := os.WriteFile(filepath.Join(minimeDir, "manifest.json"), manifest, 0644); err != nil {
		t.Fatal(err)
	}

	var assetUpdated time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(githubRelease{
			Assets: []githubAsset{
				{
					Name:               "minime-alpine-h700.tar.zst",
					Size:               1024,
					UpdatedAt:          assetUpdated.Format(time.RFC3339),
					BrowserDownloadURL: "http://example.invalid/minime-alpine-h700.tar.zst",
				},
			},
		})
	}))
	defer srv.Close()

	assetUpdated = localTime.Add(5 * time.Minute)
	info, err := checkUpdateWithBase(context.Background(), root, srv.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !info.Available {
		t.Fatalf("expected update to be available")
	}

	assetUpdated = localTime
	info, err = checkUpdateWithBase(context.Background(), root, srv.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.Available {
		t.Fatalf("expected update not to be available")
	}
}
