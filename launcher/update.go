package main

import (
	"archive/tar"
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
	OS           string `json:"os"`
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

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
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

// ApplyUpdate downloads the testing archive, extracts it onto rootDir, and reboots on Linux.
func ApplyUpdate(ctx context.Context, rootDir string, info UpdateInfo, progress func(string)) error {
	report := func(msg string) {
		if progress != nil {
			progress(msg)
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

	report("Downloading update...")
	if err := downloadFile(ctx, info.DownloadURL, archivePath, info.AssetSize, report); err != nil {
		_ = os.Remove(archivePath)
		return err
	}

	report("Extracting update...")
	if err := extractTarZst(archivePath, rootDir); err != nil {
		return fmt.Errorf("extract update: %w", err)
	}

	if _, err := os.Stat(filepath.Join(rootDir, ".minime", "manifest.json")); err != nil {
		return fmt.Errorf("install incomplete: .minime/manifest.json missing")
	}
	_ = os.Remove(archivePath)

	report("Syncing & rebooting...")
	if runtime.GOOS == "linux" {
		_ = exec.Command("sync").Run()
		_ = exec.Command("reboot").Run()
	}
	return nil
}

func downloadFile(ctx context.Context, url, dst string, total int64, report func(string)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "minime-updater")

	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Do(req)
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

	buf := make([]byte, 64*1024)
	var written int64
	lastPct := -1
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return fmt.Errorf("write archive: %w", werr)
			}
			written += int64(n)
			if total > 0 {
				pct := int(written * 100 / total)
				if pct != lastPct && pct%5 == 0 {
					lastPct = pct
					report(fmt.Sprintf("Downloading... %d%%", pct))
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("read download: %w", rerr)
		}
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

	absRoot, err := filepath.Abs(dstRoot)
	if err != nil {
		return err
	}

	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		cleanName := filepath.Clean(hdr.Name)
		if cleanName == "." {
			continue
		}
		target := filepath.Join(absRoot, cleanName)
		if !strings.HasPrefix(target, absRoot+string(filepath.Separator)) {
			return fmt.Errorf("illegal archive path: %s", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)&0777|0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			tmp := target + ".tmp"
			out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0777|0644)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil {
				_ = os.Remove(tmp)
				return copyErr
			}
			if closeErr != nil {
				_ = os.Remove(tmp)
				return closeErr
			}
			if err := os.Rename(tmp, target); err != nil {
				_ = os.Remove(tmp)
				return err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			_ = os.Remove(target)
			_ = os.Symlink(hdr.Linkname, target)
		}
	}
	return nil
}
