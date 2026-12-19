// Package platform reports what hardware the OS has attached and what goes
// where as a result.
//
// It is split by endpoint, not by feature: hdmi.go answers "what happens when a
// TV appears", jack.go answers the 3.5mm socket. The package imports nothing
// from the launcher and owns no shared output: the audio context and the render
// target belong to the domains that consume them.
package platform

import (
	"context"
	"slices"
	"time"
)

const Interval = time.Second

// State is the system as it is now: what is attached, and what follows from it.
type State struct {
	Jack           bool
	HDMI           bool
	BluetoothAudio bool
	Pads           []Pad
	Cards          []Card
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

// Loop applies the initial state, then calls onChange only when something
// changed, once per Interval, until ctx is done.
func Loop(ctx context.Context, onChange func(State)) {
	var prev State
	first := true
	for {
		next := probe()

		if first || changed(prev, next) {
			first = false
			onChange(next)
		}
		prev = next

		select {
		case <-ctx.Done():
			return
		case <-time.After(Interval):
		}
	}
}

func changed(a, b State) bool {
	if a.HDMI != b.HDMI || a.Jack != b.Jack || a.BluetoothAudio != b.BluetoothAudio {
		return true
	}
	return !slices.Equal(a.Pads, b.Pads) || !slices.Equal(a.Cards, b.Cards)
}

func probe() State {
	return State{
		Jack:           probeJack(),
		HDMI:           probeHDMI(),
		BluetoothAudio: probeBluetoothAudio(),
		Pads:           probePads(),
		Cards:          probeCards(),
	}
}
