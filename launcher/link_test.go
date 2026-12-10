// link_test.go covers the link domain's transition wording: the Wi-Fi
// connected boundary and the Bluetooth device diff, both pure functions.
package main

import (
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestWiFiNotice(t *testing.T) {
	// Crossing onto a network names it; dropping off names the old one.
	if n, ok := wifiNotice("", "Home-5G"); !ok || n.Title != "Wi-Fi Connected" || n.Subtitle != "Home-5G" {
		t.Fatalf("connect = %+v ok=%v, want a connected notice for Home-5G", n, ok)
	}
	if n, ok := wifiNotice("Home-5G", ""); !ok || n.Title != "Wi-Fi Disconnected" || n.Subtitle != "Home-5G" {
		t.Fatalf("disconnect = %+v ok=%v, want a disconnected notice for Home-5G", n, ok)
	}

	// Roaming between networks counts as one connect, not disconnect+connect.
	if n, ok := wifiNotice("Home-5G", "CoffeeShop"); !ok || n.Title != "Wi-Fi Connected" {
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
	if !ok || n.Title != "Bluetooth Connected" || n.Subtitle != "Pods · "+BTKindAudio.String() {
		t.Fatalf("audio connect = %+v ok=%v", n, ok)
	}
	n, ok = btDeviceNotice(false, pods)
	if !ok || n.Title != "Bluetooth Disconnected" || n.Subtitle != "Pods" {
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

// TestBluezPublishDeviceDiff runs the real refresh-side diff over synthetic
// snapshots and asserts exactly one worded notice per transition.
func TestBluezPublishDeviceDiff(t *testing.T) {
	var notices []NoticeOptions
	c := &bluezClient{notify: func(n NoticeOptions) { notices = append(notices, n) }}

	c.publishDeviceDiff([]BluetoothDevice{
		{Address: "bb", Name: "Pods", Kind: BTKindAudio, Connected: true},
	})
	if len(notices) != 1 || notices[0].Title != "Bluetooth Connected" {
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
	if len(notices) != 1 || notices[0].Title != "Bluetooth Disconnected" || notices[0].Subtitle != "Pods" {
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
