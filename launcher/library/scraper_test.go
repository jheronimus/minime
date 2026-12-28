package library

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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jheronimus/minime/launcher/platform/platformtest"
	"github.com/jheronimus/minime/launcher/settings"
)

// ssGameInfo queries ScreenScraper for the game matching a local ROM file by hash and returns its available media entries.
func ssGameInfo(ctx context.Context, user, pass, system, path string) ([]ssMedia, error) {
	h, err := ssHashROM(path)
	if err != nil {
		return nil, fmt.Errorf("screenscraper: hashing %s: %w", filepath.Base(path), err)
	}
	return ssLookup(ctx, user, pass, system, h, true)
}

// stubScraperEnv points the screenscraper client at baseURL with developer credentials filled in, restoring the originals after the test.
func stubScraperEnv(t *testing.T, baseURL string) {
	t.Helper()
	t.Cleanup(StubScraperEnv(baseURL, baseURL))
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

	if u, _, ok := ssPickMediaTypes(medias, "wheel"); !ok || u != "wheel-wor" {
		t.Errorf("wheel pick = %q ok=%v, want wheel-wor", u, ok)
	}
	// No wor/us/eu screenshot exists: falls back to the first entry, and the
	// wrong-parent system media is never picked.
	if u, _, ok := ssPickMediaTypes(medias, "ss"); !ok || u != "ss-jp" {
		t.Errorf("ss pick = %q ok=%v, want ss-jp", u, ok)
	}
	if _, _, ok := ssPickMediaTypes(medias, "box-2D"); ok {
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

	store := settings.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = store.Update(func(s *settings.Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})

	var mu sync.Mutex
	var artEvents, statusEvents []string
	s := NewScraper(store, platformtest.NewWiFi(), romsDir,
		func(system, title string) {
			mu.Lock()
			defer mu.Unlock()
			artEvents = append(artEvents, system+"/"+title)
		},
		func(msg string) {
			mu.Lock()
			defer mu.Unlock()
			statusEvents = append(statusEvents, msg)
		}, nil)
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
	game := Game{Title: "Super Game", System: "sfc", Versions: []struct{ Label, Path, RelPath string }{{Path: rom}}}
	s.Enqueue([]Game{game})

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
	s.Enqueue([]Game{game})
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

	store := settings.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = store.Update(func(s *settings.Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})
	s := NewScraper(store, platformtest.NewWiFi(), romsDir, nil, nil, nil)
	defer func() { _ = s.Close() }()

	s.Enqueue([]Game{{Title: "Super Game", System: "sfc", Versions: []struct{ Label, Path, RelPath string }{{Path: rom}}}})
	mediaDir := filepath.Join(romsDir, "sfc", ".info", "media")
	waitFor(t, 5*time.Second, func() bool {
		return settings.FileExists(filepath.Join(mediaDir, "Super Game.png")) &&
			settings.FileExists(filepath.Join(mediaDir, "Super Game_wheel.png"))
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
	game := Game{Title: "Super Game", System: "sfc", Versions: []struct{ Label, Path, RelPath string }{{Path: rom}}}
	s.Enqueue([]Game{game})

	waitFor(t, 5*time.Second, func() bool {
		return settings.FileExists(filepath.Join(mediaDir, "Super Game_wheel.png"))
	})
	if n := infoHits.Load(); n != 1 {
		t.Fatalf("info requests = %d, want 1", n)
	}

	// Once both layers exist the game is complete and is not looked up again.
	s.Enqueue([]Game{game})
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

	// settings.Settings without a ScreenScraper account.
	store := settings.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	s := NewScraper(store, platformtest.NewWiFi(), romsDir, nil, nil, nil)
	defer func() { _ = s.Close() }()

	s.Enqueue([]Game{{Title: "Game", System: "sfc", Versions: []struct{ Label, Path, RelPath string }{{Path: "x"}}}})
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

	store := settings.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = store.Update(func(s *settings.Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})
	s := NewScraper(store, platformtest.NewWiFi(), romsDir, nil, nil, nil)
	defer func() { _ = s.Close() }()

	game := Game{Title: "Obscure", System: "sfc", Versions: []struct{ Label, Path, RelPath string }{{Path: rom}}}
	s.Enqueue([]Game{game})

	waitFor(t, 5*time.Second, func() bool {
		return LibraryRecord(romsDir, "sfc", "Obscure").ScrapeStatus == ScrapeStatusUnmatched
	})

	// A hash miss retries by filename, so one game costs two lookups before
	// it is recorded as unmatched.
	if n := infoHits.Load(); n != 2 {
		t.Fatalf("info requests = %d, want 2 (hash then name)", n)
	}

	// The library status suppresses retries.
	s.Enqueue([]Game{game})
	time.Sleep(300 * time.Millisecond)
	if n := infoHits.Load(); n != 2 {
		t.Errorf("info requests = %d, want 2", n)
	}
}

func TestNeedsArtUsesLibraryStatus(t *testing.T) {
	romsDir := t.TempDir()
	s := &Scraper{romsDir: romsDir}
	g := Game{Title: "Game", System: "sfc"}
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

	store := settings.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = store.Update(func(s *settings.Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})

	wifi := platformtest.NewWiFi()
	_ = wifi.SetPowered(false) // no ConnectedSSID anymore
	s := NewScraper(store, wifi, romsDir, nil, nil, nil)
	defer func() { _ = s.Close() }()

	game := Game{Title: "Game", System: "sfc", Versions: []struct{ Label, Path, RelPath string }{{Path: rom}}}
	s.Enqueue([]Game{game})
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

	store := settings.NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	_ = store.Update(func(s *settings.Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})
	var artEvents []string
	s := NewScraper(store, platformtest.NewWiFi(), romsDir, func(system, title string) {
		artEvents = append(artEvents, system+"/"+title)
	}, nil, nil)
	defer func() { _ = s.Close() }()

	art, err := s.MatchArt(context.Background(), SSMatch{ID: "126", Name: "Sonic"})
	if err != nil {
		t.Fatalf("MatchArt: %v", err)
	}
	if len(art.BG) == 0 || len(art.Wheel) == 0 || art.BGExt != "png" {
		t.Fatalf("art = %+v", art)
	}

	// Stale art in another format must not shadow the newly applied png.
	mediaDir := SSMediaDir(romsDir, "md")
	if err := os.MkdirAll(mediaDir, 0755); err != nil {
		t.Fatalf("mkdir media: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir, "Sonic.jpg"), []byte("old"), 0644); err != nil {
		t.Fatalf("write stale art: %v", err)
	}

	game := Game{Root: filepath.Dir(romsDir), System: "md", Title: "Sonic"}
	if err := s.ApplyMatch(game, art); err != nil {
		t.Fatalf("ApplyMatch: %v", err)
	}
	for _, name := range []string{"Sonic.png", "Sonic_wheel.png"} {
		got, err := os.ReadFile(filepath.Join(mediaDir, name))
		if err != nil || !bytes.Equal(got, pngData) {
			t.Fatalf("%s missing or wrong content: %v", name, err)
		}
	}
	if settings.FileExists(filepath.Join(mediaDir, "Sonic.jpg")) {
		t.Error("stale jpg art survived apply")
	}
	if got := LibraryRecord(romsDir, "md", "Sonic").ScrapeStatus; got != ScrapeStatusScraped {
		t.Errorf("scrape status = %q, want scraped", got)
	}
	if len(artEvents) != 1 || artEvents[0] != "md/Sonic" {
		t.Errorf("art events = %v", artEvents)
	}
}

// stallDoc builds a JSON document long enough that a partial read is unmistakably
// short of the whole.
func stallDoc() []byte {
	doc := bytes.Repeat([]byte("a"), 20000)
	return append(doc, []byte(`{"response":{"jeu":{"medias":[]}}}`)...)
}

// rangeStart reads the offset a Range request asks for, 0 when it asks for everything.
func rangeStart(t *testing.T, r *http.Request) int {
	t.Helper()
	rng := r.Header.Get("Range")
	if rng == "" {
		return 0
	}
	first, _, ok := strings.Cut(strings.TrimPrefix(rng, "bytes="), "-")
	if !ok {
		t.Errorf("unexpected Range header %q", rng)
		return 0
	}
	n, err := strconv.Atoi(first)
	if err != nil {
		t.Errorf("unexpected Range header %q: %v", rng, err)
	}
	return n
}

// TestSSTransferResumesStalledBody covers the link this device actually has to
// ScreenScraper: a response that stops dead part-way must be picked up again
// from where it stopped instead of failing the lookup.
func TestSSTransferResumesStalledBody(t *testing.T) {
	doc := stallDoc()
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()

		start := rangeStart(t, r)
		if start > 0 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(doc)-1, len(doc)))
			w.Header().Set("Content-Length", strconv.Itoa(len(doc)-start))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(doc[start:])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(doc)))
		_, _ = w.Write(doc[:5000])
		w.(http.Flusher).Flush()
		// Go quiet mid-body: the watchdog must give up here and the caller
		// must ask for the rest.
		time.Sleep(3 * ssStall)
	}))
	defer srv.Close()
	stubScraperEnv(t, srv.URL+"/api2/jeuInfos.php")

	body, status, err := ssTransfer(context.Background(), srv.URL+"/api2/jeuInfos.php")
	if err != nil {
		t.Fatalf("ssTransfer: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want 200", status)
	}
	if !bytes.Equal(body, doc) {
		t.Fatalf("body = %d bytes, want the %d-byte document intact", len(body), len(doc))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ranges) != 2 || ranges[1] != "bytes=5000-" {
		t.Errorf("range requests = %q, want a resume at bytes=5000-", ranges)
	}
}

// TestSSTransferFailsWhenRangeIgnored covers a server that answers a resume with
// the whole document again: grafting it onto the partial body would corrupt the
// JSON, so the transfer must fail instead.
func TestSSTransferFailsWhenRangeIgnored(t *testing.T) {
	doc := stallDoc()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(doc)))
		_, _ = w.Write(doc[:5000])
		w.(http.Flusher).Flush()
		time.Sleep(3 * ssStall)
	}))
	defer srv.Close()
	stubScraperEnv(t, srv.URL+"/api2/jeuInfos.php")

	_, _, err := ssTransfer(context.Background(), srv.URL+"/api2/jeuInfos.php")
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("got %v, want ErrStalled", err)
	}
}

// TestSSTransferGivesUpOnSilentBody covers a connection that answers with headers
// and then delivers nothing at all: the watchdog must end it rather than wait for
// the caller's two-minute deadline.
func TestSSTransferGivesUpOnSilentBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "5000")
		w.(http.Flusher).Flush()
		time.Sleep(3 * ssStall)
	}))
	defer srv.Close()
	stubScraperEnv(t, srv.URL+"/api2/jeuInfos.php")

	started := time.Now()
	_, _, err := ssTransfer(context.Background(), srv.URL+"/api2/jeuInfos.php")
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("got %v, want ErrStalled", err)
	}
	if waited := time.Since(started); waited < ssStall {
		t.Errorf("gave up after %v, before the %v stall window", waited, ssStall)
	}
}
