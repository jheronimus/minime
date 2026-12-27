package settings

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// ZoneMode selects how the tray clock derives its UTC offset.
type ZoneMode string

const (
	// ZoneAuto follows the zone detected over the network (ZoneName), falling
	// back to UTC until the first detection lands.
	ZoneAuto ZoneMode = "auto"
	// ZoneOffset is a fixed manual offset in whole hours east of UTC.
	ZoneOffset ZoneMode = "offset"
	// ZoneNamed is a picked IANA zone (ZoneName) with full DST rules.
	ZoneNamed ZoneMode = "named"
)

// zoneInfoDir is the tzdata tree LoadLocation reads and the pickers enumerate.
const zoneInfoDir = "/usr/share/zoneinfo"

// Mode resolves the effective zone mode. Configs written before ZoneMode
// existed carry only the manual offset: a nonzero Zone reads as offset mode,
// anything else as auto.
func (c ClockConfig) Mode() ZoneMode {
	if c.ZoneMode != "" {
		return c.ZoneMode
	}
	if c.Zone != 0 {
		return ZoneOffset
	}
	return ZoneAuto
}

var zoneCache sync.Map // IANA name → *time.Location

func loadZone(name string) *time.Location {
	if v, ok := zoneCache.Load(name); ok {
		return v.(*time.Location)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		loc = time.UTC
	}
	zoneCache.Store(name, loc)
	return loc
}

var fixedZoneCache sync.Map // offset in hours → *time.Location

func fixedZone(hours int) *time.Location {
	if v, ok := fixedZoneCache.Load(hours); ok {
		return v.(*time.Location)
	}
	loc := time.FixedZone("", hours*60*60)
	fixedZoneCache.Store(hours, loc)
	return loc
}

// Location resolves the clock zone for the current mode: a fixed offset for
// ZoneOffset, the named zone — with DST — for ZoneNamed and ZoneAuto, UTC
// when no zone is known yet. Results are cached: the tray asks every frame.
func (c ClockConfig) Location() *time.Location {
	if c.Mode() == ZoneOffset {
		return fixedZone(c.Zone)
	}
	return loadZone(c.ZoneName)
}

// OffsetLabel renders loc's UTC offset at t the way the Time page shows it:
// "UTC", "UTC+3", "UTC-5", "UTC+5:45".
func OffsetLabel(loc *time.Location, t time.Time) string {
	_, off := t.In(loc).Zone()
	switch {
	case off == 0:
		return "UTC"
	case off%3600 == 0:
		return fmt.Sprintf("UTC%+d", off/3600)
	default:
		sign := "+"
		if off < 0 {
			sign = "-"
		}
		a := off
		if a < 0 {
			a = -a
		}
		return fmt.Sprintf("UTC%s%d:%02d", sign, a/3600, (a%3600)/60)
	}
}

// Zone is one pickable IANA zone for the Time page's Region/City pickers.
type Zone struct {
	Region string // top level area, e.g. "Europe"; a loose file zones under its own name
	City   string // path under the region with '_' read as ' '; a loose file repeats Region
	Name   string // full IANA name, e.g. "Europe/Moscow"
}

// Location resolves the zone's IANA name for offset display.
func (z Zone) Location() *time.Location { return loadZone(z.Name) }

// zoneSkip names zoneinfo entries that are not zones.
var zoneSkip = map[string]bool{
	"posix": true, "right": true,
	"localtime": true, "posixrules": true,
	"leapseconds": true, "tzdata.zi": true,
	"zone.tab": true, "zone1970.tab": true, "iso3166.tab": true,
}

var installedZones = sync.OnceValue(func() []Zone { return scanZones(zoneInfoDir) })

// InstalledZones lists the IANA zones under zoneInfoDir, cached for the
// process lifetime: tzdata does not change while the launcher runs.
func InstalledZones() []Zone { return installedZones() }

// scanZones walks a zoneinfo tree into picker rows. Only regular files count:
// the backward-compat links (US/Eastern and friends) would double every city.
func scanZones(root string) []Zone {
	// The root may itself be a link (macOS keeps zoneinfo under /var/db).
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil
	}
	var zones []Zone
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == "posix" || d.Name() == "right" {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || zoneSkip[d.Name()] {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		parts := strings.Split(rel, string(filepath.Separator))
		z := Zone{Region: parts[0], Name: strings.Join(parts, "/")}
		if len(parts) > 1 {
			z.City = strings.Join(parts[1:], "/")
		} else {
			z.City = parts[0]
		}
		z.City = strings.ReplaceAll(z.City, "_", " ")
		zones = append(zones, z)
		return nil
	})
	slices.SortFunc(zones, func(a, b Zone) int {
		return strings.Compare(a.Region+"\x00"+a.City, b.Region+"\x00"+b.City)
	})
	return zones
}

// timeZoneAPI is the IP-geolocation endpoint DetectTimezone queries; a var so
// tests can point it at a local server.
var timeZoneAPI = "https://ipwho.is/"

var timeZoneHTTP = &http.Client{}

// timeZoneReply is the slice of ipwho.is's answer the detector reads.
type timeZoneReply struct {
	Timezone struct {
		ID string `json:"id"`
	} `json:"timezone"`
}

// DetectTimezone asks the IP-geolocation service which IANA zone the device's
// egress address maps to. The answer is validated through LoadLocation so a
// bogus reply cannot poison the settings file.
func DetectTimezone(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, timeZoneAPI, nil)
	if err != nil {
		return "", err
	}
	resp, err := timeZoneHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("timezone lookup: HTTP %d", resp.StatusCode)
	}
	var reply timeZoneReply
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&reply); err != nil {
		return "", fmt.Errorf("timezone lookup: %w", err)
	}
	id := reply.Timezone.ID
	if _, err := time.LoadLocation(id); err != nil {
		return "", fmt.Errorf("timezone lookup: unknown zone %q", id)
	}
	return id, nil
}

const (
	// zoneWatchInterval paces the auto-zone watcher's connected poll.
	zoneWatchInterval = 5 * time.Second
	// zoneSyncEvery bounds auto re-detection while Wi-Fi stays up: often
	// enough to catch travel, rare enough to stay invisible.
	zoneSyncEvery = 30 * time.Minute
)

// WatchAutoZone refreshes the detected zone for the process lifetime: on every
// Wi-Fi connect, when the clock enters auto mode while online, and every
// zoneSyncEvery it stays connected. connected reports whether Wi-Fi currently
// has a link; it is polled, matching how the shell reads State().
func (s *SettingsStore) WatchAutoZone(connected func() bool) {
	wasUp, wasAuto := false, false
	var last time.Time
	ticker := time.NewTicker(zoneWatchInterval)
	defer ticker.Stop()
	for range ticker.C {
		up := connected()
		auto := s.Snapshot().Clock.Mode() == ZoneAuto
		fresh := up && auto && (!wasUp || !wasAuto)
		wasUp, wasAuto = up, auto
		due := !last.IsZero() && time.Since(last) >= zoneSyncEvery
		if !up || !auto || (!fresh && !due) {
			continue
		}
		last = time.Now()
		s.detectZone()
	}
}

// detectZone runs one detection pass and stores the result — but only while
// the clock is still in auto mode, so a mode switch mid-flight cannot let a
// stale answer overwrite a manual pick.
func (s *SettingsStore) detectZone() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	name, err := DetectTimezone(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "settings: detect time zone: %v\n", err)
		return
	}
	if name == s.Snapshot().Clock.ZoneName {
		return
	}
	if err := s.Update(func(c *Settings) {
		if c.Clock.Mode() == ZoneAuto {
			c.Clock.ZoneName = name
		}
	}); err != nil {
		fmt.Fprintf(os.Stderr, "settings: save time zone: %v\n", err)
	}
}
