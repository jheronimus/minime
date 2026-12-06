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
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	updateRepo       = "jheronimus/minime"
	updateReleaseTag = "testing"
	updateAPIBase    = "https://api.github.com"
)

// Manifest describes the installed OS build in .minime/manifest.json.
type Manifest struct {
	Board        string `json:"board"`
	Release      string `json:"release"`
	MinimeCommit string `json:"minime_commit"`
	Timestamp    string `json:"timestamp"`
}

// UpdateInfo describes an available testing release check result.
type UpdateInfo struct {
	Available   bool
	Board       string
	LocalCommit string
	DownloadURL string
	AssetSize   int64
	UpdatedAt   time.Time
}

type githubRelease struct {
	Assets []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	UpdatedAt          string `json:"updated_at"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// DetectBoard identifies the handheld SoC board (h700, rk3326, rk3566).
func DetectBoard(rootDir string) (string, error) {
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

	if m, err := ReadManifest(rootDir); err == nil && m.Board != "" {
		return m.Board, nil
	}

	return "", fmt.Errorf("cannot detect board (os=%s)", runtime.GOOS)
}

func matchBoard(s string) string {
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

// ReadManifest reads .minime/manifest.json under rootDir.
func ReadManifest(rootDir string) (Manifest, error) {
	var m Manifest
	data, err := os.ReadFile(filepath.Join(rootDir, ".minime", "manifest.json"))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	return m, nil
}

// CheckUpdate queries the GitHub testing release to see if a newer build exists.
func CheckUpdate(ctx context.Context, rootDir string) (UpdateInfo, error) {
	return checkUpdateWithBase(ctx, rootDir, updateAPIBase)
}

func checkUpdateWithBase(ctx context.Context, rootDir, apiBase string) (UpdateInfo, error) {
	board, err := DetectBoard(rootDir)
	if err != nil {
		return UpdateInfo{}, err
	}

	local, _ := ReadManifest(rootDir)
	info := UpdateInfo{
		Board:       board,
		LocalCommit: local.MinimeCommit,
	}

	url := fmt.Sprintf("%s/repos/%s/releases/tags/%s", strings.TrimRight(apiBase, "/"), updateRepo, updateReleaseTag)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return info, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "minime-updater")

	ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()
	req = req.WithContext(ctx)
	resp, err := updateHTTP.Do(req)
	if err != nil {
		return info, fmt.Errorf("check release: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return info, fmt.Errorf("github api returned %s", resp.Status)
	}

	var rel githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return info, fmt.Errorf("decode release: %w", err)
	}

	wantAsset := fmt.Sprintf("minime-alpine-%s.tar.zst", board)
	for _, a := range rel.Assets {
		if a.Name != wantAsset {
			continue
		}
		info.DownloadURL = a.BrowserDownloadURL
		info.AssetSize = a.Size
		if ts, err := time.Parse(time.RFC3339, a.UpdatedAt); err == nil {
			info.UpdatedAt = ts
		}
		break
	}
	if info.DownloadURL == "" {
		return info, fmt.Errorf("asset %s not found in %s release", wantAsset, updateReleaseTag)
	}

	localTime, err := time.Parse(time.RFC3339, local.Timestamp)
	if err != nil || info.UpdatedAt.IsZero() {
		info.Available = true
		return info, nil
	}
	// Allow 60s clock/build-upload skew after local manifest timestamp.
	info.Available = info.UpdatedAt.After(localTime.Add(60 * time.Second))
	return info, nil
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

// UpdateSession drives a testing-release update. The menu checks, asks for
// confirmation and then applies; -update does both in one pass. Neither owns
// the flow, so both report through the same progress bar.
type UpdateSession struct {
	rootDir string
	info    UpdateInfo
}

// NewUpdateSession returns a session for the given app root.
func NewUpdateSession(rootDir string) *UpdateSession {
	return &UpdateSession{rootDir: rootDir}
}

// Check looks for a newer testing release and remembers it for Apply.
func (s *UpdateSession) Check(ctx context.Context) (UpdateInfo, error) {
	info, err := CheckUpdate(ctx, s.rootDir)
	if err != nil {
		return UpdateInfo{}, err
	}
	s.info = info
	return info, nil
}

// Pending reports the release Check found, if any.
func (s *UpdateSession) Pending() (UpdateInfo, bool) {
	return s.info, s.info.Available
}

// Apply installs the release Check found. Rebooting belongs to the caller:
// the menu reboots through the platform layer, the CLI after it exits the GUI.
func (s *UpdateSession) Apply(ctx context.Context, progress func(UpdateProgress)) error {
	if s.info.DownloadURL == "" {
		return errors.New("no update to apply")
	}
	return ApplyUpdate(ctx, s.rootDir, s.info, progress)
}

// ApplyUpdate downloads the testing archive and extracts it onto rootDir.
// Rebooting afterwards belongs to the caller (platform layer, cli).
func ApplyUpdate(ctx context.Context, rootDir string, info UpdateInfo, progress func(UpdateProgress)) error {
	report := func(p UpdateProgress) {
		if progress != nil {
			progress(p)
		}
	}

	if info.DownloadURL == "" {
		return errors.New("missing update download URL")
	}

	updateDir := filepath.Join(rootDir, ".minime", "update")
	if err := os.MkdirAll(updateDir, 0755); err != nil {
		return fmt.Errorf("create update dir: %w", err)
	}
	archivePath := filepath.Join(updateDir, fmt.Sprintf("minime-alpine-%s.tar.zst", info.Board))

	report(UpdateProgress{Phase: "download", Message: "Downloading update...", Percent: 0})
	if err := downloadFile(ctx, info.DownloadURL, archivePath, info.AssetSize, report); err != nil {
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
	report(UpdateProgress{Phase: "reboot", Message: "Update installed. Rebooting...", Percent: 100})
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

// formatFAT32 writes a fresh FAT32 filesystem labelled "roms".
func formatFAT32(dev string) error {
	bin, err := exec.LookPath("mkfs.vfat")
	if err != nil {
		bin = "/sbin/mkfs.vfat"
	}
	out, err := exec.Command(bin, "-F", "32", "-n", dataCardLabel, dev).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mkfs.vfat %s: %w: %s", dev, err, strings.TrimSpace(string(out)))
	}
	return nil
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
	bluetoothMount    = "/var/lib/bluetooth"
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

// syncConfigTree mirrors src into dst, replacing files. BlueZ's address-named
// state paths contain colons, so its database stays in an ext2 image on FAT32.
// The live image is copied only when it can be unmounted, to avoid a torn copy.
// btConfigDir is the boot card's config dir, whose state image is remounted
// afterwards.
func syncConfigTree(src, dst, btConfigDir string) (skipped []string, err error) {
	btUnmounted := false
	if isMountpoint(bluetoothMount) {
		_ = exec.Command("umount", bluetoothMount).Run()
		btUnmounted = !isMountpoint(bluetoothMount)
		defer func() {
			if btUnmounted {
				_ = mountBluetoothState(btConfigDir)
			}
		}()
	}
	if !btUnmounted && isMountpoint(bluetoothMount) {
		skipped = append(skipped, bluetoothStateRel)
	}

	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, relErr := filepath.Rel(src, path)
		if relErr != nil || rel == "." {
			return nil
		}
		if !btUnmounted && rel == filepath.FromSlash(bluetoothStateRel) {
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		if copyErr := copyFile(path, target); copyErr != nil {
			return copyErr
		}
		return nil
	})
	return skipped, err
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

// mountBluetoothState loop-mounts the boot card's pairing database, the same
// way the bluetooth init script does.
func mountBluetoothState(configDir string) error {
	img := filepath.Join(configDir, "bluetooth", "state.fs")
	if !fileExists(img) {
		return nil
	}
	_ = os.MkdirAll(bluetoothMount, 0755)
	return exec.Command("mount", "-o", "loop,noatime", img, bluetoothMount).Run()
}

// isReplica reports whether the data card's config is this device's mirror.
func isReplica(card Card) bool {
	return fileExists(filepath.Join(card.ConfigDir(), replicaMarker))
}

// markReplica marks the data card's config as this device's settings mirror.
func markReplica(card Card) error {
	if err := os.MkdirAll(card.ConfigDir(), 0755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(card.ConfigDir(), replicaMarker),
		[]byte(time.Now().Format(time.RFC3339)+"\n"), 0644)
}

// markSynced records that the boot card's settings have been reconciled with
// the data card.
func markSynced(card Card) error {
	if err := os.MkdirAll(card.ConfigDir(), 0755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(card.ConfigDir(), configSyncedMarker),
		[]byte(time.Now().Format(time.RFC3339)+"\n"), 0644)
}
