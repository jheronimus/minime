package platform

import (
	"fmt"
	"os"
	"strings"
	"time"
)

var bootProfileStart = time.Now()

// BootProfile reports one boot stage's elapsed time and kernel uptime to stderr.
func BootProfile(stage string) {
	fmt.Fprintf(os.Stderr, "boot-profile elapsed=%s uptime=%s stage=%s\n",
		BootElapsed().Round(time.Millisecond), kernelUptime(), stage)
}

// BootElapsed reports time since process start for boot diagnostics.
func BootElapsed() time.Duration { return time.Since(bootProfileStart) }

func kernelUptime() string {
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
