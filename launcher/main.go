// Command minime is the launcher.
//
// This file is the whole boot order and nothing else: it prepares the process,
// loads the settings, probes the device, and hands the screen to the app. Every
// behaviour below it belongs to a domain.
package main

import (
	"log"
	"os"
	"path/filepath"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/hajimehoshi/ebiten/v2"

	"github.com/jheronimus/minime/launcher/platform"
)

func main() {
	initLogging()
	initMusl()
	runtimeCache()

	p, err := platform.Load(settingsPath())
	if err != nil {
		log.Print(err)
	}
	p.Refresh()

	if err := ebiten.RunGame(&app{p: p}); err != nil {
		log.Fatal(err)
	}
}

// settingsPath is the preference file on the boot card. The card is mounted by
// the init RAM disk before the launcher starts, so the path needs no probe.
func settingsPath() string {
	return filepath.Join(bootCard, ".minime", "platform.json")
}

// initLogging sends the launcher's stderr to the per-boot log the init service
// names. The service keeps the file itself out of the supervisor's hands, so a
// log it cannot open has to be a silent no-op rather than a failed boot.
func initLogging() {
	path := os.Getenv("MINIME_LOG_FILE")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	// The standard logger captured os.Stderr when the package initialized, so
	// assigning os.Stderr alone would leave every log.Print on supervisor's
	// /dev/null. Both have to point at the file: one for log, one for anything
	// that writes to stderr directly.
	log.SetOutput(f)
	os.Stderr = f
}

// runtimeCache moves Mesa's shader cache to RAM before the GL context exists.
// The card is FAT, and Mesa reads this path during Ebiten's GL initialization.
func runtimeCache() {
	dir := "/dev/shm/minime-shader-cache"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	_ = os.Setenv("MESA_SHADER_CACHE_DIR", dir)
}

// initMusl fills the libc process-name pointers before any GL or DRM call. A
// purego binary bypasses musl's __libc_start_main, so they stay NULL, and Mesa
// queries them while it selects a device: the lookup returns 0 and GBM calls a
// null pointer.
func initMusl() {
	for _, libName := range []string{"libc.musl-aarch64.so.1", "libc.musl-armhf.so.1", "libc.musl-x86_64.so.1"} {
		libc, err := purego.Dlopen(libName, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			continue
		}
		nameBytes := []byte("minime\x00")
		namePtr := uintptr(unsafe.Pointer(&nameBytes[0]))
		for _, sym := range []string{"program_invocation_name", "program_invocation_short_name", "__progname", "__progname_full"} {
			addr, err := purego.Dlsym(libc, sym)
			if err != nil || addr == 0 {
				continue
			}
			var slot *uintptr
			*(*uintptr)(unsafe.Pointer(&slot)) = addr
			*slot = namePtr
		}
		return
	}
}
