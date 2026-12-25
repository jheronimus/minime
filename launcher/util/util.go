// Package util holds the genuinely cross-cutting helpers every domain shares:
// the app root lookup, file existence, relative time formatting, a copy
// primitive shared by the card and settings modules, boot profiling, and a
// non-blocking wake.
package util

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

var bootProfileStart = time.Now()

// AppRoot returns the persistent app directory root: /mnt/sdcard on handhelds, "." elsewhere.
func AppRoot() string {
	if _, err := os.Stat("/mnt/sdcard"); err == nil {
		return "/mnt/sdcard"
	}
	return "."
}

// FileExists reports whether path is a regular file or directory.
func FileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// DescribeAge buckets a duration into words ("45 seconds", "3 hours", "2 days", "5 weeks", "4 months", "1 year"), shared by the age captions and the settings sync wording.
func DescribeAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return plural(max(1, int(d.Seconds())), "second")
	case d < time.Hour:
		return plural(int(d.Minutes()), "minute")
	case d < 24*time.Hour:
		return plural(int(d.Hours()), "hour")
	case d < 7*24*time.Hour:
		return plural(int(d.Hours()/24), "day")
	case d < 30*24*time.Hour:
		return plural(int(d.Hours()/(7*24)), "week")
	case d < 365*24*time.Hour:
		return plural(int(d.Hours()/(30*24)), "month")
	default:
		return plural(int(d.Hours()/(365*24)), "year")
	}
}

// ValueOr dereferences an optional string, falling back when it is unset.
func ValueOr(p *string, fallback string) string {
	if p == nil || *p == "" {
		return fallback
	}
	return *p
}

// plural joins a count with its unit, singular for one.
func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// CopyFile replaces dst with the contents of src, restoring the source mode.
func CopyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() {
		_ = in.Close()
	}()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// Keep the source timestamp: the replica is compared by date, and a copy
	// would otherwise always look newer than the card it came from.
	_ = os.Chtimes(tmp, info.ModTime(), info.ModTime())
	if err := os.Chmod(tmp, info.Mode().Perm()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Fatal reports a startup failure and exits.
func Fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

// Kick delivers a wake token without blocking: a token already pending
// guarantees the receiver re-checks its work.
func Kick(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// WriteFileAtomic replaces path with data via a sibling temp file and rename,
// so a crash mid-write never leaves a torn file behind. Update extraction and
// the art download keep their own writers: one runs under os.Root confinement,
// the other streams the response body.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// EaseOutCubic, EaseOutBack and EaseInCubic are the normalized [0,1]->[0,1]
// animation curves the splash scenes and the sound synth share.
func EaseOutCubic(t float64) float64 {
	t = max(0, min(1, t))
	u := 1.0 - t
	return 1.0 - u*u*u
}

func EaseOutBack(t float64) float64 {
	t = max(0, min(1, t))
	const c1 = 1.70158
	const c3 = c1 + 1.0
	u := t - 1.0
	return 1.0 + c3*u*u*u + c1*u*u
}

func EaseInCubic(t float64) float64 {
	t = max(0, min(1, t))
	return t * t * t
}

// BootProfile reports one boot stage's elapsed time and kernel uptime to
// stderr, so the launcher's stages can be lined up with dmesg and the initramfs.
func BootProfile(stage string) {
	fmt.Fprintf(os.Stderr, "boot-profile elapsed=%s uptime=%s stage=%s\n",
		BootElapsed().Round(time.Millisecond), KernelUptime(), stage)
}

// BootElapsed reports time since process start for boot diagnostics.
func BootElapsed() time.Duration { return time.Since(bootProfileStart) }

// KernelUptime reports seconds since the kernel started.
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
