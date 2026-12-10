// link_test.go covers the link domain's transition wording: the Wi-Fi
// connected boundary and the Bluetooth device diff, both pure functions.
package main

import (
	"reflect"
	"testing"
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
