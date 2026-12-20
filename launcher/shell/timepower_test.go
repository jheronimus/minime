package shell

import (
	"path/filepath"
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

	// Both timers start off, HDMI ignores them by default, and the page carries
	// nothing else.
	rows := m.powerItems()
	want := []string{"Auto sleep", "Auto shutdown", "Ignore on HDMI"}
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

	// Power off and restart are not on the page; the timers are the page.
	for _, name := range []string{"Sleep now", "Restart", "Power off"} {
		if idxOf(m.powerItems(), name) >= 0 {
			t.Fatalf("Power page must not offer %q", name)
		}
	}
}
