//go:build linux

package main

import (
	"os"
	"syscall"
)

const (
	vtActivate   = 0x5606
	vtWaitActive = 0x5607
)

// switchVT switches the active Linux virtual terminal (e.g. tty1 <-> tty2).
func switchVT(vt int) {
	f, err := os.OpenFile("/dev/tty0", os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(vtActivate), uintptr(vt))
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(vtWaitActive), uintptr(vt))
}
