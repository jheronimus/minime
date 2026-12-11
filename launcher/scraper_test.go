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
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ssGameInfo queries ScreenScraper for the game matching a local ROM file by hash and returns its available media entries.
func ssGameInfo(ctx context.Context, user, pass, system, path string) ([]ssMedia, error) {
	h, err := ssHashROM(path)
	if err != nil {
		return nil, fmt.Errorf("screenscraper: hashing %s: %w", filepath.Base(path), err)
	}
	game, err := ssLookup(ctx, user, pass, system, h, true)
	return game.Medias, err
}

// stubScraperEnv points the screenscraper client at baseURL with developer credentials filled in, restoring the originals after the test.
func stubScraperEnv(t *testing.T, baseURL string) {
	t.Helper()
	oldBase, oldSearch, oldID, oldPass, oldInterval, oldOffline := ssBaseURL, ssSearchURL, ssDevID, ssDevPassword, ssMinInterval, ssOfflineWait
	ssBaseURL, ssSearchURL, ssDevID, ssDevPassword, ssMinInterval, ssOfflineWait = baseURL, baseURL, "dev", "devpass", 0, 50*time.Millisecond
	t.Cleanup(func() {
		ssBaseURL, ssSearchURL, ssDevID, ssDevPassword, ssMinInterval, ssOfflineWait = oldBase, oldSearch, oldID, oldPass, oldInterval, oldOffline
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

// scraperHarness wires a Scraper against a stub API server and records onArt/onStatus callbacks.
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

// TestScraperNameFallback covers the case that made most zipped ROMs fail: the hash query misses and the scraper must retry with the filename.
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

// TestScraperBackfillsWheel makes sure a screenshot-only library gets one lookup for the missing wheel when no final status is recorded.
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

func TestScraperPersistsUnmatchedStatus(t *testing.T) {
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

	waitFor(t, 5*time.Second, func() bool {
		return libraryRecord(romsDir, "sfc", "Obscure").ScrapeStatus == ScrapeStatusUnmatched
	})

	// A hash miss retries by filename, so one game costs two lookups before
	// it is recorded as unmatched.
	if n := infoHits.Load(); n != 2 {
		t.Fatalf("info requests = %d, want 2 (hash then name)", n)
	}

	// The library status suppresses retries.
	s.Enqueue([]GameEntry{game})
	time.Sleep(300 * time.Millisecond)
	if n := infoHits.Load(); n != 2 {
		t.Errorf("info requests = %d, want 2", n)
	}
}

func TestNeedsArtUsesLibraryStatus(t *testing.T) {
	romsDir := t.TempDir()
	s := &Scraper{romsDir: romsDir}
	g := GameEntry{Title: "Game", System: "sfc"}
	if !s.needsArt(g) {
		t.Fatal("pending game should be queued")
	}
	if err := librarySetScrapeStatus(romsDir, "sfc", "Game", ScrapeStatusScraped); err != nil {
		t.Fatalf("set scraped status: %v", err)
	}
	if s.needsArt(g) {
		t.Fatal("scraped game should not be queued")
	}
	if err := librarySetScrapeStatus(romsDir, "sfc", "Game", ScrapeStatusUnmatched); err != nil {
		t.Fatalf("set unmatched status: %v", err)
	}
	if s.needsArt(g) {
		t.Fatal("unmatched game should not be queued")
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

// TestSSSearchQueriesByName covers the rescrape flow's search endpoint: the request carries no system filter and the results keep id, name, platform and regions.
func TestSSSearchQueriesByName(t *testing.T) {
	var query url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		_, _ = io.WriteString(w, `{"response":{"jeux":[`+
			`{"id":"126","nom":"Sonic the Hedgehog","regions":{"wor":"World","us":"USA"},"systeme":{"id":"1","text":"Mega Drive"}},`+
			`{"id":"127","nom":"Sonic 2","regions":{},"systeme":{"id":"12","text":"Game Boy Advance"}}]}}`)
	}))
	defer srv.Close()
	stubScraperEnv(t, srv.URL+"/api2/jeuInfos.php")

	user, pass := "user", "pass"
	matches, err := ssSearch(context.Background(), user, pass, "sonic")
	if err != nil {
		t.Fatalf("ssSearch: %v", err)
	}
	if len(matches) != 2 {
		t.Fatalf("matches = %+v, want 2", matches)
	}
	if matches[0].ID != "126" || matches[0].Name != "Sonic the Hedgehog" || matches[0].System != "Mega Drive" {
		t.Errorf("match[0] = %+v", matches[0])
	}
	if matches[0].Region != "USA, World" {
		t.Errorf("region = %q, want %q", matches[0].Region, "USA, World")
	}
	if v := matches[1].Value(); v != "Game Boy Advance" {
		t.Errorf("value = %q, want platform name", v)
	}

	if query.Get("recherche") != "sonic" {
		t.Errorf("recherche = %q", query.Get("recherche"))
	}
	if query.Get("systemeid") != "" {
		t.Errorf("search must not filter by system, got systemeid %q", query.Get("systemeid"))
	}
}

// TestScraperInteractiveRescrape drives MatchArt and ApplyMatch against a stub server: preview bytes download, apply writes both art layers under the game's title, removes stale art in other formats and marks the game scraped.
func TestScraperInteractiveRescrape(t *testing.T) {
	romsDir := filepath.Join(t.TempDir(), "roms")
	pngData := testPNG(t, 8, 6)
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/jeuInfos.php", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("jeuid") != "126" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `{"response":{"jeu":{"medias":[`+
			`{"type":"ss","parent":"jeu","url":"%s/media/ss.png","format":"png","region":"wor"},`+
			`{"type":"wheel","parent":"jeu","url":"%s/media/wheel.png","format":"png","region":"us"}]}}}`, srvURL, srvURL)
	})
	mux.HandleFunc("/media/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(pngData)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL
	stubScraperEnv(t, srvURL+"/api2/jeuInfos.php")

	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})
	var artEvents []string
	s := NewScraper(settings, newStubWiFi(), romsDir, func(system, title string) {
		artEvents = append(artEvents, system+"/"+title)
	}, nil)
	defer func() { _ = s.Close() }()

	art, err := s.MatchArt(context.Background(), ssMatch{ID: "126", Name: "Sonic"})
	if err != nil {
		t.Fatalf("MatchArt: %v", err)
	}
	if len(art.BG) == 0 || len(art.Wheel) == 0 || art.BGExt != "png" {
		t.Fatalf("art = %+v", art)
	}

	// Stale art in another format must not shadow the newly applied png.
	mediaDir := ssMediaDir(romsDir, "md")
	if err := os.MkdirAll(mediaDir, 0755); err != nil {
		t.Fatalf("mkdir media: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir, "Sonic.jpg"), []byte("old"), 0644); err != nil {
		t.Fatalf("write stale art: %v", err)
	}

	game := GameEntry{Root: filepath.Dir(romsDir), System: "md", Title: "Sonic"}
	if err := s.ApplyMatch(game, art); err != nil {
		t.Fatalf("ApplyMatch: %v", err)
	}
	for _, name := range []string{"Sonic.png", "Sonic_wheel.png"} {
		got, err := os.ReadFile(filepath.Join(mediaDir, name))
		if err != nil || !bytes.Equal(got, pngData) {
			t.Fatalf("%s missing or wrong content: %v", name, err)
		}
	}
	if fileExists(filepath.Join(mediaDir, "Sonic.jpg")) {
		t.Error("stale jpg art survived apply")
	}
	if got := libraryRecord(romsDir, "md", "Sonic").ScrapeStatus; got != ScrapeStatusScraped {
		t.Errorf("scrape status = %q, want scraped", got)
	}
	if len(artEvents) != 1 || artEvents[0] != "md/Sonic" {
		t.Errorf("art events = %v", artEvents)
	}
}

// jpGameStub serves one Japanese game whose only wheels are Japanese, plus a
// caller-supplied name search and per-id game records. It records media
// downloads, search queries and jeuid lookups for the assertions.
type jpGameStub struct {
	scraper  *Scraper
	shot     []byte
	wheel    []byte
	lookups  func() []string
	searches func() []url.Values
	fetched  func(path string) int
}

func newJapaneseGameStub(
	t *testing.T,
	romsDir string,
	search func(srvURL string) string,
	byID func(id, srvURL string) (body string, ok bool),
	extraMedia map[string][]byte,
) *jpGameStub {
	t.Helper()

	shot := testPNG(t, 8, 6)
	wheel := testPNG(t, 4, 4)
	media := map[string][]byte{
		"/media/pce-ss.png":    shot,
		"/media/pce-wheel.png": wheel,
	}
	for path, data := range extraMedia {
		media[path] = data
	}

	var mu sync.Mutex
	var lookups []string
	var searches []url.Values
	downloads := map[string]int{}

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/jeuInfos.php", func(w http.ResponseWriter, r *http.Request) {
		if id := r.URL.Query().Get("jeuid"); id != "" {
			mu.Lock()
			lookups = append(lookups, id)
			mu.Unlock()
			body, ok := byID(id, srvURL)
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, body)
			return
		}
		_, _ = fmt.Fprintf(w, `{"response":{"jeu":{"id":"14521","nom":"Salamander",`+
			`"noms":[{"region":"jp","text":"Salamander"}],"dates":[{"region":"jp","text":"1991"}],`+
			`"medias":[`+
			`{"type":"ss","parent":"jeu","url":"%s/media/pce-ss.png","format":"png","region":"jp"},`+
			`{"type":"wheel","parent":"jeu","url":"%s/media/pce-wheel.png","format":"png","region":"jp"}]}}}`, srvURL, srvURL)
	})
	mux.HandleFunc("/api2/jeuRecherche.php", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		searches = append(searches, r.URL.Query())
		mu.Unlock()
		_, _ = io.WriteString(w, search(srvURL))
	})
	mux.HandleFunc("/media/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		downloads[r.URL.Path]++
		mu.Unlock()
		data, ok := media[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	})
	srv := httptest.NewServer(mux)
	srvURL = srv.URL
	t.Cleanup(srv.Close)

	stubScraperEnv(t, srvURL+"/api2/jeuInfos.php")
	ssSearchURL = srvURL + "/api2/jeuRecherche.php"

	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})
	s := NewScraper(settings, newStubWiFi(), romsDir, nil, nil)
	t.Cleanup(func() { _ = s.Close() })

	return &jpGameStub{
		scraper: s,
		shot:    shot,
		wheel:   wheel,
		lookups: func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(lookups)
		},
		searches: func() []url.Values {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(searches)
		},
		fetched: func(path string) int {
			mu.Lock()
			defer mu.Unlock()
			return downloads[path]
		},
	}
}

// writeJapaneseROM creates the local file for an entry titled Salamander.
func writeJapaneseROM(t *testing.T, romsDir string) GameEntry {
	t.Helper()
	rom := filepath.Join(romsDir, "pce", "Salamander (Japan).pce")
	if err := os.MkdirAll(filepath.Dir(rom), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(rom, []byte("romdata"), 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}
	return GameEntry{Title: "Salamander", System: "pce", Versions: []GameVersion{{Path: rom}}}
}

func readMedia(t *testing.T, romsDir, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(romsDir, "pce", ".info", "media", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return data
}

// TestScraperBorrowsWesternWheel covers the Salamander-on-PC-Engine case: the
// Japanese game has only a Japanese wheel, while the NES release (known by the
// shared Japanese title) carries US and EU wheels. The scraper keeps the
// Japanese screenshot and takes the US wheel only.
func TestScraperBorrowsWesternWheel(t *testing.T) {
	romsDir := t.TempDir()
	game := writeJapaneseROM(t, romsDir)

	usWheel := testPNG(t, 6, 5)
	euWheel := testPNG(t, 3, 3)
	nesShot := testPNG(t, 10, 8)

	search := func(string) string {
		return `{"response":{"jeux":[` +
			`{"id":"14521","nom":"Salamander","noms":[{"region":"jp","text":"Salamander"}],"dates":[{"region":"jp","text":"1991"}],"systeme":{"text":"PC Engine"}},` +
			`{"id":"1446","nom":"Life Force - Salamander","noms":[{"region":"jp","text":"Salamander"},{"region":"us","text":"Life Force"},{"region":"eu","text":"Life Force : Salamander"}],"dates":[{"region":"us","text":"1988"},{"region":"jp","text":"1987"},{"region":"eu","text":"1989"}],"systeme":{"text":"NES"}}]}}`
	}
	byID := func(id, base string) (string, bool) {
		if id != "1446" {
			return "", false
		}
		return fmt.Sprintf(`{"response":{"jeu":{"id":"1446","nom":"Life Force - Salamander","medias":[`+
			`{"type":"ss","parent":"jeu","url":"%s/media/nes-ss.png","format":"png","region":"us"},`+
			`{"type":"wheel","parent":"jeu","url":"%s/media/nes-wheel-eu.png","format":"png","region":"eu"},`+
			`{"type":"wheel","parent":"jeu","url":"%s/media/nes-wheel-us.png","format":"png","region":"us"}]}}}`,
			base, base, base), true
	}
	stub := newJapaneseGameStub(t, romsDir, search, byID, map[string][]byte{
		"/media/nes-ss.png":       nesShot,
		"/media/nes-wheel-us.png": usWheel,
		"/media/nes-wheel-eu.png": euWheel,
	})

	stub.scraper.Enqueue([]GameEntry{game})
	waitFor(t, 5*time.Second, func() bool {
		return fileExists(filepath.Join(romsDir, "pce", ".info", "media", "Salamander_wheel.png"))
	})

	if got := readMedia(t, romsDir, "Salamander.png"); !bytes.Equal(got, stub.shot) {
		t.Error("screenshot should stay the Japanese game's")
	}
	if got := readMedia(t, romsDir, "Salamander_wheel.png"); !bytes.Equal(got, usWheel) {
		t.Error("wheel should be the US release's")
	}
	if n := stub.fetched("/media/pce-wheel.png"); n != 0 {
		t.Errorf("Japanese wheel downloaded %d times, want 0", n)
	}
	if n := stub.fetched("/media/nes-ss.png"); n != 0 {
		t.Errorf("overseas screenshot downloaded %d times, want 0", n)
	}
	if n := stub.fetched("/media/nes-wheel-eu.png"); n != 0 {
		t.Errorf("EU wheel downloaded %d times, want 0 when US art exists", n)
	}
	lookups := stub.lookups()
	if len(lookups) != 1 || lookups[0] != "1446" {
		t.Errorf("lookups = %v, want [1446] (the source game skipped)", lookups)
	}
	searches := stub.searches()
	if len(searches) != 1 || searches[0].Get("recherche") != "Salamander" {
		t.Fatalf("searches = %v, want one query for Salamander", searches)
	}
	if got := searches[0].Get("systemeid"); got != "" {
		t.Errorf("cross-release search must not filter by system, got %q", got)
	}
}

// TestScraperKeepsJapaneseWheelWhenNoWesternWheel covers the fallback: the
// same-named Western release is looked up but carries no US/EU wheel, so the
// Japanese wheel stays. A Japan-only hit is never looked up at all.
func TestScraperKeepsJapaneseWheelWhenNoWesternWheel(t *testing.T) {
	romsDir := t.TempDir()
	game := writeJapaneseROM(t, romsDir)

	search := func(string) string {
		return `{"response":{"jeux":[` +
			`{"id":"999","nom":"Salamander","noms":[{"region":"jp","text":"Salamander"}],"dates":[{"region":"jp","text":"1991"}],"systeme":{"text":"Sharp X68000"}},` +
			`{"id":"1000","nom":"Salamander","noms":[{"region":"us","text":"Salamander"}],"dates":[{"region":"us","text":"1987"}],"systeme":{"text":"NES"}}]}}`
	}
	byID := func(id, base string) (string, bool) {
		if id != "1000" {
			return "", false
		}
		return fmt.Sprintf(`{"response":{"jeu":{"id":"1000","nom":"Salamander","medias":[`+
			`{"type":"ss","parent":"jeu","url":"%s/media/other-ss.png","format":"png","region":"us"},`+
			`{"type":"wheel","parent":"jeu","url":"%s/media/other-wheel-jp.png","format":"png","region":"jp"}]}}}`,
			base, base), true
	}
	stub := newJapaneseGameStub(t, romsDir, search, byID, map[string][]byte{
		"/media/other-ss.png":       testPNG(t, 5, 5),
		"/media/other-wheel-jp.png": testPNG(t, 6, 4),
	})

	stub.scraper.Enqueue([]GameEntry{game})
	waitFor(t, 5*time.Second, func() bool {
		return fileExists(filepath.Join(romsDir, "pce", ".info", "media", "Salamander_wheel.png"))
	})

	if got := readMedia(t, romsDir, "Salamander_wheel.png"); !bytes.Equal(got, stub.wheel) {
		t.Error("wheel should stay the Japanese release's")
	}
	if got := readMedia(t, romsDir, "Salamander.png"); !bytes.Equal(got, stub.shot) {
		t.Error("screenshot should stay the Japanese game's")
	}
	if n := stub.fetched("/media/pce-wheel.png"); n != 1 {
		t.Errorf("Japanese wheel downloads = %d, want 1", n)
	}
	lookups := stub.lookups()
	if len(lookups) != 1 || lookups[0] != "1000" {
		t.Errorf("lookups = %v, want [1000] (the Japan-only hit not looked up)", lookups)
	}
}
