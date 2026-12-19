// link_test.go covers the link domain: transition wording (Wi-Fi connect,
// Bluetooth device diff), the scan policy, and the in-memory Wi-Fi/Bluetooth
// stubs that keep menu, scraper and link tests off a D-Bus daemon.
package platform

import (
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestWiFiNotice(t *testing.T) {
	// Crossing onto a network names it; dropping off names the old one.
	if n, ok := wifiNotice("", "Home-5G"); !ok || n.Title != "Wi-Fi connected" || n.Subtitle != "Home-5G" {
		t.Fatalf("connect = %+v ok=%v, want a connected notice for Home-5G", n, ok)
	}
	if n, ok := wifiNotice("Home-5G", ""); !ok || n.Title != "Wi-Fi disconnected" || n.Subtitle != "Home-5G" {
		t.Fatalf("disconnect = %+v ok=%v, want a disconnected notice for Home-5G", n, ok)
	}

	// Roaming between networks counts as one connect, not disconnect+connect.
	if n, ok := wifiNotice("Home-5G", "CoffeeShop"); !ok || n.Title != "Wi-Fi connected" {
		t.Fatalf("roam = %+v ok=%v, want a connected notice", n, ok)
	}

	// Unchanged state and boot from unknown never toast.
	if _, ok := wifiNotice("Home-5G", "Home-5G"); ok {
		t.Fatal("unchanged SSID toasted")
	}
	if _, ok := wifiNotice("", ""); ok {
		t.Fatal("empty-to-empty toasted")
	}
}

func TestBluetoothDeviceDiff(t *testing.T) {
	old := []BluetoothDevice{
		{Address: "aa", Name: "Pad", Kind: BTKindGamepad},
		{Address: "bb", Name: "Pods", Kind: BTKindAudio},
	}
	next := []BluetoothDevice{
		{Address: "bb", Name: "Pods", Kind: BTKindAudio},
		{Address: "cc", Name: "XM5", Kind: BTKindAudio},
	}

	added, removed := diffBluetoothDevices(old, next)
	if len(added) != 1 || added[0].Name != "XM5" {
		t.Fatalf("added = %+v, want XM5", added)
	}
	if len(removed) != 1 || removed[0].Name != "Pad" {
		t.Fatalf("removed = %+v, want Pad", removed)
	}

	// Devices without an address key by name.
	added, removed = diffBluetoothDevices(
		[]BluetoothDevice{{Name: "Pods", Kind: BTKindAudio}},
		[]BluetoothDevice{{Name: "Pods", Kind: BTKindAudio}},
	)
	if len(added)+len(removed) != 0 {
		t.Fatalf("name-keyed diff moved devices: added=%v removed=%v", added, removed)
	}
}

func TestBluetoothDeviceNotice(t *testing.T) {
	pods := BluetoothDevice{Address: "bb", Name: "Pods", Kind: BTKindAudio}
	pad := BluetoothDevice{Address: "aa", Name: "Pad", Kind: BTKindGamepad}

	n, ok := btDeviceNotice(true, pods)
	if !ok || n.Title != "Bluetooth connected" || n.Subtitle != "Pods · "+BTKindAudio.String() {
		t.Fatalf("audio connect = %+v ok=%v", n, ok)
	}
	n, ok = btDeviceNotice(false, pods)
	if !ok || n.Title != "Bluetooth disconnected" || n.Subtitle != "Pods" {
		t.Fatalf("audio disconnect = %+v ok=%v", n, ok)
	}

	// Gamepads get no toast: the controller event carries their player port.
	if _, ok := btDeviceNotice(true, pad); ok {
		t.Fatal("gamepad connect toasted")
	}
	if _, ok := btDeviceNotice(false, pad); ok {
		t.Fatal("gamepad disconnect toasted")
	}
}

// TestBluezPublishDeviceDiff runs the real refresh-side diff over synthetic snapshots and asserts exactly one worded notice per transition.
func TestBluezPublishDeviceDiff(t *testing.T) {
	var notices []Notice
	c := &bluezClient{notify: func(n Notice) { notices = append(notices, n) }}

	c.publishDeviceDiff([]BluetoothDevice{
		{Address: "bb", Name: "Pods", Kind: BTKindAudio, Connected: true},
	})
	if len(notices) != 1 || notices[0].Title != "Bluetooth connected" {
		t.Fatalf("first refresh = %+v, want one connected notice", notices)
	}

	// An unchanged refresh must not re-toast.
	notices = nil
	c.publishDeviceDiff([]BluetoothDevice{
		{Address: "bb", Name: "Pods", Kind: BTKindAudio, Connected: true},
	})
	if len(notices) != 0 {
		t.Fatalf("unchanged refresh toasted: %+v", notices)
	}

	// Disconnecting clears the toast; gamepads stay silent.
	notices = nil
	c.publishDeviceDiff([]BluetoothDevice{
		{Address: "aa", Name: "Pad", Kind: BTKindGamepad, Connected: true},
	})
	if len(notices) != 1 || notices[0].Title != "Bluetooth disconnected" || notices[0].Subtitle != "Pods" {
		t.Fatalf("device swap = %+v, want one disconnected notice for Pods", notices)
	}
	if !reflect.DeepEqual(c.prevConnected, []BluetoothDevice{{Address: "aa", Name: "Pad", Kind: BTKindGamepad, Connected: true}}) {
		t.Fatalf("prevConnected not updated: %+v", c.prevConnected)
	}
}

// scanCountWiFi counts background scans issued by the page policy.
type scanCountWiFi struct {
	state WiFiState
	scans atomic.Int64
}

func (s *scanCountWiFi) State() WiFiState                    { return s.state }
func (s *scanCountWiFi) SetPowered(bool) error               { return nil }
func (s *scanCountWiFi) SetPoweredAsync(bool)                {}
func (s *scanCountWiFi) Scan() error                         { return nil }
func (s *scanCountWiFi) ScanAsync()                          { s.scans.Add(1) }
func (s *scanCountWiFi) PrewarmScan()                        {}
func (s *scanCountWiFi) Connect(WiFiNetwork, string) error   { return nil }
func (s *scanCountWiFi) ForgetNetwork(dbus.ObjectPath) error { return nil }
func (s *scanCountWiFi) DropNetwork(dbus.ObjectPath)         {}
func (s *scanCountWiFi) Close() error                        { return nil }

func TestWiFiScanPolicy(t *testing.T) {
	w := &scanCountWiFi{state: WiFiState{Available: true, Powered: true}}

	// A nil backend never scans.
	var p WiFiScanPolicy
	p.Tick(nil)

	// The first tick scans immediately and arms the next interval.
	p.Reset()
	p.Tick(w)
	if w.scans.Load() != 1 {
		t.Fatalf("first tick scans = %d, want 1", w.scans.Load())
	}

	// A tick inside the interval is throttled.
	p.Tick(w)
	if w.scans.Load() != 1 {
		t.Fatalf("throttled tick scans = %d, want 1", w.scans.Load())
	}

	// After the interval elapses the next tick scans and doubles the interval
	// again (5s -> 10s on the first scan, 10s -> 20s here).
	p.last = time.Now().Add(-11 * time.Second)
	p.Tick(w)
	if w.scans.Load() != 2 || p.interval != 20*time.Second {
		t.Fatalf("second scan: scans=%d interval=%v, want 2/20s", w.scans.Load(), p.interval)
	}

	// The backoff caps at 30s.
	for range 5 {
		p.last = time.Now().Add(-time.Hour)
		p.Tick(w)
	}
	if p.interval != 30*time.Second {
		t.Fatalf("backoff cap interval = %v, want 30s", p.interval)
	}

	// A radio that is busy scanning or connecting never scans.
	w.state.Scanning = true
	p.last = time.Now().Add(-time.Hour)
	p.Tick(w)
	if w.scans.Load() != 7 {
		t.Fatalf("scanning radio scans = %d, want 7", w.scans.Load())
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
