// OTA update implementation: board detection, GitHub release check,
// download, tar.zst extraction and apply with progress reporting.
package boot

import (
	"archive/tar"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jheronimus/minime/launcher/settings"
	"github.com/jheronimus/minime/launcher/shell"

	"github.com/klauspost/compress/zstd"
)

const (
	updateRepo       = "jheronimus/minime"
	updateReleaseTag = "testing"
)

var updateAPIBase = "https://api.github.com"

// shell.Update and shell.UpdateProgress live in the shell package: they are the display model the update page renders.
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
		var update shell.Update
		if json.Unmarshal(data, &update) == nil && update.Board != "" {
			return update.Board, nil
		}
	}

	return "", errors.New("cannot detect board")
}

// CheckUpdates queries the GitHub testing release to see if a newer build exists.
func CheckUpdates(ctx context.Context, rootDir string) (shell.Update, error) {
	board, err := DetectBoard(rootDir)
	if err != nil {
		return shell.Update{}, err
	}

	update := shell.Update{Board: board}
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
			State              string `json:"state"`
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
		if a.State != "" && a.State != "uploaded" {
			return update, errors.New("the testing release is still being published — try again shortly")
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

// updateErrorText turns a transport timeout into a short message for the UI.
func updateErrorText(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || os.IsTimeout(err) {
		return "GitHub did not respond — check the network"
	}
	return err.Error()
}

const (
	updateCheckTimeout    = 15 * time.Second
	updateDownloadTimeout = 10 * time.Minute
)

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

// ApplyUpdate downloads the testing archive and extracts it onto rootDir. Rebooting afterwards belongs to the caller (platform layer, cli).
func ApplyUpdate(ctx context.Context, rootDir string, update shell.Update, progress func(shell.UpdateProgress)) error {
	report := func(p shell.UpdateProgress) {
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

	report(shell.UpdateProgress{Phase: "download", Message: "Downloading update...", Percent: 0})
	if err := downloadFile(ctx, update.DownloadURL, archivePath, update.AssetSize, report); err != nil {
		_ = os.Remove(archivePath)
		return err
	}

	report(shell.UpdateProgress{Phase: "extract", Message: "Extracting update...", Percent: updateDownloadEnd})
	if err := extractTarZst(archivePath, rootDir, report); err != nil {
		return fmt.Errorf("extract update: %w", err)
	}

	if _, err := os.Stat(filepath.Join(rootDir, ".minime", "manifest.json")); err != nil {
		return errors.New("install incomplete: .minime/manifest.json missing")
	}
	_ = os.Remove(archivePath)

	report(shell.UpdateProgress{Phase: "sync", Message: "Applying update...", Percent: updateExtractEnd})
	_ = exec.Command("sync").Run()
	report(shell.UpdateProgress{Phase: "reboot", Message: "Rebooting now", Percent: 100})
	return nil
}

// progressReader counts copied bytes and reports progress every 5%. phase is
// the updatePercent bucket ("download"/"extract"); label is its gerund for the
// progress message ("Downloading"/"Extracting").
type progressReader struct {
	r       io.Reader
	phase   string
	label   string
	total   int64
	n       int64
	lastPct int
	report  func(shell.UpdateProgress)
}

func (p *progressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	p.n += int64(n)
	if p.total > 0 && p.report != nil {
		if pct := updatePercent(p.phase, float64(p.n)/float64(p.total)); pct != p.lastPct {
			p.lastPct = pct
			p.report(shell.UpdateProgress{Phase: p.phase, Message: fmt.Sprintf("%s... %d%%", p.label, pct), Percent: pct})
		}
	}
	return n, err
}

func downloadFile(ctx context.Context, url, dst string, total int64, report func(shell.UpdateProgress)) error {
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

	if _, err := io.Copy(f, &progressReader{r: resp.Body, phase: "download", label: "Downloading", total: total, report: report}); err != nil {
		return fmt.Errorf("download: %w", err)
	}
	return f.Close()
}

func extractTarZst(archivePath, dstRoot string, report func(shell.UpdateProgress)) error {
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
	src := &progressReader{r: f, phase: "extract", label: "Extracting", total: total, report: report}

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

// Updater owns the interactive OTA flow's state: the pending release found by
// a check and the live install progress. The background workers run here; the
// menu's update pages only render this state and forward button presses.
// Hooks are wired once by the menu: setStatus reports check outcomes, setBusy
// gates menu navigation, onMain marshals navigation onto the UI goroutine.
type Updater struct {
	mu       sync.Mutex
	pending  *shell.Update
	progress shell.UpdateProgress

	onMain    func(fn func())
	setStatus func(string)
	setBusy   func(bool)
}

func NewUpdater(onMain func(fn func()), setStatus func(string), setBusy func(bool)) *Updater {
	return &Updater{onMain: onMain, setStatus: setStatus, setBusy: setBusy}
}

// Check looks up the testing release in the background. A failed or up-to-date check reports through status; an available release is stored as pending and navigate runs on the UI goroutine to open the confirm page.
func (u *Updater) Check(navigate func()) {
	u.setStatus("Checking for testing release...")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		update, err := CheckUpdates(ctx, settings.AppRoot())
		u.setBusy(false)
		if err != nil {
			fmt.Fprintf(os.Stderr, "update: check failed: %v\n", err)
			u.setStatus("Update check failed: " + updateErrorText(err))
			return
		}
		if !update.Available {
			u.setStatus("Already up to date")
			return
		}
		u.mu.Lock()
		u.pending = &update
		u.mu.Unlock()
		u.onMain(func() {
			u.setStatus("")
			navigate()
		})
	}()
}

// Pending returns the available release, nil when the check found none.
func (u *Updater) Pending() *shell.Update {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.pending == nil || !u.pending.Available {
		return nil
	}
	update := *u.pending
	return &update
}

// Progress returns the live install progress.
func (u *Updater) Progress() shell.UpdateProgress {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.progress
}

// Apply installs the pending release in the background, streaming progress. start runs synchronously so the caller can switch to the progress page; a failed install reports through fail on the UI goroutine; a successful one ends in reboot.
func (u *Updater) Apply(start func(), fail func(error), reboot func()) {
	u.mu.Lock()
	pending := u.pending
	u.progress = shell.UpdateProgress{Phase: "download", Message: "Starting update...", Percent: -1}
	u.mu.Unlock()
	if pending == nil {
		return
	}
	go func() {
		err := ApplyUpdate(context.Background(), settings.AppRoot(), *pending, func(p shell.UpdateProgress) {
			u.mu.Lock()
			u.progress = p
			u.mu.Unlock()
		})
		u.setBusy(false)
		if err != nil {
			fmt.Fprintf(os.Stderr, "update: install failed: %v\n", err)
			u.mu.Lock()
			u.progress = shell.UpdateProgress{}
			u.mu.Unlock()
			u.onMain(func() { fail(errors.New(updateErrorText(err))) })
			return
		}
		u.mu.Lock()
		u.progress = shell.UpdateProgress{Phase: "reboot", Message: "Rebooting now", Percent: -1}
		u.mu.Unlock()
		reboot()
	}()
	if start != nil {
		start()
	}
}
