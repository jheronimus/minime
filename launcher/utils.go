// utils.go holds only genuinely cross-cutting helpers: the app root lookup,
// file existence, relative time formatting and a copy primitive shared by the
// card and settings modules. Everything else lives in its domain module.
package main

import (
	"fmt"
	"io"
	"os"
	"time"
)

// appRoot returns the persistent app directory root: /mnt/sdcard on
// handhelds, "." elsewhere.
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

// relativeTime formats t as a short age ("just now", "2m ago", "3h ago",
// "1d ago") for badges and captions.
func relativeTime(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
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
