package platform

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// probePads lists the attached external controllers. The built-in controls have
// no unique id and are not listed: they are always present.
func probePads() []Pad {
	matches, _ := filepath.Glob("/dev/input/event*")
	slices.Sort(matches)

	var pads []Pad
	for _, path := range matches {
		if readSysInput(path, "uniq") == "" {
			continue
		}
		if !hasGamepad(path) {
			continue
		}
		pads = append(pads, Pad{Device: path, Name: readSysInput(path, "name")})
	}
	return pads
}

// hasGamepad reads the capability bitmap, which sysfs prints high word first, so
// each word is indexed from the end to recover its bit base.
func hasGamepad(path string) bool {
	fields := strings.Fields(readSysInput(path, filepath.Join("capabilities", "key")))
	for i, f := range fields {
		v, err := strconv.ParseUint(strings.TrimPrefix(f, "0x"), 16, 64)
		if err != nil {
			continue
		}
		base := (len(fields) - 1 - i) * 64
		if base <= 0x120 && 0x120 < base+64 && v&(1<<(0x120-base)) != 0 {
			return true
		}
		if base <= 0x130 && 0x130 < base+64 && v&(0xFFFF<<(0x130-base)) != 0 {
			return true
		}
	}
	return false
}

// readSysInput reads one attribute of an evdev node from sysfs.
func readSysInput(path, attr string) string {
	data, err := os.ReadFile(filepath.Join("/sys/class/input", filepath.Base(path), "device", attr))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
