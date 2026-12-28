package settings

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClockMode(t *testing.T) {
	cases := []struct {
		name string
		cfg  ClockConfig
		want ZoneMode
	}{
		{"default is auto", ClockConfig{}, ZoneAuto},
		{"explicit auto", ClockConfig{ZoneMode: ZoneAuto}, ZoneAuto},
		{"explicit offset", ClockConfig{ZoneMode: ZoneOffset}, ZoneOffset},
		{"explicit named", ClockConfig{ZoneMode: ZoneNamed}, ZoneNamed},
		// Configs from before ZoneMode existed: a stored offset stays manual,
		// no offset means the old UTC default, now auto.
		{"legacy offset", ClockConfig{Zone: 3}, ZoneOffset},
		{"legacy utc", ClockConfig{Zone: 0}, ZoneAuto},
	}
	for _, c := range cases {
		if got := c.cfg.Mode(); got != c.want {
			t.Errorf("%s: Mode() = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestClockLocation(t *testing.T) {
	winter := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	summer := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)

	// Offset mode is fixed year-round; named and auto follow the zone's DST.
	off := ClockConfig{ZoneMode: ZoneOffset, Zone: 3}.Location()
	if _, o := winter.In(off).Zone(); o != 3*3600 {
		t.Fatalf("offset winter = %d, want +3h", o)
	}
	if _, o := summer.In(off).Zone(); o != 3*3600 {
		t.Fatalf("offset summer = %d, want +3h (no DST)", o)
	}

	for _, mode := range []ZoneMode{ZoneNamed, ZoneAuto} {
		cfg := ClockConfig{ZoneMode: mode, ZoneName: "Europe/Moscow"}
		if _, o := winter.In(cfg.Location()).Zone(); o != 3*3600 {
			t.Fatalf("%s Moscow winter = %d, want +3h", mode, o)
		}
	}

	// Auto before the first detection and an unknown name both read UTC.
	if got := (ClockConfig{ZoneMode: ZoneAuto}).Location(); got != time.UTC {
		t.Fatalf("empty auto location = %v, want UTC", got)
	}
	if got := (ClockConfig{ZoneMode: ZoneNamed, ZoneName: "Nowhere/Land"}).Location(); got != time.UTC {
		t.Fatalf("bogus named location = %v, want UTC", got)
	}
}

func TestOffsetLabel(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		loc  *time.Location
		want string
	}{
		{"utc", time.UTC, "UTC"},
		{"east", time.FixedZone("", 3*3600), "UTC+3"},
		{"west", time.FixedZone("", -5*3600), "UTC-5"},
		{"half hour", time.FixedZone("", (5*3600 + 45*60)), "UTC+5:45"},
	}
	for _, c := range cases {
		if got := OffsetLabel(c.loc, now); got != c.want {
			t.Errorf("%s: OffsetLabel = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestScanZones(t *testing.T) {
	root := t.TempDir()
	write := func(rel string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("Europe/Moscow")
	write("Europe/Kyiv")
	write("America/Argentina/Buenos_Aires")
	write("UTC")
	write("zone.tab")  // metadata, not a zone
	write("posix/UTC") // skipped subtree
	write("right/UTC") // skipped subtree
	if err := os.MkdirAll(filepath.Join(root, "US"), 0755); err != nil {
		t.Fatal(err)
	}
	// The link itself must be skipped even though its target is absent.
	if err := os.Symlink("../America/New_York", filepath.Join(root, "US", "Eastern")); err != nil {
		t.Fatal(err)
	}

	zones := scanZones(root)
	want := map[string]Zone{
		"Europe/Moscow":                  {Region: "Europe", City: "Moscow", Name: "Europe/Moscow"},
		"Europe/Kyiv":                    {Region: "Europe", City: "Kyiv", Name: "Europe/Kyiv"},
		"America/Argentina/Buenos_Aires": {Region: "America", City: "Argentina/Buenos Aires", Name: "America/Argentina/Buenos_Aires"},
		"UTC":                            {Region: "UTC", City: "UTC", Name: "UTC"},
	}
	if len(zones) != len(want) {
		t.Fatalf("scanZones = %+v, want %d entries", zones, len(want))
	}
	for _, z := range zones {
		w, ok := want[z.Name]
		if !ok {
			t.Fatalf("unexpected zone %+v", z)
		}
		if z != w {
			t.Fatalf("zone %q = %+v, want %+v", z.Name, z, w)
		}
	}
	// Sorted by region then city.
	if zones[0].Region != "America" || zones[len(zones)-1].Region != "UTC" {
		t.Fatalf("zones not sorted: %+v", zones)
	}
}

func TestDetectTimezone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"timezone":{"id":"Europe/Moscow"}}`))
	}))
	defer srv.Close()

	old := timeZoneAPI
	timeZoneAPI = srv.URL
	defer func() { timeZoneAPI = old }()

	name, err := DetectTimezone(context.Background())
	if err != nil {
		t.Fatalf("DetectTimezone: %v", err)
	}
	if name != "Europe/Moscow" {
		t.Fatalf("DetectTimezone = %q, want Europe/Moscow", name)
	}
}

func TestDetectTimezoneRejectsUnknownZone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"timezone":{"id":"Nowhere/Land"}}`))
	}))
	defer srv.Close()

	old := timeZoneAPI
	timeZoneAPI = srv.URL
	defer func() { timeZoneAPI = old }()

	if _, err := DetectTimezone(context.Background()); err == nil {
		t.Fatal("DetectTimezone accepted an unknown zone")
	}
}
