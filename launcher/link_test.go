// link_test.go covers the link domain: transition wording (Wi-Fi connect,
// Bluetooth device diff), the scan policy, and the in-memory Wi-Fi/Bluetooth
// stubs that keep menu, scraper and link tests off a D-Bus daemon.
package main

import (
	"errors"
	"reflect"
	"slices"
	"sync"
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
	var notices []NoticeOptions
	c := &bluezClient{notify: func(n NoticeOptions) { notices = append(notices, n) }}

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
	*stubWiFi
	scans atomic.Int64
}

func (s *scanCountWiFi) ScanAsync() { s.scans.Add(1) }

func TestWiFiScanPolicy(t *testing.T) {
	w := &scanCountWiFi{stubWiFi: newStubWiFi()}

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
	w.mu.Lock()
	w.state.Scanning = true
	w.mu.Unlock()
	p.last = time.Now().Add(-time.Hour)
	p.Tick(w)
	if w.scans.Load() != 7 {
		t.Fatalf("scanning radio scans = %d, want 7", w.scans.Load())
	}
}

// Test stubs for the link backends: deterministic in-memory Wi-Fi and
// Bluetooth state so menu, scraper and link tests never need a D-Bus daemon.

type stubWiFi struct {
	mu    sync.RWMutex
	state WiFiState
}

func newStubWiFi() *stubWiFi {
	s := &stubWiFi{
		state: WiFiState{
			Available: true,
			Powered:   true,
		},
	}
	s.seedNetworks()
	return s
}

func (s *stubWiFi) seedNetworks() {
	s.state.Networks = []WiFiNetwork{
		{Path: "/net/1", SSID: "Home-5G", Type: "psk", Signal: -4500, Connected: true, Known: true},
		{Path: "/net/2", SSID: "CoffeeShop", Type: "open", Signal: -6200},
		{Path: "/net/3", SSID: "GuestNet", Type: "psk", Signal: -7400},
	}
	s.state.ConnectedSSID = "Home-5G"
}

func (s *stubWiFi) State() WiFiState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.state
	out.Networks = slices.Clone(s.state.Networks)
	return out
}

func (s *stubWiFi) SetPowered(on bool) error {
	s.mu.Lock()
	s.state.Powered = on
	if !on {
		s.state.ConnectedSSID = ""
		s.state.Networks = nil
	} else if len(s.state.Networks) == 0 {
		s.seedNetworks()
	}
	s.mu.Unlock()
	return nil
}

func (s *stubWiFi) Scan() error { return nil }

// ScanAsync is a no-op: the stub has no background scanning.
func (s *stubWiFi) ScanAsync() {}

// SetPoweredAsync applies synchronously so tests stay deterministic.
func (s *stubWiFi) SetPoweredAsync(on bool) { _ = s.SetPowered(on) }

func (s *stubWiFi) PrewarmScan() {}

func (s *stubWiFi) Connect(net WiFiNetwork, passphrase string) error {
	if net.Type != "open" && !net.Known && passphrase == "" {
		return ErrPassphraseRequired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Networks {
		if s.state.Networks[i].Path == net.Path {
			s.state.Networks[i].Connected = true
			s.state.Networks[i].Known = true
			s.state.ConnectedSSID = net.SSID
		} else {
			s.state.Networks[i].Connected = false
		}
	}
	return nil
}

func (s *stubWiFi) DropNetwork(path dbus.ObjectPath) {
	s.mu.Lock()
	s.state.Networks = slices.DeleteFunc(s.state.Networks, func(n WiFiNetwork) bool {
		return n.Path == path
	})
	s.mu.Unlock()
}

func (s *stubWiFi) ForgetNetwork(path dbus.ObjectPath) error {
	s.mu.Lock()
	for i := range s.state.Networks {
		if s.state.Networks[i].Path == path {
			s.state.Networks[i].Known = false
			if s.state.Networks[i].Connected {
				s.state.Networks[i].Connected = false
				s.state.ConnectedSSID = ""
			}
		}
	}
	s.mu.Unlock()
	return nil
}

func (s *stubWiFi) Close() error { return nil }

type stubBluetooth struct {
	mu    sync.RWMutex
	state BluetoothState
}

func newStubBluetooth() *stubBluetooth {
	s := &stubBluetooth{
		state: BluetoothState{
			Available: true,
			Powered:   true,
		},
	}
	s.seedDevices()
	return s
}

func (s *stubBluetooth) seedDevices() {
	s.state.Devices = []BluetoothDevice{
		{Path: "/bt/1", Address: "AA:BB:CC:11:22:33", Name: "8BitDo Pro 2", Kind: BTKindGamepad, Paired: true, Connected: true},
		{Path: "/bt/2", Address: "AA:BB:CC:44:55:66", Name: "AirPods Pro", Kind: BTKindAudio, Paired: true},
		{Path: "/bt/3", Address: "AA:BB:CC:77:88:99", Name: "Sony WH-1000XM5", Kind: BTKindAudio},
	}
}

func (s *stubBluetooth) State() BluetoothState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.state
	out.Devices = slices.Clone(s.state.Devices)
	return out
}

func (s *stubBluetooth) SetPowered(on bool) error {
	s.mu.Lock()
	s.state.Powered = on
	if !on {
		s.state.Discovering = false
		for i := range s.state.Devices {
			s.state.Devices[i].Connected = false
		}
	} else if len(s.state.Devices) == 0 {
		s.seedDevices()
	}
	s.mu.Unlock()
	return nil
}

func (s *stubBluetooth) StartDiscovery() error {
	s.mu.Lock()
	if s.state.Powered {
		s.state.Discovering = true
	}
	s.mu.Unlock()
	return nil
}

func (s *stubBluetooth) StopDiscovery() error {
	s.mu.Lock()
	s.state.Discovering = false
	s.mu.Unlock()
	return nil
}

// StartDiscoveryAsync is a no-op: the stub has no background discovery.
func (s *stubBluetooth) StartDiscoveryAsync() {}

// StopDiscoveryAsync is a no-op: the stub has no background discovery.
func (s *stubBluetooth) StopDiscoveryAsync() {}

// SetPoweredAsync applies synchronously so tests stay deterministic.
func (s *stubBluetooth) SetPoweredAsync(on bool) { _ = s.SetPowered(on) }

func (s *stubBluetooth) Connect(path dbus.ObjectPath) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Devices {
		if s.state.Devices[i].Path == path {
			s.state.Devices[i].Paired = true
			s.state.Devices[i].Connected = true
			return nil
		}
	}
	return errors.New("device not found")
}

func (s *stubBluetooth) Disconnect(path dbus.ObjectPath) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Devices {
		if s.state.Devices[i].Path == path {
			s.state.Devices[i].Connected = false
			return nil
		}
	}
	return nil
}

func (s *stubBluetooth) DropDevice(path dbus.ObjectPath) {
	s.mu.Lock()
	s.state.Devices = slices.DeleteFunc(s.state.Devices, func(d BluetoothDevice) bool {
		return d.Path == path
	})
	s.mu.Unlock()
}

func (s *stubBluetooth) Unpair(path dbus.ObjectPath) error {
	s.DropDevice(path)
	return nil
}

func (s *stubBluetooth) Close() error { return nil }
