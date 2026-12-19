package platform

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// probeCharger reports whether external power is connected.
func probeCharger() bool {
	matches, _ := filepath.Glob("/sys/class/power_supply/*/online")
	for _, path := range matches {
		if status, err := readTrimmed(path); err == nil && status == "1" {
			return true
		}
	}
	return false
}

// probeBattery reports the charge percentage, or -1 when the device has no
// battery gauge. The kernel reports microvolts, and the curve below is the one
// a single-cell lithium pack follows; a gauge that publishes capacity wins.
func probeBattery() int {
	matches, _ := filepath.Glob("/sys/class/power_supply/*/capacity")
	for _, path := range matches {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err == nil && n >= 0 && n <= 100 {
			return n
		}
	}
	matches, _ = filepath.Glob("/sys/class/power_supply/*/voltage_now")
	for _, path := range matches {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		uv, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || uv <= 0 {
			continue
		}
		return liionPercent(uv)
	}
	return -1
}

// liionPercent maps a single-cell lithium voltage to a percentage. The curve is
// not linear: the pack spends most of its life between 3.7 and 4.0 V.
func liionPercent(uv int) int {
	mv := uv / 1000
	switch {
	case mv >= 4150:
		return 100
	case mv <= 3300:
		return 0
	}
	return (mv - 3300) * 100 / 850
}
