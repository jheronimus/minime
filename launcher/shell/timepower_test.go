package shell

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/platform/platformtest"
)

// newSettingsMenu builds a launcher menu backed by a real settings store.
func newSettingsMenu(t *testing.T) (*Menu, *platform.SettingsStore) {
	t.Helper()
	settings := platform.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	return NewMenu(nil, platformtest.NewWiFi(), platformtest.NewBluetooth(), settings, nil, nil, nil), settings
}

func TestMenuTitleIsSettings(t *testing.T) {
	m := newTestMenu()
	m.Open(false, "")
	if got := m.Cur().title; got != "Settings" {
		t.Fatalf("launcher menu title = %q, want Settings", got)
	}
	// In-game the title stays the running game's.
	m.Open(true, "Super Mario")
	if got := m.Cur().title; got != "Super Mario" {
		t.Fatalf("in-game menu title = %q", got)
	}
}

func TestMenuTimePage(t *testing.T) {
	m, settings := newSettingsMenu(t)
	m.Open(false, "")
	if act := selectRow(t, m, "Time"); act != signalNone || m.page != int(pageTime) {
		t.Fatalf("expected the Time page, page=%v act=%v", m.page, act)
	}

	// Defaults: the clock shows, 24-hour, UTC.
	rows := m.timeItems()
	want := map[string]string{"Show time": "On", "Format": "24-hour", "Time zone": "UTC"}
	for _, r := range rows {
		if v, ok := want[r.name]; ok && r.value != v {
			t.Fatalf("%s = %q, want %q", r.name, r.value, v)
		}
	}

	// A cycles a toggle; ◀▶ cycle a zone.
	if act := selectRow(t, m, "Show time"); act != signalNone {
		t.Fatalf("Show time acted with %v", act)
	}
	if clock := settings.Snapshot().Clock; clock.ShowTime() {
		t.Fatal("Show time did not turn off")
	}
	if act := selectRow(t, m, "Format"); act != signalNone {
		t.Fatalf("Format acted with %v", act)
	}
	if clock := settings.Snapshot().Clock; !clock.TwelveHour() {
		t.Fatal("Format did not switch to 12-hour")
	}

	m.Cur().sel = idxOf(m.timeItems(), "Time zone")
	m.Update(press(platform.DeviceIDJoypadRight))
	if got := settings.Snapshot().Clock.Zone; got != 1 {
		t.Fatalf("time zone = %d, want 1", got)
	}
	m.Update(press(platform.DeviceIDJoypadLeft))
	m.Update(press(platform.DeviceIDJoypadLeft))
	if got := settings.Snapshot().Clock.Zone; got != -1 {
		t.Fatalf("time zone = %d, want -1", got)
	}

	// The zone stops at the range ends instead of wrapping.
	for range 40 {
		m.Update(press(platform.DeviceIDJoypadLeft))
	}
	if got := settings.Snapshot().Clock.Zone; got != -12 {
		t.Fatalf("time zone floor = %d, want -12", got)
	}
}

func TestClockText(t *testing.T) {
	utc := time.Date(2026, 12, 20, 21, 5, 0, 0, time.UTC)
	twelve := true
	cases := []struct {
		name string
		cfg  platform.ClockConfig
		want string
	}{
		{"24h utc", platform.ClockConfig{}, "21:05"},
		{"12h utc", platform.ClockConfig{Hour12: &twelve}, "9:05 PM"},
		{"12h east", platform.ClockConfig{Hour12: &twelve, Zone: 3}, "12:05 AM"},
		{"24h west", platform.ClockConfig{Zone: -5}, "16:05"},
	}
	for _, c := range cases {
		if got := clockText(c.cfg, utc); got != c.want {
			t.Errorf("%s: clockText = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestMenuPowerPage(t *testing.T) {
	m, settings := newSettingsMenu(t)
	m.Open(false, "")
	if act := selectRow(t, m, "Power"); act != signalNone || m.page != int(pagePower) {
		t.Fatalf("expected the Power page, page=%v act=%v", m.page, act)
	}

	// Both timers start off, HDMI is ignored by default, and the power-off rule
	// defaults off. That is the whole page.
	rows := m.powerItems()
	want := []string{"Auto sleep", "Auto shutdown", "Ignore on HDMI", "Power off after any sleep"}
	if len(rows) != len(want) {
		t.Fatalf("power rows = %+v", rows)
	}
	for i, name := range want {
		if rows[i].name != name {
			t.Fatalf("power row %d = %q, want %q", i, rows[i].name, name)
		}
	}
	if rows[0].value != "Off" || rows[1].value != "Off" {
		t.Fatalf("idle timers start at %q/%q", rows[0].value, rows[1].value)
	}
	if rows[2].value != "On" {
		t.Fatalf("HDMI exemption starts at %q, want On", rows[2].value)
	}
	if rows[3].value != "Off" {
		t.Fatalf("power-off rule starts at %q, want Off", rows[3].value)
	}

	// ◀▶ steps an idle timer and stores it in minutes.
	m.Cur().sel = 0
	m.Update(press(platform.DeviceIDJoypadRight))
	if got := settings.Snapshot().Power.AutoSleep; got != 1 {
		t.Fatalf("auto sleep = %d, want 1 minute", got)
	}
	m.Update(press(platform.DeviceIDJoypadRight))
	if got := settings.Snapshot().Power.AutoSleep; got != 2 {
		t.Fatalf("auto sleep = %d, want 2 minutes", got)
	}
	if got := m.powerItems()[0].value; got != "2 min" {
		t.Fatalf("auto sleep row = %q", got)
	}

	// The HDMI row flips and persists.
	if act := selectRow(t, m, "Ignore on HDMI"); act != signalNone {
		t.Fatalf("Ignore on HDMI acted with %v", act)
	}
	if settings.Snapshot().Power.IgnoreOnHDMI() {
		t.Fatal("Ignore on HDMI did not turn off")
	}
	if got := m.powerItems()[2].value; got != "Off" {
		t.Fatalf("Ignore on HDMI row = %q, want Off", got)
	}

	// Every row owns a hint, so the band never appears or disappears.
	help := m.powerHelp()
	if len(help) != len(m.powerItems()) {
		t.Fatalf("%d hints for %d rows", len(help), len(m.powerItems()))
	}
	if !strings.Contains(help[0], "2 min") {
		t.Fatalf("sleep hint does not use the value: %q", help[0])
	}

	// With auto sleep and a shutdown window both set, the shutdown is a window
	// after falling asleep, not an idle power-off, and the hint says so.
	m.Cur().sel = 1
	m.Update(press(platform.DeviceIDJoypadRight)) // Auto shutdown 5 min
	if hint := m.powerHelp()[1]; !strings.Contains(hint, "After sleeping for 5 min") {
		t.Fatalf("chained hint = %q", hint)
	}

	// The power-off rule extends the shutdown to sleeps the user starts, and
	// its hint reflects the current value.
	if hint := m.powerHelp()[3]; !strings.Contains(hint, "left alone") {
		t.Fatalf("default any-sleep hint = %q", hint)
	}
	if act := selectRow(t, m, "Power off after any sleep"); act != signalNone {
		t.Fatalf("Power off after any sleep acted with %v", act)
	}
	if !settings.Snapshot().Power.PowersOffAfterAnySleep() {
		t.Fatal("Power off after any sleep did not turn on")
	}
	if hint := m.powerHelp()[3]; !strings.Contains(hint, "Also powers off") {
		t.Fatalf("enabled any-sleep hint = %q", hint)
	}

	// With no auto sleep the shutdown is an idle power-off again.
	m.Cur().sel = 0
	for range len(sleepMinutes) {
		m.Update(press(platform.DeviceIDJoypadLeft))
	}
	if hint := m.powerHelp()[1]; !strings.Contains(hint, "Powers off after 5 min") {
		t.Fatalf("idle shutdown hint = %q", hint)
	}

	// Equal limits power off before the sleep is ever due, and the hints say
	// so instead of promising a sleep that cannot happen.
	if err := settings.Update(func(s *platform.Settings) {
		s.Power.AutoSleep, s.Power.AutoShutdown = 5, 5
	}); err != nil {
		t.Fatal(err)
	}
	equal := m.powerHelp()
	if !strings.Contains(equal[1], "Powers off after 5 min") || strings.Contains(equal[1], "After sleeping") {
		t.Fatalf("equal limits, shutdown hint = %q", equal[1])
	}
	if !strings.Contains(equal[0], "Never sleeps") {
		t.Fatalf("equal limits, sleep hint = %q", equal[0])
	}

	// A shutdown shorter than the sleep behaves the same way.
	if err := settings.Update(func(s *platform.Settings) {
		s.Power.AutoSleep, s.Power.AutoShutdown = 30, 5
	}); err != nil {
		t.Fatal(err)
	}
	if hint := m.powerHelp()[0]; !strings.Contains(hint, "Never sleeps") {
		t.Fatalf("inverted limits, sleep hint = %q", hint)
	}

	// With no shutdown window the any-sleep rule is inert, and says so.
	if err := settings.Update(func(s *platform.Settings) { s.Power.AutoShutdown = 0 }); err != nil {
		t.Fatal(err)
	}
	if hint := m.powerHelp()[3]; !strings.Contains(hint, "once Auto shutdown is set") {
		t.Fatalf("inert any-sleep hint = %q", hint)
	}

	// Power off and restart are not on the page; the timers are the page.
	for _, name := range []string{"Sleep now", "Restart", "Power off"} {
		if idxOf(m.powerItems(), name) >= 0 {
			t.Fatalf("Power page must not offer %q", name)
		}
	}
}
