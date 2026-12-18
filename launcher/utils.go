// utils.go holds only genuinely cross-cutting helpers: the app root lookup, file existence, relative time formatting and a copy primitive shared by the card and settings modules.
package main

import (
	"fmt"
	"io"
	"os"
	"time"
)

// appRoot returns the persistent app directory root: /mnt/sdcard on handhelds, "." elsewhere.
func appRoot() string {
	if _, err := os.Stat("/mnt/sdcard"); err == nil {
		return "/mnt/sdcard"
	}
	return "."
}

// fileExists reports whether path is a regular file or directory.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// describeAge buckets a duration into words ("45 seconds", "3 hours", "2 days", "5 weeks", "4 months", "1 year"), shared by the age captions and the settings sync wording.
func describeAge(d time.Duration) string {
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

// valueOr dereferences an optional string, falling back when it is unset.
func valueOr(p *string, fallback string) string {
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

// copyFile replaces dst with the contents of src, restoring the source mode.
func copyFile(src, dst string) error {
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

// kick delivers a wake token without blocking: a token already pending
// guarantees the receiver re-checks its work.
func kick(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
