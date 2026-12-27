package shell

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/platform/platformtest"
	"github.com/jheronimus/minime/launcher/settings"
)

// newSettingsMenu builds a launcher menu backed by a real settings store.
func newSettingsMenu(t *testing.T) (*Menu, *settings.SettingsStore) {
	t.Helper()
	store := settings.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	return NewMenu(nil, platformtest.NewWiFi(), platformtest.NewBluetooth(), store, nil, nil, nil), store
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
	m, store := newSettingsMenu(t)
	m.Open(false, "")
	if act := selectRow(t, m, "Time"); act != signalNone || m.page != int(pageTime) {
		t.Fatalf("expected the Time page, page=%v act=%v", m.page, act)
	}

	// Defaults: the clock shows, 24-hour, auto zone at UTC.
	rows := m.timeItems()
	want := map[string]string{"Show time": "On", "Format": "24-hour", "Time zone": "Auto (UTC)"}
	for _, r := range rows {
		if v, ok := want[r.name]; ok && r.value != v {
			t.Fatalf("%s = %q, want %q", r.name, r.value, v)
		}
	}

	// A cycles a toggle; ◀▶ cycle a zone mode.
	if act := selectRow(t, m, "Show time"); act != signalNone {
		t.Fatalf("Show time acted with %v", act)
	}
	if clock := store.Snapshot().Clock; clock.ShowTime() {
		t.Fatal("Show time did not turn off")
	}
	if act := selectRow(t, m, "Format"); act != signalNone {
		t.Fatalf("Format acted with %v", act)
	}
	if clock := store.Snapshot().Clock; !clock.TwelveHour() {
		t.Fatal("Format did not switch to 12-hour")
	}

	// Right on Time zone steps auto → offset and reveals the offset row.
	m.Cur().sel = idxOf(m.timeItems(), "Time zone")
	m.Update(press(platform.DeviceIDJoypadRight))
	if got := store.Snapshot().Clock.Mode(); got != settings.ZoneOffset {
		t.Fatalf("zone mode = %q, want offset", got)
	}
	m.Cur().sel = idxOf(m.timeItems(), "UTC offset")
	m.Update(press(platform.DeviceIDJoypadRight))
	if got := store.Snapshot().Clock.Zone; got != 1 {
		t.Fatalf("time zone = %d, want 1", got)
	}
	m.Update(press(platform.DeviceIDJoypadLeft))
	m.Update(press(platform.DeviceIDJoypadLeft))
	if got := store.Snapshot().Clock.Zone; got != -1 {
		t.Fatalf("time zone = %d, want -1", got)
	}

	// The offset stops at the range ends instead of wrapping.
	for range 40 {
		m.Update(press(platform.DeviceIDJoypadLeft))
	}
	if got := store.Snapshot().Clock.Zone; got != -12 {
		t.Fatalf("time zone floor = %d, want -12", got)
	}
}

func TestMenuTimeZonePicker(t *testing.T) {
	zones := settings.InstalledZones()
	if len(zones) == 0 {
		t.Skip("no zoneinfo installed")
	}
	m, store := newSettingsMenu(t)
	m.Open(false, "")
	selectRow(t, m, "Time")

	// Two steps on Time zone reach named mode, which reveals Region and City.
	m.Cur().sel = idxOf(m.timeItems(), "Time zone")
	m.Update(press(platform.DeviceIDJoypadRight))
	m.Update(press(platform.DeviceIDJoypadRight))
	if got := store.Snapshot().Clock.Mode(); got != settings.ZoneNamed {
		t.Fatalf("zone mode = %q, want named", got)
	}
	rows := m.timeItems()
	if idxOf(rows, "Region") < 0 || idxOf(rows, "City") < 0 {
		t.Fatalf("named mode rows = %+v", rows)
	}

	// Region leads to its cities; picking one stores the named zone and
	// returns to the Time page.
	selectRow(t, m, "Region")
	if m.page != int(pageZoneRegion) {
		t.Fatalf("page = %d, want region picker", m.page)
	}
	selectRow(t, m, zones[0].Region)
	if m.page != int(pageZoneCity) {
		t.Fatalf("page = %d, want city picker", m.page)
	}
	selectRow(t, m, zones[0].City)
	if m.page != int(pageTime) {
		t.Fatalf("page = %d, want Time after pick", m.page)
	}
	clock := store.Snapshot().Clock
	if clock.Mode() != settings.ZoneNamed || clock.ZoneName != zones[0].Name {
		t.Fatalf("clock = %+v, want named %q", clock, zones[0].Name)
	}
}

func TestClockText(t *testing.T) {
	utc := time.Date(2026, 12, 20, 21, 5, 0, 0, time.UTC)
	twelve := true
	cases := []struct {
		name string
		cfg  settings.ClockConfig
		want string
	}{
		{"24h utc", settings.ClockConfig{}, "21:05"},
		{"12h utc", settings.ClockConfig{Hour12: &twelve}, "9:05 PM"},
		{"12h east", settings.ClockConfig{Hour12: &twelve, Zone: 3}, "12:05 AM"},
		{"24h west", settings.ClockConfig{Zone: -5}, "16:05"},
		{"named moscow", settings.ClockConfig{ZoneMode: settings.ZoneNamed, ZoneName: "Europe/Moscow"}, "00:05"},
		{"auto detected", settings.ClockConfig{ZoneMode: settings.ZoneAuto, ZoneName: "Europe/Moscow"}, "00:05"},
		{"named half hour", settings.ClockConfig{ZoneMode: settings.ZoneNamed, ZoneName: "Asia/Kathmandu"}, "02:50"},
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

	// Power saving is the whole page while it is off: the rules it qualifies
	// mean nothing yet, so they are not offered.
	rows := m.powerItems()
	if len(rows) != 1 || rows[0].name != "Power saving" || rows[0].value != "Off" {
		t.Fatalf("power rows = %+v, want only Power saving off", rows)
	}
	if hint := m.powerHelp()[0]; !strings.Contains(hint, "nothing sleeps or powers off") {
		t.Fatalf("power saving off hint = %q", hint)
	}

	// Turning it on stores the flag and reveals the two rules with their
	// defaults: HDMI ignored, strict mode off.
	if act := selectRow(t, m, "Power saving"); act != signalNone {
		t.Fatalf("Power saving acted with %v", act)
	}
	if !settings.Snapshot().Power.SavesPower() {
		t.Fatal("Power saving did not turn on")
	}
	want := []string{"Power saving", "Ignore on HDMI", "Strict mode"}
	rows = m.powerItems()
	if len(rows) != len(want) {
		t.Fatalf("power rows = %+v", rows)
	}
	for i, name := range want {
		if rows[i].name != name {
			t.Fatalf("power row %d = %q, want %q", i, rows[i].name, name)
		}
	}
	if rows[0].value != "On" || rows[1].value != "On" || rows[2].value != "Off" {
		t.Fatalf("rows read %q/%q/%q, want On/On/Off", rows[0].value, rows[1].value, rows[2].value)
	}

	// Every row owns a hint, so the band never appears or disappears.
	help := m.powerHelp()
	if len(help) != len(rows) {
		t.Fatalf("%d hints for %d rows", len(help), len(rows))
	}
	if !strings.Contains(help[0], "Sleeps after 5 min idle") || !strings.Contains(help[0], "30 more asleep") {
		t.Fatalf("power saving hint = %q", help[0])
	}
	if !strings.Contains(help[2], "left alone") {
		t.Fatalf("default strict hint = %q", help[2])
	}

	// ◀ also flips a toggle, so the row works from either direction.
	m.Cur().sel = 2
	m.Update(press(platform.DeviceIDJoypadLeft))
	if !settings.Snapshot().Power.Strict() {
		t.Fatal("Strict mode did not turn on")
	}
	if hint := m.powerHelp()[2]; !strings.Contains(hint, "Also powers off") {
		t.Fatalf("enabled strict hint = %q", hint)
	}
	if act := selectRow(t, m, "Strict mode"); act != signalNone {
		t.Fatalf("Strict mode acted with %v", act)
	}
	if settings.Snapshot().Power.Strict() {
		t.Fatal("Strict mode did not turn off")
	}

	// The HDMI exemption flips and persists too.
	if act := selectRow(t, m, "Ignore on HDMI"); act != signalNone {
		t.Fatalf("Ignore on HDMI acted with %v", act)
	}
	if settings.Snapshot().Power.IgnoreOnHDMI() {
		t.Fatal("Ignore on HDMI did not turn off")
	}
	if got := m.powerItems()[1].value; got != "Off" {
		t.Fatalf("Ignore on HDMI row = %q, want Off", got)
	}

	// Turning power saving back off hides the rules again and keeps their
	// stored values for the next time it is on.
	m.Cur().sel = 0
	m.Update(press(platform.DeviceIDJoypadRight))
	if settings.Snapshot().Power.SavesPower() {
		t.Fatal("Power saving did not turn off")
	}
	if rows := m.powerItems(); len(rows) != 1 {
		t.Fatalf("power rows with saving off = %+v", rows)
	}

	// Power off and restart are not on the page; the switch is the page.
	for _, name := range []string{"Sleep now", "Restart", "Power off"} {
		if idxOf(m.powerItems(), name) >= 0 {
			t.Fatalf("Power page must not offer %q", name)
		}
	}
}
