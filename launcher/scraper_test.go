package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// stubScraperEnv points the screenscraper client at baseURL with developer
// credentials filled in, restoring the originals after the test.
func stubScraperEnv(t *testing.T, baseURL string) {
	t.Helper()
	oldBase, oldID, oldPass, oldInterval, oldOffline := ssBaseURL, ssDevID, ssDevPassword, ssMinInterval, ssOfflineWait
	ssBaseURL, ssDevID, ssDevPassword, ssMinInterval, ssOfflineWait = baseURL, "dev", "devpass", 0, 50*time.Millisecond
	t.Cleanup(func() {
		ssBaseURL, ssDevID, ssDevPassword, ssMinInterval, ssOfflineWait = oldBase, oldID, oldPass, oldInterval, oldOffline
	})
}

// testPNG encodes a small gradient PNG for media download stubs.
func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			img.Set(x, y, color.RGBA{uint8(x * 30), uint8(y * 40), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", d)
}

func TestSSGameInfoQueryParams(t *testing.T) {
	var query map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		_, _ = io.WriteString(w, `{"response":{"jeu":{"medias":[{"type":"ss","parent":"jeu","url":"http://x/1.png","format":"png","region":"wor"}]}}}`)
	}))
	defer srv.Close()
	stubScraperEnv(t, srv.URL+"/api2/jeuInfos.php")

	rom := filepath.Join(t.TempDir(), "Super Game (USA).sfc")
	content := []byte("romdata")
	if err := os.WriteFile(rom, content, 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}

	medias, err := ssGameInfo(context.Background(), "user", "pass", "sfc", rom)
	if err != nil {
		t.Fatalf("ssGameInfo: %v", err)
	}
	if len(medias) != 1 || medias[0].Type != "ss" || medias[0].URL != "http://x/1.png" {
		t.Fatalf("unexpected medias: %+v", medias)
	}

	want := map[string]string{
		"output":      "json",
		"devid":       "dev",
		"devpassword": "devpass",
		"softname":    "minime",
		"ssid":        "user",
		"sspassword":  "pass",
		"romtype":     "rom",
		"romnom":      "Super Game (USA).sfc",
		"romtaille":   "7",
		"systemeid":   "4", // sfc
	}
	for k, v := range want {
		if got := query[k]; len(got) != 1 || got[0] != v {
			t.Errorf("query[%s] = %v, want [%s]", k, got, v)
		}
	}
	sha1Sum := sha1.Sum(content)
	if got := query["sha1"]; len(got) != 1 || got[0] != strings.ToUpper(hex.EncodeToString(sha1Sum[:])) {
		t.Errorf("sha1 = %v", got)
	}
	md5Sum := md5.Sum(content)
	if got := query["md5"]; len(got) != 1 || got[0] != strings.ToUpper(hex.EncodeToString(md5Sum[:])) {
		t.Errorf("md5 = %v", got)
	}
	wantCRC := fmt.Sprintf("%08X", crc32.ChecksumIEEE(content))
	if got := query["crc"]; len(got) != 1 || got[0] != wantCRC {
		t.Errorf("crc = %v, want %s", got, wantCRC)
	}
}

func TestSSHashROMZipHashes(t *testing.T) {
	inner := []byte("the real rom payload")
	zr := filepath.Join(t.TempDir(), "game.zip")
	f, err := os.Create(zr)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(f)
	for i, name := range []string{"metadata.xml", "game.bin"} {
		payload := inner
		if i == 0 {
			payload = []byte("<xml/>")
		}
		fh := &zip.FileHeader{Name: name}
		w, err := zw.CreateHeader(fh)
		if err != nil {
			t.Fatalf("zip create: %v", err)
		}
		if _, err := w.Write(payload); err != nil {
			t.Fatalf("zip write: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("file close: %v", err)
	}

	h, err := ssHashROM(zr)
	if err != nil {
		t.Fatalf("ssHashROM: %v", err)
	}
	// Every hash must describe the same artifact: the stored zip. A mixed
	// container/inner fingerprint can never match a database row.
	raw, err := os.ReadFile(zr)
	if err != nil {
		t.Fatalf("read zip: %v", err)
	}
	sha1Sum := sha1.Sum(raw)
	md5Sum := md5.Sum(raw)
	wantCRC := fmt.Sprintf("%08X", crc32.ChecksumIEEE(raw))
	if h.SHA1 != strings.ToUpper(hex.EncodeToString(sha1Sum[:])) {
		t.Errorf("SHA1 = %q, want zip container hash", h.SHA1)
	}
	if h.MD5 != strings.ToUpper(hex.EncodeToString(md5Sum[:])) {
		t.Errorf("MD5 = %q, want zip container hash", h.MD5)
	}
	if h.CRC != wantCRC {
		t.Errorf("CRC = %q, want %q", h.CRC, wantCRC)
	}
	if h.Size != int64(len(raw)) {
		t.Errorf("Size = %d, want %d", h.Size, len(raw))
	}
	if h.Name != "game.zip" {
		t.Errorf("Name = %q, want game.zip", h.Name)
	}
}

func TestSSHashROMPlaylist(t *testing.T) {
	dir := t.TempDir()
	big := bytes.Repeat([]byte{0xAA}, 1000)
	files := map[string][]byte{
		"game.cue":  []byte("FILE \"big.bin\" BINARY\n"),
		"big.bin":   big,
		"small.bin": []byte("tiny"),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	h, err := ssHashROM(filepath.Join(dir, "game.cue"))
	if err != nil {
		t.Fatalf("ssHashROM: %v", err)
	}
	sha1Sum := sha1.Sum(big)
	if h.SHA1 != strings.ToUpper(hex.EncodeToString(sha1Sum[:])) || h.Size != int64(len(big)) {
		t.Errorf("expected largest referenced track hashed, got %+v", h)
	}
	if h.CRC != fmt.Sprintf("%08X", crc32.ChecksumIEEE(big)) {
		t.Errorf("expected CRC of the largest referenced track, got %+v", h)
	}
}

func TestSSGameInfoStatuses(t *testing.T) {
	rom := filepath.Join(t.TempDir(), "rom.sfc")
	if err := os.WriteFile(rom, []byte("romdata"), 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}

	cases := []struct {
		status int
		body   string
		want   error
	}{
		{http.StatusNotFound, "", ErrNotFound},
		{http.StatusBadRequest, "", ErrBadRequest},
		{http.StatusTooManyRequests, "", ErrRateLimited},
		{430, "", ErrQuotaExceeded},
		{http.StatusRequestHeaderFieldsTooLarge, "", ErrQuotaExceeded},
		{http.StatusUnauthorized, "", ErrServerSaturated},
		{http.StatusForbidden, "", ErrAuth},
		{http.StatusLocked, "API closed", ErrAPIClosed},
		{http.StatusUpgradeRequired, "", ErrAPIClosed},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		stubScraperEnv(t, srv.URL+"/api2/jeuInfos.php")

		_, err := ssGameInfo(context.Background(), "u", "p", "sfc", rom)
		if !errors.Is(err, tc.want) {
			t.Errorf("HTTP %d: got %v, want %v", tc.status, err, tc.want)
		}
		srv.Close()
	}

	// Lookup misses can also arrive as 200 + plain text.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "Erreur : Rom/Iso/Dossier non trouvée !")
	}))
	defer srv.Close()
	stubScraperEnv(t, srv.URL+"/api2/jeuInfos.php")
	if _, err := ssGameInfo(context.Background(), "u", "p", "sfc", rom); !errors.Is(err, ErrNotFound) {
		t.Errorf("plain-text miss: got %v, want ErrNotFound", err)
	}
}

func TestSSPickMedia(t *testing.T) {
	medias := []ssMedia{
		{Type: "wheel", Parent: "jeu", URL: "wheel-us", Region: "us"},
		{Type: "wheel", Parent: "jeu", URL: "wheel-wor", Region: "wor"},
		{Type: "wheel-hd", Parent: "jeu", URL: "wheel-hd-eu", Region: "eu"},
		{Type: "ss", Parent: "jeu", URL: "ss-jp", Region: "jp"},
		{Type: "ss", Parent: "jeu", URL: "ss-any", Region: ""},
		{Type: "ss", Parent: "system", URL: "ss-system", Region: "us"},
	}

	if u, _, ok := ssPickMedia(medias, "wheel"); !ok || u != "wheel-wor" {
		t.Errorf("wheel pick = %q ok=%v, want wheel-wor", u, ok)
	}
	// No wor/us/eu screenshot exists: falls back to the first entry, and the
	// wrong-parent system media is never picked.
	if u, _, ok := ssPickMedia(medias, "ss"); !ok || u != "ss-jp" {
		t.Errorf("ss pick = %q ok=%v, want ss-jp", u, ok)
	}
	if _, _, ok := ssPickMedia(medias, "box-2D"); ok {
		t.Errorf("unknown type should not match")
	}

	// A game carrying only HD wheel art still gets a logo.
	hdOnly := []ssMedia{{Type: "wheel-hd", Parent: "jeu", URL: "hd", Region: "wor"}}
	if u, _, ok := ssPickMediaTypes(hdOnly, "wheel", "wheel-hd"); !ok || u != "hd" {
		t.Errorf("wheel-hd fallback = %q ok=%v, want hd", u, ok)
	}
}

// scraperHarness wires a Scraper against a stub API server and records
// onArt/onStatus callbacks.
func scraperHarness(t *testing.T, romsDir string) (*Scraper, *atomic.Int32, *atomic.Int32, func() []string, func() []string) {
	t.Helper()

	var srvURL string
	var infoHits, mediaHits atomic.Int32
	pngData := testPNG(t, 8, 6)
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/jeuInfos.php", func(w http.ResponseWriter, _ *http.Request) {
		infoHits.Add(1)
		_, _ = fmt.Fprintf(w, `{"response":{"jeu":{"medias":[`+
			`{"type":"ss","parent":"jeu","url":"%s/media/ss.png","format":"png","region":"wor"},`+
			`{"type":"wheel","parent":"jeu","url":"%s/media/wheel.png","format":"png","region":"us"}]}}}`,
			srvURL, srvURL)
	})
	mux.HandleFunc("/media/", func(w http.ResponseWriter, _ *http.Request) {
		mediaHits.Add(1)
		_, _ = w.Write(pngData)
	})
	srv := httptest.NewServer(mux)
	srvURL = srv.URL
	stubScraperEnv(t, srvURL+"/api2/jeuInfos.php")
	t.Cleanup(srv.Close)

	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})

	var mu sync.Mutex
	var artEvents, statusEvents []string
	s := NewScraper(settings, newStubWiFi(), romsDir,
		func(system, title string) {
			mu.Lock()
			defer mu.Unlock()
			artEvents = append(artEvents, system+"/"+title)
		},
		func(msg string) {
			mu.Lock()
			defer mu.Unlock()
			statusEvents = append(statusEvents, msg)
		})
	t.Cleanup(func() { _ = s.Close() })

	art := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(artEvents)
	}
	status := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(statusEvents)
	}
	return s, &infoHits, &mediaHits, art, status
}

func TestScraperDownloadsArt(t *testing.T) {
	romsDir := t.TempDir()
	rom := filepath.Join(romsDir, "sfc", "Super Game (USA).sfc")
	if err := os.MkdirAll(filepath.Dir(rom), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(rom, []byte("romdata"), 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}

	s, infoHits, _, art, _ := scraperHarness(t, romsDir)
	game := GameEntry{Title: "Super Game", System: "sfc", Versions: []GameVersion{{Path: rom}}}
	s.Enqueue([]GameEntry{game})

	mediaDir := filepath.Join(romsDir, "sfc", ".info", "media")
	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(mediaDir, "Super Game.png"))
		return err == nil
	})
	waitFor(t, 5*time.Second, func() bool {
		events := art()
		return len(events) == 1 && events[0] == "sfc/Super Game"
	})

	// Both the screenshot (display art) and the wheel logo are saved.
	pngData := testPNG(t, 8, 6)
	for _, name := range []string{"Super Game.png", "Super Game_wheel.png"} {
		got, err := os.ReadFile(filepath.Join(mediaDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if !bytes.Equal(got, pngData) {
			t.Errorf("%s content mismatch", name)
		}
	}

	// Re-enqueueing the same game must not hit the API again.
	s.Enqueue([]GameEntry{game})
	time.Sleep(300 * time.Millisecond)
	if n := infoHits.Load(); n != 1 {
		t.Errorf("info requests = %d, want 1", n)
	}
}

// TestScraperNameFallback covers the case that made most zipped ROMs fail:
// the hash query misses and the scraper must retry with the filename.
func TestScraperNameFallback(t *testing.T) {
	romsDir := t.TempDir()
	rom := filepath.Join(romsDir, "sfc", "Super Game (USA).zip")
	if err := os.MkdirAll(filepath.Dir(rom), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(rom, []byte("repacked zip bytes"), 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}

	var hashHits, nameHits atomic.Int32
	pngData := testPNG(t, 8, 6)
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/jeuInfos.php", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sha1") != "" {
			hashHits.Add(1)
			// Some misses arrive as 200 with an empty jeu rather than a 404.
			_, _ = io.WriteString(w, `{"response":{"jeu":{}}}`)
			return
		}
		nameHits.Add(1)
		_, _ = fmt.Fprintf(w, `{"response":{"jeu":{"medias":[`+
			`{"type":"ss","parent":"jeu","url":"%s/media/ss.png","format":"png","region":"wor"},`+
			`{"type":"wheel-hd","parent":"jeu","url":"%s/media/wheel.png","format":"png","region":"us"}]}}}`,
			srvURL, srvURL)
	})
	mux.HandleFunc("/media/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(pngData)
	})
	srv := httptest.NewServer(mux)
	srvURL = srv.URL
	defer srv.Close()
	stubScraperEnv(t, srvURL+"/api2/jeuInfos.php")

	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})
	s := NewScraper(settings, newStubWiFi(), romsDir, nil, nil)
	defer func() { _ = s.Close() }()

	s.Enqueue([]GameEntry{{Title: "Super Game", System: "sfc", Versions: []GameVersion{{Path: rom}}}})
	mediaDir := filepath.Join(romsDir, "sfc", ".info", "media")
	waitFor(t, 5*time.Second, func() bool {
		return fileExists(filepath.Join(mediaDir, "Super Game.png")) &&
			fileExists(filepath.Join(mediaDir, "Super Game_wheel.png"))
	})
	if hashHits.Load() != 1 || nameHits.Load() != 1 {
		t.Errorf("hash hits = %d, name hits = %d, want 1/1", hashHits.Load(), nameHits.Load())
	}
}

// TestScraperBackfillsWheel makes sure a screenshot-only library is upgraded:
// the old build left no wheel and no marker, so one lookup is still allowed.
func TestScraperBackfillsWheel(t *testing.T) {
	romsDir := t.TempDir()
	rom := filepath.Join(romsDir, "sfc", "Super Game (USA).sfc")
	if err := os.MkdirAll(filepath.Dir(rom), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(rom, []byte("romdata"), 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}
	mediaDir := filepath.Join(romsDir, "sfc", ".info", "media")
	if err := os.MkdirAll(mediaDir, 0755); err != nil {
		t.Fatalf("mkdir media: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir, "Super Game.png"), testPNG(t, 4, 4), 0644); err != nil {
		t.Fatalf("write screenshot: %v", err)
	}

	s, infoHits, _, _, _ := scraperHarness(t, romsDir)
	game := GameEntry{Title: "Super Game", System: "sfc", Versions: []GameVersion{{Path: rom}}}
	s.Enqueue([]GameEntry{game})

	waitFor(t, 5*time.Second, func() bool {
		return fileExists(filepath.Join(mediaDir, "Super Game_wheel.png"))
	})
	if n := infoHits.Load(); n != 1 {
		t.Fatalf("info requests = %d, want 1", n)
	}

	// Once both layers exist the game is complete and is not looked up again.
	s.Enqueue([]GameEntry{game})
	time.Sleep(300 * time.Millisecond)
	if n := infoHits.Load(); n != 1 {
		t.Errorf("info requests after complete = %d, want 1", n)
	}
}

func TestScraperDisabledWithoutCredentials(t *testing.T) {
	romsDir := t.TempDir()
	var infoHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		infoHits.Add(1)
	}))
	defer srv.Close()
	stubScraperEnv(t, srv.URL+"/api2/jeuInfos.php")

	// Settings without a ScreenScraper account.
	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	s := NewScraper(settings, newStubWiFi(), romsDir, nil, nil)
	defer func() { _ = s.Close() }()

	s.Enqueue([]GameEntry{{Title: "Game", System: "sfc", Versions: []GameVersion{{Path: "x"}}}})
	time.Sleep(300 * time.Millisecond)
	if n := infoHits.Load(); n != 0 {
		t.Errorf("info requests = %d, want 0 without credentials", n)
	}
}

func TestScraperNegativeCache(t *testing.T) {
	romsDir := t.TempDir()
	rom := filepath.Join(romsDir, "sfc", "Obscure (EU).sfc")
	if err := os.MkdirAll(filepath.Dir(rom), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(rom, []byte("romdata"), 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}

	var infoHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		infoHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	stubScraperEnv(t, srv.URL+"/api2/jeuInfos.php")

	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})
	s := NewScraper(settings, newStubWiFi(), romsDir, nil, nil)
	defer func() { _ = s.Close() }()

	game := GameEntry{Title: "Obscure", System: "sfc", Versions: []GameVersion{{Path: rom}}}
	s.Enqueue([]GameEntry{game})

	marker := ssMissingPath(romsDir, "sfc", "Obscure")
	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})

	// A hash miss retries by filename, so one game costs two lookups before
	// it is cached as missing.
	if n := infoHits.Load(); n != 2 {
		t.Fatalf("info requests = %d, want 2 (hash then name)", n)
	}

	// The marker suppresses retries.
	s.Enqueue([]GameEntry{game})
	time.Sleep(300 * time.Millisecond)
	if n := infoHits.Load(); n != 2 {
		t.Errorf("info requests = %d, want 2", n)
	}

	// Stale markers are retried after the negative-cache window.
	stale := time.Now().Add(-ssMissingRetryAfter - time.Hour)
	if err := os.Chtimes(marker, stale, stale); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	s.Enqueue([]GameEntry{game})
	waitFor(t, 5*time.Second, func() bool {
		return infoHits.Load() == 4
	})
}

func TestNeedsArtMarkerVersions(t *testing.T) {
	romsDir := t.TempDir()
	s := &Scraper{romsDir: romsDir}
	g := GameEntry{Title: "Game", System: "sfc"}
	dir := ssMediaDir(romsDir, "sfc")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	marker := ssMissingPath(romsDir, "sfc", "Game")
	// A pre-v2 marker was written by the broken hash logic; it must not
	// keep the game out of the queue after an upgrade.
	if err := os.WriteFile(marker, []byte(time.Now().Format(time.RFC3339)+"\n"), 0644); err != nil {
		t.Fatalf("write legacy marker: %v", err)
	}
	if !s.needsArt(g) {
		t.Fatal("legacy missing marker should be ignored")
	}

	if err := os.WriteFile(marker, []byte(ssMarkerVersion+"\n"+time.Now().Format(time.RFC3339)+"\n"), 0644); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	if s.needsArt(g) {
		t.Fatal("fresh v2 marker should suppress the lookup")
	}

	stale := time.Now().Add(-ssMissingRetryAfter - time.Hour)
	if err := os.Chtimes(marker, stale, stale); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if !s.needsArt(g) {
		t.Fatal("stale v2 marker should allow a retry")
	}
}

func TestScraperOfflineWaitsForWiFi(t *testing.T) {
	romsDir := t.TempDir()
	rom := filepath.Join(romsDir, "sfc", "Game.sfc")
	if err := os.MkdirAll(filepath.Dir(rom), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(rom, []byte("romdata"), 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}
	var infoHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		infoHits.Add(1)
	}))
	defer srv.Close()
	stubScraperEnv(t, srv.URL+"/api2/jeuInfos.php")

	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})

	wifi := newStubWiFi()
	_ = wifi.SetPowered(false) // no ConnectedSSID anymore
	s := NewScraper(settings, wifi, romsDir, nil, nil)
	defer func() { _ = s.Close() }()

	game := GameEntry{Title: "Game", System: "sfc", Versions: []GameVersion{{Path: rom}}}
	s.Enqueue([]GameEntry{game})
	time.Sleep(300 * time.Millisecond)
	if n := infoHits.Load(); n != 0 {
		t.Errorf("info requests = %d, want 0 while offline", n)
	}

	// Coming online lets the pending job through.
	_ = wifi.SetPowered(true)
	waitFor(t, 5*time.Second, func() bool {
		return infoHits.Load() == 1
	})
}
