// power_test.go covers the power domain: the Li-ion voltage curve, the lid
// sleep policy and the low-battery countdown, all against fake hooks.
package platform

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

	// The countdown fires on its own goroutine, so the consumer hooks and the
	// test's reads share one mutex.
	var mu sync.Mutex
	var banked, notified, poweredOff int
	var subtitle string
	snapshot := func() (int, int, int, string) {
		mu.Lock()
		defer mu.Unlock()
		return banked, notified, poweredOff, subtitle
	}
	p := NewPower(PowerDeps{
		OnMain:          func(fn func()) { fn() },
		BankState:       func() string { mu.Lock(); banked++; mu.Unlock(); return "State saved to slot 1. Powering off..." },
		Notify:          func(o Notice) { mu.Lock(); notified++; subtitle = o.Subtitle; mu.Unlock() },
		PowerOffRequest: func() { mu.Lock(); poweredOff++; mu.Unlock() },
	})
	defer p.Close()

	// A healthy battery never triggers.
	p.mu.Lock()
	p.battery = BatteryState{Percent: 50}
	p.mu.Unlock()
	p.checkLowBattery()
	if b, n, off, _ := snapshot(); b != 0 || n != 0 || off != 0 || p.ShuttingDown() {
		t.Fatal("healthy battery triggered the low-battery sequence")
	}

	// A charging battery never triggers.
	p.mu.Lock()
	p.battery = BatteryState{Percent: 1, Charging: true}
	p.mu.Unlock()
	p.checkLowBattery()
	if b, n, off, _ := snapshot(); b != 0 || n != 0 || off != 0 || p.ShuttingDown() {
		t.Fatal("charging battery triggered the low-battery sequence")
	}

	// A critically empty cell banks the session, shows the notice and arms
	// the countdown; a second pass while armed is a no-op.
	p.mu.Lock()
	p.battery = BatteryState{Percent: 1}
	p.mu.Unlock()
	p.checkLowBattery()
	b, n, _, sub := snapshot()
	if b != 1 || n != 1 || sub != "State saved to slot 1. Powering off..." {
		t.Fatalf("low battery: banked=%d notified=%d subtitle=%q", b, n, sub)
	}
	if !p.ShuttingDown() {
		t.Fatal("low battery did not arm the shutdown gate")
	}
	armed := p.lowBatteryAt.Load()
	p.checkLowBattery()
	if b, n, _, _ := snapshot(); b != 1 || n != 1 || p.lowBatteryAt.Load() != armed {
		t.Fatal("armed countdown retriggered")
	}

	// The countdown fires exactly one power-off and clears the gate.
	waitFired := func(count int) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for {
			_, _, off, _ := snapshot()
			if off > count || !time.Now().Before(deadline) {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	waitFired(0)
	if _, _, off, _ := snapshot(); off != 1 || p.ShuttingDown() {
		t.Fatalf("deadline fire: poweredOff=%d gate=%v", off, p.ShuttingDown())
	}

	// A still-empty battery rearms and fires again.
	p.checkLowBattery()
	armed2 := p.lowBatteryAt.Load()
	if armed2 == 0 || armed2 == armed {
		t.Fatalf("rearm after fire: %d", armed2)
	}
	waitFired(1)
	if _, _, off, _ := snapshot(); off != 2 {
		t.Fatalf("rearmed countdown fired %d times, want 2", off)
	}
}

// fakeWake lets a test drive the RTC alarm instead of the real sysfs files.
type fakeWake struct {
	armed  string // "" once the alarm has fired or was never set
	err    error  // armWakeAlarm failure
	window time.Duration
}

// installWake points the power domain at the fake alarm and restores it when
// the test ends. The returned fake records what was armed.
func installWake(t *testing.T) *fakeWake {
	t.Helper()
	f := &fakeWake{}
	oldArm, oldPending, oldClear := armWakeAlarm, wakeAlarmPending, clearWakeAlarm
	armWakeAlarm = func(w time.Duration) error {
		if f.err != nil {
			return f.err
		}
		f.window, f.armed = w, "armed"
		return nil
	}
	wakeAlarmPending = func() bool { return f.armed != "" }
	clearWakeAlarm = func() { f.armed = "" }
	t.Cleanup(func() { armWakeAlarm, wakeAlarmPending, clearWakeAlarm = oldArm, oldPending, oldClear })
	return f
}

// TestIdleTimers pins the Power page timers: the shorter of the two limits
// fires first, and both count from the last input.
func TestIdleTimers(t *testing.T) {
	installWake(t)
	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	slept, poweredOff := 0, 0
	hdmi := false
	p := NewPower(PowerDeps{
		Settings:        settings,
		HDMIActive:      func() bool { return hdmi },
		FrozenPlayback:  func(fn func()) { slept++; fn() },
		PowerOffRequest: func() { poweredOff++ },
	})
	defer p.Close()

	// No timers stored: nothing arms, however stale the activity stamp.
	p.lastActivity.Store(time.Now().Add(-time.Hour).UnixNano())
	p.tickIdle()
	if slept != 0 || poweredOff != 0 || p.idleAt.Load() != 0 {
		t.Fatalf("idle without timers: slept=%d off=%d at=%d", slept, poweredOff, p.idleAt.Load())
	}

	set := func(sleep, shutdown int) {
		t.Helper()
		if err := settings.Update(func(s *Settings) {
			s.Power = PowerConfig{AutoSleep: sleep, AutoShutdown: shutdown}
		}); err != nil {
			t.Fatal(err)
		}
	}

	// A sleep limit shorter than the shutdown limit sleeps first.
	set(1, 5)
	p.TouchActivity()
	p.tickIdle()
	if slept != 0 || poweredOff != 0 || p.idleAt.Load() == 0 {
		t.Fatalf("recent input: slept=%d off=%d at=%d", slept, poweredOff, p.idleAt.Load())
	}
	p.lastActivity.Store(time.Now().Add(-2 * time.Minute).UnixNano())
	p.tickIdle()
	if slept != 1 || poweredOff != 0 {
		t.Fatalf("past the sleep limit: slept=%d off=%d", slept, poweredOff)
	}

	// With sleep off, the shutdown limit is the one that fires, and it banks
	// the session first.
	set(0, 1)
	p.lastActivity.Store(time.Now().Add(-2 * time.Minute).UnixNano())
	p.tickIdle()
	if poweredOff != 1 || slept != 1 {
		t.Fatalf("past the shutdown limit: slept=%d off=%d", slept, poweredOff)
	}
	// Firing resets the clock so the next input re-arms it.
	if stamp := p.lastActivity.Load(); stamp != 0 {
		t.Fatalf("activity stamp survived the fire: %d", stamp)
	}

	// The HDMI exemption stands the timers down while a TV is attached, and
	// only while the user wants it to.
	p.TouchActivity()
	hdmi = true
	if _, armed := p.IdleTimers().idleLimit(); armed {
		t.Fatal("idle timers must stand down on HDMI by default")
	}
	if err := settings.Update(func(s *Settings) { s.Power.IgnoreHDMI = new(false) }); err != nil {
		t.Fatal(err)
	}
	if _, armed := p.IdleTimers().idleLimit(); !armed {
		t.Fatal("idle timers must run on HDMI when the exemption is off")
	}
	hdmi = false
	if _, armed := p.IdleTimers().idleLimit(); !armed {
		t.Fatal("idle timers must run off HDMI")
	}
}

// TestSleepChainsShutdown pins the smart shutdown: on its own it is an idle
// power-off, and behind an auto-sleep it is a window armed on the RTC and
// decided when the device comes back.
func TestSleepChainsShutdown(t *testing.T) {
	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	var mu sync.Mutex
	poweredOff := 0
	notified := ""
	p := NewPower(PowerDeps{
		Settings:        settings,
		OnMain:          func(fn func()) { fn() },
		FrozenPlayback:  func(fn func()) { fn() },
		PowerOffRequest: func() { mu.Lock(); poweredOff++; mu.Unlock() },
		Notify:          func(o Notice) { mu.Lock(); notified = o.Title; mu.Unlock() },
	})
	defer p.Close()
	count := func() (int, string) {
		mu.Lock()
		defer mu.Unlock()
		return poweredOff, notified
	}
	set := func(sleep, shutdown int) {
		t.Helper()
		if err := settings.Update(func(s *Settings) {
			s.Power.AutoSleep, s.Power.AutoShutdown = sleep, shutdown
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Alarm armed, a button woke the device before it fired: the sleep is over
	// and so is its window, so nothing powers off.
	wake := installWake(t)
	set(1, 5)
	p.Sleep()
	if wake.window != 5*time.Minute {
		t.Fatalf("armed %v, want the 5 minute shutdown window", wake.window)
	}
	if off, _ := count(); off != 0 {
		t.Fatalf("early wake powered off (%d)", off)
	}
	if wake.armed != "" {
		t.Fatal("the alarm was not cleared after an early wake")
	}

	// The alarm fired and woke the device: that is the shutdown. The fake
	// consumes the alarm while the device is suspended, as the RTC would.
	wake = installWake(t)
	p.deps.FrozenPlayback = func(fn func()) { fn(); wake.armed = "" }
	p.Sleep()
	if off, title := count(); off != 1 || title != "Sleeping" {
		t.Fatalf("alarm wake: off=%d title=%q", off, title)
	}
	p.deps.FrozenPlayback = func(fn func()) { fn() }

	// Manual sleep is exempt by default: no alarm, no shutdown.
	wake = installWake(t)
	p.Suspend()
	if wake.window != 0 {
		t.Fatalf("manual sleep armed a %v window with the exemption on", wake.window)
	}
	// With "Power off after any sleep" on, a manual sleep arms the same window.
	if err := settings.Update(func(s *Settings) { s.Power.PowerOffAnySleep = new(true) }); err != nil {
		t.Fatal(err)
	}
	p.Suspend()
	if wake.window != 5*time.Minute {
		t.Fatalf("manual sleep armed %v, want 5m", wake.window)
	}

	// No auto sleep: the shutdown is an idle power-off and never arms the RTC.
	wake = installWake(t)
	set(0, 5)
	p.TouchActivity()
	p.lastActivity.Store(time.Now().Add(-6 * time.Minute).UnixNano())
	p.tickIdle()
	if off, _ := count(); off != 2 {
		t.Fatalf("idle shutdown: off=%d, want 2", off)
	}
	if wake.window != 0 {
		t.Fatalf("idle shutdown armed a %v alarm", wake.window)
	}

	// A device that cannot arm its alarm still sleeps; it just cannot chain.
	wake = installWake(t)
	wake.err = errors.New("no rtc")
	p.Sleep()
	if off, _ := count(); off != 2 {
		t.Fatalf("unarmed sleep powered off (%d)", off)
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

// fakeBacklight writes a backlight device tree and points the probe at it.
func fakeBacklight(t *testing.T, current, maxLevel int) string {
	t.Helper()
	root := t.TempDir()
	// probeBacklight treats every glob match as a device directory and reads
	// the attributes beneath it, so the fake mirrors that shape.
	dir := filepath.Join(root, "backlight0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, val string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(val+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("brightness", strconv.Itoa(current))
	write("max_brightness", strconv.Itoa(maxLevel))

	old := backlightGlob
	backlightGlob = filepath.Join(root, "*")
	t.Cleanup(func() { backlightGlob = old })
	return filepath.Join(dir, "brightness")
}

// TestBrightnessRestoreSurvivesProbe pins the boot ordering: the probe runs
// first so its maximum and current level are known, and the saved level is
// restored over them. Restoring first meant the probe overwrote the restored
// value with the kernel's default, so the in-memory level disagreed with the
// backlight and the next brightness key stepped from the wrong base.
func TestBrightnessRestoreSurvivesProbe(t *testing.T) {
	path := fakeBacklight(t, 30, 255)
	settings := NewSettingsStore(filepath.Join(t.TempDir(), ".minime", "config", "settings.json"))
	if err := settings.Update(func(s *Settings) { s.Brightness = new(200) }); err != nil {
		t.Fatal(err)
	}

	p := NewPower(PowerDeps{Settings: settings})
	defer p.Close()

	if got := p.MaxBrightness(); got != 255 {
		t.Fatalf("MaxBrightness = %d, want the probed 255", got)
	}
	if got := p.Brightness(); got != 200 {
		t.Fatalf("Brightness = %d, want the restored 200, not the probed 30", got)
	}
	// The saved level must also have reached the device.
	if data, err := os.ReadFile(path); err != nil || strings.TrimSpace(string(data)) != "200" {
		t.Fatalf("backlight file = %q, %v; want 200", data, err)
	}
}

// TestBrightnessPillOnlyOnChange pins the rule shared with volume: holding the
// key at either end of the range must not flash a pill for a level that did
// not move.
func TestBrightnessPillOnlyOnChange(t *testing.T) {
	fakeBacklight(t, 10, 10)
	var shown []int
	p := NewPower(PowerDeps{Notify: func(o Notice) { shown = append(shown, o.Value) }})
	defer p.Close()

	_ = p.SetBrightness(10) // already at max
	p.AdjustBrightness(true)
	if len(shown) != 0 {
		t.Fatalf("pill shown at the ceiling: %v", shown)
	}

	_ = p.SetBrightness(1) // already at the floor
	p.AdjustBrightness(false)
	if len(shown) != 0 {
		t.Fatalf("pill shown at the floor: %v", shown)
	}

	// A real move shows exactly one pill carrying the new level.
	p.AdjustBrightness(true)
	if len(shown) != 1 || shown[0] != 2 {
		t.Fatalf("pill shown for %v, want exactly [2]", shown)
	}
}
