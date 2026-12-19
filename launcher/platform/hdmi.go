package platform

import (
	"path/filepath"
	"strings"
)

// probeHDMI reports whether a display is connected to an HDMI connector.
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

// resolveVideo is a boot-time answer: Ebiten's GBM backend has no runtime output
// switch, so a change here means re-exec, not a redraw.
func resolveVideo(p *Platform) Route {
	if p.HDMI {
		return VideoHDMI
	}
	return VideoPanel
}
