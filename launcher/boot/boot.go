// Boot logging, the restart (`RestartUI`) / power-off (`PowerOff`) paths, and releasing the card for shutdown. The splash screens live in scenes.go, the splash runtime in splash.go.
package boot

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/library"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/settings"
	"github.com/jheronimus/minime/launcher/shell"
)

// launcherLog is the per-boot log file the launcher opens for itself. With the
// service running under supervise-daemon, the supervisor's stdio cannot point at
// the card (it would keep the FAT volume busy at shutdown, when the supervisor
// outlives the launcher), so the launcher owns the descriptor and closes it in
// releaseCardForShutdown.
var launcherLog *os.File

// initLogging points stderr at the per-boot log the init script names, so crash output survives the boot and the supervisor can keep its own stdio closed.
func InitLogging() {
	path := os.Getenv("MINIME_LOG_FILE")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	launcherLog = f
	os.Stderr = f
}

// RestartUI re-executes the launcher in place. When a game is running its state is written to a temporary slot and carried across the exec; the next process resumes and deletes that slot. Used when the display output changes and Ebiten's GBM backend has to choose a connector again.
func RestartUI(session *game.GameSession, launch *library.Game) error {
	env := make([]string, 0, len(os.Environ())+5)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "MINIME_LAUNCH_") || strings.HasPrefix(kv, "MINIME_RESTART_SLOT=") {
			continue
		}
		env = append(env, kv)
	}

	if session != nil && launch != nil {
		session.Pause()
		slot := 0
		for _, s := range session.Slots() {
			if s.Slot >= slot {
				slot = s.Slot + 1
			}
		}
		if err := session.SaveStateSlot(slot); err != nil {
			// Restart the UI rather than leaving the device on a display that
			// no longer exists; the user's last manual save is still there.
			fmt.Fprintf(os.Stderr, "restart: saving temporary state: %v\n", err)
		} else {
			env = append(env,
				"MINIME_LAUNCH_ROM="+launch.ROM,
				"MINIME_LAUNCH_CORE="+launch.CorePath,
				"MINIME_LAUNCH_TITLE="+launch.Title,
				"MINIME_LAUNCH_SLOT="+strconv.Itoa(slot),
				"MINIME_RESTART_SLOT="+strconv.Itoa(slot),
			)
		}
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve launcher executable: %w", err)
	}
	return syscall.Exec(exe, os.Args, env)
}

// PowerOff shuts the machine down, or restarts it when restart is set. Both endings share one path: the shutdown splash is drawn, the launcher lets go of the files it keeps open on the card, and only then is the power state asked for. init runs its shutdown runlevel afterwards, which flushes the FAT volumes and unmounts them; going straight to platform.RebootDevice or platform.PoweroffDevice leaves the card mounted and dirty, and makes the initramfs fsck it next boot. audioReady reports the shutdown jingle once the audio device is up, so the animation is never held back by audio; nil plays it without shell.Sound.
func PowerOff(audioReady func() (*shell.SoundEffects, bool), restart bool) error {
	if audioReady == nil {
		audioReady = func() (*shell.SoundEffects, bool) { return nil, true }
	}

	// Ebiten has released the display by now, so the shutdown animation can own
	// the framebuffer again.
	RunPreEbitenSplash(true, audioReady, "", nil)

	releaseCardForShutdown()
	_ = exec.Command("sync").Run()
	if restart {
		platform.RebootDevice()
	} else {
		platform.PoweroffDevice()
	}
	return nil
}

// releaseCardForShutdown drops this process's references to the system card so the shutdown runlevel can actually unmount it: the launcher's working directory and its log file (stdout/stderr, opened by init.d/minime) both live on the card, and either one keeps the FAT volume busy.
func releaseCardForShutdown() {
	if root := settings.AppRoot(); root != "." {
		if wd, err := os.Getwd(); err == nil && (wd == root || strings.HasPrefix(wd, root+"/")) {
			_ = os.Chdir("/")
		}
	}
	// Nothing useful can be logged after this point, and a held log file is
	// enough to keep the card from unmounting.
	if launcherLog != nil {
		_ = launcherLog.Close()
		launcherLog = nil
	}
	_ = syscall.Close(1)
	_ = syscall.Close(2)
}
