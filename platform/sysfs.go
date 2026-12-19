package platform

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const dataCardRoot = "/mnt/sdcard2"

func probeHDMI() bool {
	matches, _ := filepath.Glob("/sys/class/drm/card*-*/status")
	for _, path := range matches {
		if !strings.Contains(strings.ToUpper(filepath.Base(filepath.Dir(path))), "HDMI") {
			continue
		}
		if status, err := readTrimmed(path); err == nil && status == "connected" {
			return true
		}
	}
	return false
}

// probeJack reads the ALSA jack control, which is the only source that needs no
// listener. A codec without one reports false and keeps the speakers audible.
func probeJack() bool {
	card, _ := soundCards()
	if card < 0 {
		return false
	}
	out, err := amixer(card, "contents")
	if err != nil {
		return false
	}
	for block := range strings.SplitSeq(out, "numid=") {
		low := strings.ToLower(block)
		if !strings.Contains(low, "jack") {
			continue
		}
		if !strings.Contains(low, "headphone") && !strings.Contains(low, "hp") {
			continue
		}
		if strings.Contains(low, "values=on") {
			return true
		}
		if strings.Contains(low, "values=off") {
			return false
		}
	}
	return false
}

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

func probeCards() []Card {
	cards := []Card{{Root: "/"}}
	if isMounted(dataCardRoot) {
		cards = append(cards, Card{Root: dataCardRoot, Device: mountSource(dataCardRoot), Data: true})
	}
	return cards
}

func probeWiFi() bool {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return false
	}
	for _, e := range entries {
		dir := filepath.Join("/sys/class/net", e.Name())
		if _, err := os.Stat(filepath.Join(dir, "wireless")); err != nil {
			continue
		}
		if oper, err := readTrimmed(filepath.Join(dir, "operstate")); err == nil && oper == "up" {
			return true
		}
	}
	return false
}

func probeBluetooth() bool {
	matches, _ := filepath.Glob("/sys/class/bluetooth/hci*")
	return len(matches) > 0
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

func readSysInput(path, attr string) string {
	data, err := os.ReadFile(filepath.Join("/sys/class/input", filepath.Base(path), "device", attr))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func soundCards() (codec, hdmi int) {
	codec, hdmi = -1, -1
	data, err := os.ReadFile("/proc/asound/cards")
	if err != nil {
		return -1, -1
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] < '0' || line[0] > '9' {
			continue
		}
		idx, _, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(idx)
		if err != nil {
			continue
		}
		if strings.Contains(strings.ToLower(line), "hdmi") {
			if hdmi < 0 {
				hdmi = n
			}
			continue
		}
		if codec < 0 {
			codec = n
		}
	}
	return codec, hdmi
}

func readTrimmed(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func mountFields(path string) []string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && fields[1] == resolved {
			return fields
		}
	}
	return nil
}

func isMounted(path string) bool {
	return mountFields(path) != nil
}

func mountSource(path string) string {
	fields := mountFields(path)
	if fields == nil {
		return ""
	}
	return fields[0]
}
