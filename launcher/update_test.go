package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func buildTarZst(t *testing.T, entries func(tw *tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	entries(tw)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeTarEntries(t *testing.T, tw *tar.Writer, hdr *tar.Header, body string) {
	t.Helper()
	hdr.ModTime = time.Now()
	hdr.Size = int64(len(body))
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if body != "" {
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
}

func extractTestArchive(t *testing.T, data []byte, dst string) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "update.tar.zst")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	return extractTarZst(path, dst, nil)
}

func TestExtractTarZst(t *testing.T) {
	data := buildTarZst(t, func(tw *tar.Writer) {
		writeTarEntries(t, tw, &tar.Header{Name: "usr", Typeflag: tar.TypeDir, Mode: 0o755}, "")
		writeTarEntries(t, tw, &tar.Header{Name: "usr/bin", Typeflag: tar.TypeDir, Mode: 0o755}, "")
		writeTarEntries(t, tw, &tar.Header{Name: "usr/bin/minime", Typeflag: tar.TypeReg, Mode: 0o644}, "binary")
		// Relative symlink, like busybox links in the shipped archives.
		writeTarEntries(t, tw, &tar.Header{Name: "usr/bin/launcher", Typeflag: tar.TypeSymlink, Linkname: "minime"}, "")
		// Absolute symlink, like etc/resolv.conf -> /run/resolv.conf.
		writeTarEntries(t, tw, &tar.Header{Name: "etc/resolv.conf", Typeflag: tar.TypeSymlink, Linkname: "/run/resolv.conf"}, "")
	})

	root := t.TempDir()
	if err := extractTestArchive(t, data, root); err != nil {
		t.Fatalf("extractTarZst: %v", err)
	}

	if got, err := os.ReadFile(filepath.Join(root, "usr", "bin", "minime")); err != nil || string(got) != "binary" {
		t.Fatalf("regular file = %q, %v", got, err)
	}
	if link, err := os.Readlink(filepath.Join(root, "usr", "bin", "launcher")); err != nil || link != "minime" {
		t.Fatalf("relative symlink = %q, %v", link, err)
	}
	if link, err := os.Readlink(filepath.Join(root, "etc", "resolv.conf")); err != nil || link != "/run/resolv.conf" {
		t.Fatalf("absolute symlink = %q, %v", link, err)
	}
}

func TestExtractTarZstRejectsEscape(t *testing.T) {
	data := buildTarZst(t, func(tw *tar.Writer) {
		writeTarEntries(t, tw, &tar.Header{Name: "../outside", Typeflag: tar.TypeReg, Mode: 0o644}, "escaped")
	})

	root := t.TempDir()
	if err := extractTestArchive(t, data, root); err == nil {
		t.Fatalf("expected path traversal to be rejected")
	}
	if _, err := os.Stat(filepath.Join(root, "..", "outside")); !os.IsNotExist(err) {
		t.Fatalf("file escaped the extraction root")
	}
}

func TestExtractTarZstConfinesSymlinkWrites(t *testing.T) {
	escapeDir := filepath.Join(t.TempDir(), "escape")
	data := buildTarZst(t, func(tw *tar.Writer) {
		writeTarEntries(t, tw, &tar.Header{Name: "evil", Typeflag: tar.TypeSymlink, Linkname: escapeDir}, "")
		writeTarEntries(t, tw, &tar.Header{Name: "evil/pwned", Typeflag: tar.TypeReg, Mode: 0o644}, "escaped")
	})

	root := t.TempDir()
	if err := extractTestArchive(t, data, root); err == nil {
		t.Fatalf("expected write through escaping symlink to be rejected")
	}
	if _, err := os.Stat(escapeDir); !os.IsNotExist(err) {
		t.Fatalf("write escaped through symlink")
	}
}

func TestUpdatePercentIsSingleMonotonicBar(t *testing.T) {
	// One bar covers the whole install: download, extraction, then applying.
	steps := []struct {
		phase string
		frac  float64
		want  int
	}{
		{"download", 0, 0},
		{"download", 0.5, 40},
		{"download", 1, updateDownloadEnd},
		{"extract", 0, updateDownloadEnd},
		{"extract", 0.5, (updateDownloadEnd + updateExtractEnd) / 2},
		{"extract", 1, updateExtractEnd},
		{"sync", 0, 100},
	}
	last := -1
	for _, s := range steps {
		got := updatePercent(s.phase, s.frac)
		if got != s.want {
			t.Errorf("updatePercent(%q, %v) = %d, want %d", s.phase, s.frac, got, s.want)
		}
		if got < last {
			t.Errorf("progress went backwards: %d after %d", got, last)
		}
		last = got
	}
}

func TestCheckUpdateWithMockServer(t *testing.T) {
	root := t.TempDir()
	minimeDir := filepath.Join(root, ".minime")
	if err := os.MkdirAll(minimeDir, 0755); err != nil {
		t.Fatal(err)
	}

	localTime := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	manifest, _ := json.Marshal(Update{
		Board:        "h700",
		Release:      "testing",
		MinimeCommit: "abc123",
		Timestamp:    localTime.Format(time.RFC3339),
	})
	if err := os.WriteFile(filepath.Join(minimeDir, "manifest.json"), manifest, 0644); err != nil {
		t.Fatal(err)
	}

	var assetUpdated time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"assets": []map[string]any{
				{
					"name":                 "minime-alpine-h700.tar.zst",
					"size":                 1024,
					"updated_at":           assetUpdated.Format(time.RFC3339),
					"browser_download_url": "http://example.invalid/minime-alpine-h700.tar.zst",
				},
			},
		})
	}))
	defer srv.Close()
	oldBase := updateAPIBase
	updateAPIBase = srv.URL
	defer func() { updateAPIBase = oldBase }()

	assetUpdated = localTime.Add(5 * time.Minute)
	info, err := CheckUpdates(context.Background(), root)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !info.Available {
		t.Fatalf("expected update to be available")
	}

	assetUpdated = localTime
	info, err = CheckUpdates(context.Background(), root)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.Available {
		t.Fatalf("expected update not to be available")
	}
}

func TestMenuUpdateProgressScreen(t *testing.T) {
	m := NewMenu(MenuConfig{WiFi: newStubWiFi(), BT: newStubBluetooth()})
	m.Open(false, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	m.upd.mu.Lock()
	m.upd.pending = &Update{Available: true, Board: "h700", DownloadURL: srv.URL, AssetSize: 1}
	m.upd.mu.Unlock()
	m.updOverlay = updConfirm
	m.cur().cursor = 0

	// A on "Install & Reboot" switches to the dedicated progress screen.
	if act := m.updateConfirm(1 << DeviceIDJoypadA); act != MenuResultNone {
		t.Fatalf("expected MenuResultNone, got %v", act)
	}
	if m.updOverlay != updProgress || !m.isBusy() {
		t.Fatalf("expected progress overlay with install in flight, overlay=%v busy=%v", m.updOverlay, m.isBusy())
	}

	// Input is locked on the progress screen: nothing navigates or cancels.
	if act := m.Update(0); act != MenuResultNone {
		t.Fatalf("progress screen must swallow input, got %v", act)
	}
	if m.updOverlay != updProgress {
		t.Fatalf("progress overlay changed by input, overlay=%v", m.updOverlay)
	}

	// The failed install returns to the dialog with the error surfaced.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.Update(0) // applies the result the install worker posts
		if m.updOverlay == updConfirm && !m.isBusy() && m.getStatus() != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if m.updOverlay != updConfirm || m.isBusy() {
		t.Fatalf("expected return to confirm dialog after failure, overlay=%v busy=%v", m.updOverlay, m.isBusy())
	}
	if st := m.getStatus(); !strings.Contains(st, "Update failed") {
		t.Fatalf("expected failure status, got %q", st)
	}

	// Cancel returns to main and clears the flow.
	if act := m.updateConfirm(1 << DeviceIDJoypadB); act != MenuResultNone || m.updOverlay != updNone || m.page != menuPageMain {
		t.Fatalf("expected back on main, page=%v overlay=%v act=%v", m.page, m.updOverlay, act)
	}
}
