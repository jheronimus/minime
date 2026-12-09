package main

import (
	"archive/tar"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	updateRepo       = "jheronimus/minime"
	updateReleaseTag = "testing"
)

var updateAPIBase = "https://api.github.com"

// Update represents both the installed build and an available release.
type Update struct {
	Board        string    `json:"board"`
	Release      string    `json:"release"`
	MinimeCommit string    `json:"minime_commit"`
	Timestamp    string    `json:"timestamp"`
	Available    bool      `json:"-"`
	DownloadURL  string    `json:"-"`
	AssetSize    int64     `json:"-"`
	UpdatedAt    time.Time `json:"-"`
}

// RestartUI re-executes the launcher in place. When a game is running its
// state is written to a temporary slot and carried across the exec; the next
// process resumes and deletes that slot. Used when the display output changes
// and Ebiten's GBM backend has to choose a connector again.
func RestartUI(session *GameSession, req *LaunchRequest) error {
	if runtime.GOOS != "linux" {
		return nil
	}

	env := make([]string, 0, len(os.Environ())+5)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "MINIME_LAUNCH_") || strings.HasPrefix(kv, "MINIME_RESTART_SLOT=") {
			continue
		}
		env = append(env, kv)
	}

	if session != nil && req != nil {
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
				"MINIME_LAUNCH_ROM="+req.ROMPath,
				"MINIME_LAUNCH_CORE="+req.CorePath,
				"MINIME_LAUNCH_TITLE="+req.Title,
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

// PowerOff shuts the machine down, or restarts it when restart is set. Both
// endings share one path: the shutdown splash is drawn, the launcher lets go of
// the files it keeps open on the card, and only then is the power state asked
// for. init runs its shutdown runlevel afterwards, which flushes the FAT
// volumes and unmounts them; going straight to rebootDevice or poweroffDevice
// leaves the card mounted and dirty, and makes the initramfs fsck it next boot.
// audioReady reports the shutdown jingle once the audio device is up, so the
// animation is never held back by audio; nil plays it without sound.
func PowerOff(audioReady func() (*SoundEffects, bool), restart bool) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	if audioReady == nil {
		audioReady = func() (*SoundEffects, bool) { return nil, true }
	}

	// Ebiten has released the display by now, so the shutdown animation can own
	// the framebuffer again.
	runPreEbitenSplash(true, audioReady, "", nil)

	releaseCardForShutdown()
	_ = exec.Command("sync").Run()
	if restart {
		rebootDevice()
	} else {
		poweroffDevice()
	}
	return nil
}

// releaseCardForShutdown drops this process's references to the system card so
// the shutdown runlevel can actually unmount it: the launcher's working
// directory and its log file (stdout/stderr, opened by init.d/minime) both live
// on the card, and either one keeps the FAT volume busy.
func releaseCardForShutdown() {
	if root := appRoot(); root != "." {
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

// appRoot returns the persistent app directory root: /mnt/sdcard on
// handhelds, "." elsewhere.
func appRoot() string {
	if _, err := os.Stat("/mnt/sdcard"); err == nil {
		return "/mnt/sdcard"
	}
	return "."
}

// CheckDirs creates roms/<system>, bios, and saves directories if missing.
func CheckDirs(root string) error {
	for _, sys := range Systems {
		if err := os.MkdirAll(filepath.Join(root, "roms", sys), 0755); err != nil {
			return fmt.Errorf("create roms/%s: %w", sys, err)
		}
	}
	for _, dir := range []string{"bios", "saves", "screenshots"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	return nil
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

// DetectBoard identifies the handheld SoC board (h700, rk3326, rk3566).
func DetectBoard(rootDir string) (string, error) {
	matchBoard := func(s string) string {
		switch {
		case strings.Contains(s, "sun50i-h700"):
			return "h700"
		case strings.Contains(s, "rk3326"):
			return "rk3326"
		case strings.Contains(s, "rk3566"), strings.Contains(s, "rk3568"):
			return "rk3566"
		default:
			return ""
		}
	}

	if data, err := os.ReadFile("/proc/device-tree/compatible"); err == nil {
		compat := strings.ReplaceAll(string(data), "\x00", "\n")
		if b := matchBoard(compat); b != "" {
			return b, nil
		}
	}

	dtbBase := filepath.Base(filepath.Join(rootDir, ".minime", "dtb"))
	if b := matchBoard(dtbBase); b != "" {
		return b, nil
	}

	if data, err := os.ReadFile(filepath.Join(rootDir, ".minime", "manifest.json")); err == nil {
		var update Update
		if json.Unmarshal(data, &update) == nil && update.Board != "" {
			return update.Board, nil
		}
	}

	return "", fmt.Errorf("cannot detect board (os=%s)", runtime.GOOS)
}

// CheckUpdates queries the GitHub testing release to see if a newer build exists.
func CheckUpdates(ctx context.Context, rootDir string) (Update, error) {
	board, err := DetectBoard(rootDir)
	if err != nil {
		return Update{}, err
	}

	update := Update{Board: board}
	if data, err := os.ReadFile(filepath.Join(rootDir, ".minime", "manifest.json")); err == nil {
		_ = json.Unmarshal(data, &update)
	}
	update.Board = board

	url := fmt.Sprintf("%s/repos/%s/releases/tags/%s", strings.TrimRight(updateAPIBase, "/"), updateRepo, updateReleaseTag)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return update, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "minime-updater")

	ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()
	req = req.WithContext(ctx)
	resp, err := updateHTTP.Do(req)
	if err != nil {
		return update, fmt.Errorf("check release: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return update, fmt.Errorf("github api returned %s", resp.Status)
	}

	var rel struct {
		Assets []struct {
			Name               string `json:"name"`
			Size               int64  `json:"size"`
			UpdatedAt          string `json:"updated_at"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return update, fmt.Errorf("decode release: %w", err)
	}

	wantAsset := fmt.Sprintf("minime-alpine-%s.tar.zst", board)
	for _, a := range rel.Assets {
		if a.Name != wantAsset {
			continue
		}
		update.DownloadURL = a.BrowserDownloadURL
		update.AssetSize = a.Size
		if ts, err := time.Parse(time.RFC3339, a.UpdatedAt); err == nil {
			update.UpdatedAt = ts
		}
		break
	}
	if update.DownloadURL == "" {
		return update, fmt.Errorf("asset %s not found in %s release", wantAsset, updateReleaseTag)
	}

	localTime, err := time.Parse(time.RFC3339, update.Timestamp)
	if err != nil || update.UpdatedAt.IsZero() {
		update.Available = true
		return update, nil
	}
	// Allow 60s clock/build-upload skew after local manifest timestamp.
	update.Available = update.UpdatedAt.After(localTime.Add(60 * time.Second))
	return update, nil
}

// updateHTTP is the shared client for GitHub release traffic; deadlines come
// from per-request contexts.
var updateHTTP = &http.Client{}

const (
	updateCheckTimeout    = 15 * time.Second
	updateDownloadTimeout = 10 * time.Minute
)

// UpdateProgress reports ApplyUpdate state to UI callers.
type UpdateProgress struct {
	Phase   string // "download", "extract", "sync"
	Message string // display-ready status line
	Percent int    // 0-100 while known, -1 when indeterminate
}

// Update progress is one bar for the whole install: the download fills most of
// it, extraction follows, and applying finishes it. Report every phase as a
// slice of that single percentage, never as a bar of its own.
const (
	updateDownloadEnd = 80
	updateExtractEnd  = 95
)

// updatePercent maps a phase fraction into the single progress percentage.
func updatePercent(phase string, frac float64) int {
	frac = min(1, max(0, frac))
	switch phase {
	case "download":
		return int(frac * updateDownloadEnd)
	case "extract":
		return updateDownloadEnd + int(frac*(updateExtractEnd-updateDownloadEnd))
	default:
		return 100
	}
}

// ApplyUpdate downloads the testing archive and extracts it onto rootDir.
// Rebooting afterwards belongs to the caller (platform layer, cli).
func ApplyUpdate(ctx context.Context, rootDir string, update Update, progress func(UpdateProgress)) error {
	report := func(p UpdateProgress) {
		if progress != nil {
			progress(p)
		}
	}

	if update.DownloadURL == "" {
		return errors.New("missing update download URL")
	}

	updateDir := filepath.Join(rootDir, ".minime", "update")
	if err := os.MkdirAll(updateDir, 0755); err != nil {
		return fmt.Errorf("create update dir: %w", err)
	}
	archivePath := filepath.Join(updateDir, fmt.Sprintf("minime-alpine-%s.tar.zst", update.Board))

	report(UpdateProgress{Phase: "download", Message: "Downloading update...", Percent: 0})
	if err := downloadFile(ctx, update.DownloadURL, archivePath, update.AssetSize, report); err != nil {
		_ = os.Remove(archivePath)
		return err
	}

	report(UpdateProgress{Phase: "extract", Message: "Extracting update...", Percent: updateDownloadEnd})
	if err := extractTarZst(archivePath, rootDir, report); err != nil {
		return fmt.Errorf("extract update: %w", err)
	}

	if _, err := os.Stat(filepath.Join(rootDir, ".minime", "manifest.json")); err != nil {
		return fmt.Errorf("install incomplete: .minime/manifest.json missing")
	}
	_ = os.Remove(archivePath)

	report(UpdateProgress{Phase: "sync", Message: "Applying update...", Percent: updateExtractEnd})
	_ = exec.Command("sync").Run()
	report(UpdateProgress{Phase: "reboot", Message: "Rebooting now", Percent: 100})
	return nil
}

// progressReader counts copied bytes and reports progress every 5%.
type progressReader struct {
	r       io.Reader
	total   int64
	n       int64
	lastPct int
	report  func(UpdateProgress)
}

func (p *progressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	p.n += int64(n)
	if p.total > 0 && p.report != nil {
		if pct := updatePercent("download", float64(p.n)/float64(p.total)); pct != p.lastPct {
			p.lastPct = pct
			p.report(UpdateProgress{Phase: "download", Message: fmt.Sprintf("Downloading... %d%%", pct), Percent: pct})
		}
	}
	return n, err
}

func downloadFile(ctx context.Context, url, dst string, total int64, report func(UpdateProgress)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "minime-updater")

	ctx, cancel := context.WithTimeout(ctx, updateDownloadTimeout)
	defer cancel()
	req = req.WithContext(ctx)
	resp, err := updateHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed: %s", resp.Status)
	}
	if total <= 0 {
		total = resp.ContentLength
	}

	f, err := os.Create(dst)
	if err != nil {
		return fmt.Errorf("create archive: %w", err)
	}
	defer func() { _ = f.Close() }()

	if _, err := io.Copy(f, &progressReader{r: resp.Body, total: total, report: report}); err != nil {
		return fmt.Errorf("download: %w", err)
	}
	return f.Close()
}

func extractTarZst(archivePath, dstRoot string, report func(UpdateProgress)) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	// Extraction reads the archive sequentially, so consumed bytes track the
	// progress of the unpack and fill the rest of the single bar.
	var total int64
	if info, statErr := f.Stat(); statErr == nil {
		total = info.Size()
	}
	src := &extractReader{r: f, total: total, report: report}

	zr, err := zstd.NewReader(src)
	if err != nil {
		return err
	}
	defer zr.Close()

	root, err := os.OpenRoot(dstRoot)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		name := filepath.Clean(hdr.Name)
		if name == "." {
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, os.FileMode(hdr.Mode)&0777|0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := root.MkdirAll(filepath.Dir(name), 0755); err != nil {
				return err
			}
			tmp := name + ".tmp"
			out, err := root.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0777|0644)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil || closeErr != nil {
				_ = root.Remove(tmp)
				return cmp.Or(copyErr, closeErr)
			}
			if err := root.Rename(tmp, name); err != nil {
				_ = root.Remove(tmp)
				return err
			}
		case tar.TypeSymlink:
			if err := root.MkdirAll(filepath.Dir(name), 0755); err != nil {
				return err
			}
			_ = root.Remove(name)
			// Symlink creation stores the target verbatim and resolves nothing,
			// so it is safe outside Root; all content writes go through root,
			// which refuses to resolve links escaping the tree. Root.Symlink
			// would reject the archive's absolute targets (e.g. /run/resolv.conf).
			if err := os.Symlink(hdr.Linkname, filepath.Join(dstRoot, name)); err != nil {
				return fmt.Errorf("symlink %s -> %s: %w", name, hdr.Linkname, err)
			}
		}
	}
	return nil
}

// extractReader counts consumed archive bytes and reports extraction progress.
type extractReader struct {
	r      io.Reader
	total  int64
	n      int64
	last   int
	report func(UpdateProgress)
}

func (e *extractReader) Read(buf []byte) (int, error) {
	n, err := e.r.Read(buf)
	e.n += int64(n)
	if e.report != nil && e.total > 0 {
		if pct := updatePercent("extract", float64(e.n)/float64(e.total)); pct != e.last {
			e.last = pct
			e.report(UpdateProgress{Phase: "extract", Message: fmt.Sprintf("Extracting... %d%%", pct), Percent: pct})
		}
	}
	return n, err
}

// The settings replica: the boot card's .minime/config is the live copy, and
// the data card keeps a mirror of it, so reflashing the boot card can restore
// Wi-Fi, Bluetooth, the ScreenScraper account and interface preferences from
// the data card.
const (
	configSyncedMarker = ".synced"
	// replicaMarker marks the data card's config as this device's mirror. A card
	// from another system can also carry a .minime/config, and its settings must
	// never be applied here.
	replicaMarker     = ".minime-data"
	bluetoothStateRel = "bluetooth/state.fs"
)

// settingsDecision is what the two config trees say about each other.
type settingsDecision struct {
	pull  bool          // the data card's copy is the one to apply
	fresh bool          // the boot card has never synced (fresh flash)
	age   time.Duration // data copy relative to the boot card's copy
	files int
}

// compareSettings inspects the config trees of both cards. ok is false when
// the data card carries no settings at all.
func compareSettings(sys, data Card) (d settingsDecision, ok bool) {
	dataTime, files, hasData := newestFileTime(data.ConfigDir())
	if !hasData {
		return d, false
	}
	d.files = files

	sysTime, _, hasSys := newestFileTime(sys.ConfigDir())
	if hasSys {
		d.age = dataTime.Sub(sysTime)
	}
	if _, err := os.Stat(filepath.Join(sys.ConfigDir(), configSyncedMarker)); err != nil {
		// The boot card has never been synced: a freshly flashed card, whose
		// settings.json was just recreated with defaults. Offer the data
		// card's copy regardless of dates.
		d.pull, d.fresh = true, true
		return d, true
	}
	if !hasSys || d.age > time.Minute {
		d.pull = true
	}
	return d, true
}

// describeAge phrases the difference between the two settings copies.
func describeAge(d time.Duration) string {
	dir := "newer"
	if d < 0 {
		dir, d = "older", -d
	}
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%s by %d min", dir, int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%s by %d hours", dir, int(d.Hours()))
	default:
		return fmt.Sprintf("%s by %d days", dir, int(d.Hours()/24))
	}
}

// newestFileTime returns the newest modification time and file count of a
// tree.
func newestFileTime(root string) (time.Time, int, bool) {
	var newest time.Time
	count := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		count++
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	if count == 0 {
		return time.Time{}, 0, false
	}
	return newest, count, true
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

// unmountBluetoothState detaches the live bluetooth state mount so a config
// tree copy can replace it on disk. restore remounts it; live reports whether
// the state file was detached (and may therefore be copied).
func unmountBluetoothState(sys Card) (restore func(), live bool) {
	if !isMountpoint(bluetoothMount) {
		return func() {}, false
	}
	_ = exec.Command("umount", bluetoothMount).Run()
	if isMountpoint(bluetoothMount) {
		return func() {}, false
	}
	return func() { _ = mountBluetoothState(sys.ConfigDir()) }, true
}

// copyConfigTree mirrors src's config tree into dst. While the bluetooth state
// filesystem is still mounted, its live state file is skipped.
func copyConfigTree(src, dst Card, skipBluetooth bool) error {
	return filepath.WalkDir(src.ConfigDir(), func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, relErr := filepath.Rel(src.ConfigDir(), path)
		if relErr != nil || rel == "." {
			return nil
		}
		if skipBluetooth && rel == filepath.FromSlash(bluetoothStateRel) {
			return nil
		}
		target := filepath.Join(dst.ConfigDir(), rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		return copyFile(path, target)
	})
}

// syncSettings copies the live boot-card settings onto the data card.
func syncSettings(sys, data Card) error {
	restore, live := unmountBluetoothState(sys)
	defer restore()
	if err := copyConfigTree(sys, data, !live); err != nil {
		return err
	}
	if err := writeMarker(data, replicaMarker); err != nil {
		return err
	}
	return writeMarker(sys, configSyncedMarker)
}

// restoreSettings replaces the live boot-card settings with the data-card copy.
func restoreSettings(sys, data Card) error {
	restore, live := unmountBluetoothState(sys)
	defer restore()
	if err := copyConfigTree(data, sys, !live); err != nil {
		return err
	}
	return writeMarker(sys, configSyncedMarker)
}

// isReplica reports whether the data card's config is this device's mirror.
func isReplica(card Card) bool {
	return fileExists(filepath.Join(card.ConfigDir(), replicaMarker))
}

// writeMarker stamps a marker file in the card's config directory.
func writeMarker(card Card, name string) error {
	if err := os.MkdirAll(card.ConfigDir(), 0755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(card.ConfigDir(), name),
		[]byte(time.Now().Format(time.RFC3339)+"\n"), 0644)
}
