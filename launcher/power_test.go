// power_test.go covers the power domain: the Li-ion voltage curve, the lid
// sleep policy and the low-battery countdown, all against fake hooks.
package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestLiionPercent(t *testing.T) {
	cases := []struct {
		uv   int
		want int
	}{
		{4200000, 100},
		{4100000, 100},
		{4020000, 90},
		{3950000, 80},
		{3800000, 50},
		{3700000, 30},
		{3550000, 10},
		{3450000, 5},
		{3300000, 1},
	}
	for _, c := range cases {
		if got := liionPercent(c.uv); got != c.want {
			t.Errorf("liionPercent(%d) = %d, want %d", c.uv, got, c.want)
		}
	}
}

// newTestPower builds a Power with recording hooks and no poll loop.
func newTestPower(t *testing.T, hdmi bool) (*Power, *int) {
	suspended := 0
	p := NewPower(PowerDeps{
		HDMIActive:     func() bool { return hdmi },
		FrozenPlayback: func(fn func()) { suspended++; fn() },
	})
	t.Cleanup(p.Close)
	return p, &suspended
}

func TestLidSleepPolicy(t *testing.T) {
	// A closed lid sleeps only when the panel is still the display.
	p, suspended := newTestPower(t, false)
	p.LidClosed(true)
	if *suspended != 1 {
		t.Fatalf("closed lid without HDMI: suspends = %d, want 1", *suspended)
	}

	// On HDMI the device keeps running on the TV.
	p, suspended = newTestPower(t, true)
	p.LidClosed(true)
	if *suspended != 0 {
		t.Fatalf("closed lid on HDMI: suspends = %d, want 0", *suspended)
	}

	// An opened lid never sleeps.
	p, suspended = newTestPower(t, false)
	p.LidClosed(false)
	if *suspended != 0 {
		t.Fatalf("opened lid: suspends = %d, want 0", *suspended)
	}
}

func TestLowBatterySequence(t *testing.T) {
	old := lowBatteryDeadline
	lowBatteryDeadline = 20 * time.Millisecond
	t.Cleanup(func() { lowBatteryDeadline = old })

	var banked, notified, poweredOff int
	var subtitle string
	p := NewPower(PowerDeps{
		OnMain:          func(fn func()) { fn() },
		BankState:       func() string { banked++; return "State saved to slot 1. Powering off..." },
		Notify:          func(o NoticeOptions) { notified++; subtitle = o.Subtitle },
		PowerOffRequest: func() { poweredOff++ },
	})
	defer p.Close()

	// A healthy battery never triggers.
	p.mu.Lock()
	p.battery = BatteryState{Percent: 50}
	p.mu.Unlock()
	p.checkLowBattery()
	if banked != 0 || notified != 0 || p.ShuttingDown() {
		t.Fatal("healthy battery triggered the low-battery sequence")
	}

	// A charging battery never triggers.
	p.mu.Lock()
	p.battery = BatteryState{Percent: 1, Charging: true}
	p.mu.Unlock()
	p.checkLowBattery()
	if banked != 0 || notified != 0 || p.ShuttingDown() {
		t.Fatal("charging battery triggered the low-battery sequence")
	}

	// A critically empty cell banks the session, shows the notice and arms
	// the countdown; a second pass while armed is a no-op.
	p.mu.Lock()
	p.battery = BatteryState{Percent: 1}
	p.mu.Unlock()
	p.checkLowBattery()
	if banked != 1 || notified != 1 || subtitle != "State saved to slot 1. Powering off..." {
		t.Fatalf("low battery: banked=%d notified=%d subtitle=%q", banked, notified, subtitle)
	}
	if !p.ShuttingDown() {
		t.Fatal("low battery did not arm the shutdown gate")
	}
	armed := p.lowBatteryAt.Load()
	p.checkLowBattery()
	if banked != 1 || notified != 1 || p.lowBatteryAt.Load() != armed {
		t.Fatal("armed countdown retriggered")
	}

	// The countdown fires exactly one power-off and clears the gate.
	waitFired := func(count int) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for poweredOff <= count && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
	}
	waitFired(0)
	if poweredOff != 1 || p.ShuttingDown() {
		t.Fatalf("deadline fire: poweredOff=%d gate=%v", poweredOff, p.ShuttingDown())
	}

	// A still-empty battery rearms and fires again.
	p.checkLowBattery()
	armed2 := p.lowBatteryAt.Load()
	if armed2 == 0 || armed2 == armed {
		t.Fatalf("rearm after fire: %d", armed2)
	}
	waitFired(1)
	if poweredOff != 2 {
		t.Fatalf("rearmed countdown fired %d times, want 2", poweredOff)
	}
}

func TestBrightnessClampAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".minime", "config", "settings.json")
	settings := NewSettingsStore(path)
	p := NewPower(PowerDeps{Settings: settings})
	defer p.Close()

	// Without a probed backlight the level clamps to the 1..max range.
	if err := p.SetBrightness(999); err != nil {
		t.Fatalf("SetBrightness: %v", err)
	}
	if got := p.Brightness(); got != p.MaxBrightness() {
		t.Fatalf("SetBrightness(999) = %d, want max %d", got, p.MaxBrightness())
	}
	if err := p.SetBrightness(0); err != nil {
		t.Fatalf("SetBrightness: %v", err)
	}
	if got := p.Brightness(); got != 1 {
		t.Fatalf("SetBrightness(0) = %d, want 1", got)
	}
	if snap := settings.Snapshot(); snap.Brightness == nil || *snap.Brightness != 1 {
		t.Fatalf("brightness not persisted: %v", snap.Brightness)
	}
}
