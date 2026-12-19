package util

import (
	"fmt"
	"os"
	"strings"
	"time"
)

var bootProfileStart = time.Now()

// BootProfile reports one boot stage's elapsed time and kernel uptime to
// stderr. Used across domains (main, splash, platform audio) to line the
// launcher's stages up with dmesg and the initramfs.
func BootProfile(stage string) {
	fmt.Fprintf(os.Stderr, "boot-profile elapsed=%s uptime=%s stage=%s\n",
		BootElapsed().Round(time.Millisecond), KernelUptime(), stage)
}

// KernelUptime reports seconds since the kernel started, so the launcher's
// stages can be lined up with dmesg and the initramfs. It is only for boot
// diagnostics; the file is cheap to read and never missing on Linux.
// BootElapsed reports time since process start for boot diagnostics.
func BootElapsed() time.Duration { return time.Since(bootProfileStart) }

func KernelUptime() string {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return "?"
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return "?"
	}
	return fields[0]
}
