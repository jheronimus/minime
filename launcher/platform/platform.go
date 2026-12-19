// Package platform reports what hardware the OS has attached and resolves it
// into routes.
//
// It is split by endpoint, not by feature: hdmi.go answers "what happens when a
// TV appears", jack.go answers the 3.5mm socket. The package imports nothing
// from the launcher and owns no shared output: the audio context and the render
// target belong to the domains that consume them.
package platform

import (
	"context"
	"time"
)

const Interval = time.Second

type Presence struct {
	Jack           bool
	HDMI           bool
	BluetoothAudio bool
	Pads           []Pad
	Cards          []Card
	WiFi           bool
	Bluetooth      bool
}

type Pad struct {
	Device string
	Name   string
}

type Card struct {
	Root   string
	Device string
	Data   bool
}

// Loop applies the initial state, then calls onChange only when a route or an
// endpoint set changed, once per Interval, until ctx is done.
func Loop(ctx context.Context, onChange func(Routes)) {
	var prev Presence
	first := true
	for {
		next := probe()

		if first || changed(prev, next) {
			first = false
			onChange(resolve(next))
		}
		prev = next

		select {
		case <-ctx.Done():
			return
		case <-time.After(Interval):
		}
	}
}

func changed(a, b Presence) bool {
	if a.HDMI != b.HDMI || a.Jack != b.Jack || a.BluetoothAudio != b.BluetoothAudio {
		return true
	}
	if a.WiFi != b.WiFi || a.Bluetooth != b.Bluetooth {
		return true
	}
	return !samePads(a.Pads, b.Pads) || !sameCards(a.Cards, b.Cards)
}

func probe() Presence {
	return Presence{
		Jack:           probeJack(),
		HDMI:           probeHDMI(),
		BluetoothAudio: probeBluetoothAudio(),
		Pads:           probePads(),
		Cards:          probeCards(),
		WiFi:           probeWiFi(),
		Bluetooth:      probeBluetooth(),
	}
}

func samePads(a, b []Pad) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Device != b[i].Device {
			return false
		}
	}
	return true
}

func sameCards(a, b []Card) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Device != b[i].Device || a[i].Data != b[i].Data {
			return false
		}
	}
	return true
}
