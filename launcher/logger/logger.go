// Package logger owns on-device diagnostics: the per-boot log file stderr
// points at, the opt-in system monitor behind MINIME_PROFILE and the pprof
// endpoint behind MINIME_PPROF. It imports nothing of ours so every package
// can report through it.
package logger

import (
	"fmt"
	"os"
	"strings"
	"time"
)

var (
	logFile   *os.File
	bootStart = time.Now()
)

// Init points stderr at the per-boot log the init script names through
// MINIME_LOG_FILE, so crash output survives the boot and the supervisor can
// keep its own stdio closed. It runs once, before anything else can log.
func Init() {
	path := os.Getenv("MINIME_LOG_FILE")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	logFile = f
	os.Stderr = f
}

// Close releases the log file. It runs before the shutdown path releases the
// card: the file lives on it, and a held descriptor keeps the FAT volume busy.
func Close() {
	if logFile == nil {
		return
	}
	_ = logFile.Close()
	logFile = nil
}

// Stage reports one boot stage's elapsed time and kernel uptime to stderr.
func Stage(stage string) {
	fmt.Fprintf(os.Stderr, "boot-profile elapsed=%s uptime=%s stage=%s\n",
		BootElapsed().Round(time.Millisecond), kernelUptime(), stage)
}

// BootElapsed reports time since process start for boot diagnostics.
func BootElapsed() time.Duration { return time.Since(bootStart) }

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
