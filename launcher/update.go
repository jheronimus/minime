package main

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

	report(UpdateProgress{Phase: "download", Message: "Downloading update...", Percent: -1})
	if err := downloadFile(ctx, info.DownloadURL, archivePath, info.AssetSize, report); err != nil {
		_ = os.Remove(archivePath)
		return err
	}

	report(UpdateProgress{Phase: "extract", Message: "Extracting update...", Percent: -1})
	if err := extractTarZst(archivePath, rootDir); err != nil {
		return fmt.Errorf("extract update: %w", err)
	}

	if _, err := os.Stat(filepath.Join(rootDir, ".minime", "manifest.json")); err != nil {
		return fmt.Errorf("install incomplete: .minime/manifest.json missing")
	}
	_ = os.Remove(archivePath)

	report(UpdateProgress{Phase: "sync", Message: "Syncing filesystems...", Percent: -1})
	_ = exec.Command("sync").Run()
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
		if pct := int(p.n * 100 / p.total); pct != p.lastPct && pct%5 == 0 {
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

func extractTarZst(archivePath, dstRoot string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	zr, err := zstd.NewReader(f)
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
