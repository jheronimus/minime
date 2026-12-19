package platform

import (
	"os"
	"path/filepath"
	"strings"
)

// bootCardRoot is where the init RAM disk mounts the boot card. It is not "/":
// the card's root file system is an image mounted on top of it, so a path
// under "/" points into the read-only system and never at the user's ROMs.
const (
	bootCardRoot = "/mnt/sdcard"
	dataCardRoot = "/mnt/sdcard2"
)

func probeCards() []Card {
	cards := []Card{{Root: bootCardRoot}}
	if isMounted(dataCardRoot) {
		cards = append(cards, Card{Root: dataCardRoot, Device: mountSource(dataCardRoot), Data: true})
	}
	return cards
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
