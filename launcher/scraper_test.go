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
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// stubScraperEnv points the screenscraper client at baseURL with developer
// credentials filled in and the libretro source switched off, restoring the
// originals after the test.
func stubScraperEnv(t *testing.T, baseURL string) {
	t.Helper()
	oldBase, oldID, oldPass, oldInterval, oldOffline, oldLibretro := ssBaseURL, ssDevID, ssDevPassword, ssMinInterval, ssOfflineWait, ssUseLibretro
	ssBaseURL, ssDevID, ssDevPassword, ssMinInterval, ssOfflineWait, ssUseLibretro = baseURL, "dev", "devpass", 0, 50*time.Millisecond, false
	t.Cleanup(func() {
		ssBaseURL, ssDevID, ssDevPassword, ssMinInterval, ssOfflineWait, ssUseLibretro = oldBase, oldID, oldPass, oldInterval, oldOffline, oldLibretro
	})
}

// stubLibretroEnv points the libretro thumbnail client at baseURL, keeping the
// libretro art source enabled.
func stubLibretroEnv(t *testing.T, baseURL string) {
	t.Helper()
	oldURL, oldInterval, oldOffline, oldLibretro := libretroThumbsURL, ssMinInterval, ssOfflineWait, ssUseLibretro
	libretroThumbsURL, ssMinInterval, ssOfflineWait, ssUseLibretro = baseURL, 0, 50*time.Millisecond, true
	t.Cleanup(func() {
		libretroThumbsURL, ssMinInterval, ssOfflineWait, ssUseLibretro = oldURL, oldInterval, oldOffline, oldLibretro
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
	if got := query["sha1"]; len(got) != 1 || got[0] != hex.EncodeToString(sha1Sum[:]) {
		t.Errorf("sha1 = %v", got)
	}
	md5Sum := md5.Sum(content)
	if got := query["md5"]; len(got) != 1 || got[0] != hex.EncodeToString(md5Sum[:]) {
		t.Errorf("md5 = %v", got)
	}
}

func TestSSHashROMZipCRC(t *testing.T) {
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
			payload = []byte("<xml/>") // smaller entry, must not be picked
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
	wantCRC := fmt.Sprintf("%08x", crc32.ChecksumIEEE(inner))
	if h.CRC != wantCRC {
		t.Errorf("CRC = %q, want %q", h.CRC, wantCRC)
	}
	// Container itself is hashed for sha1/md5.
	raw, err := os.ReadFile(zr)
	if err != nil {
		t.Fatalf("read zip: %v", err)
	}
	sha1Sum := sha1.Sum(raw)
	if h.SHA1 != hex.EncodeToString(sha1Sum[:]) {
		t.Errorf("SHA1 should be of the zip container")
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
	if h.SHA1 != hex.EncodeToString(sha1Sum[:]) || h.Size != int64(len(big)) {
		t.Errorf("expected largest referenced track hashed, got %+v", h)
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
	settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})

	var mu sync.Mutex
	var artEvents, statusEvents []string
	s := NewScraper(settings, newStubWiFi(nil), romsDir,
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
	s := NewScraper(settings, newStubWiFi(nil), romsDir, nil, nil)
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
	settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})
	s := NewScraper(settings, newStubWiFi(nil), romsDir, nil, nil)
	defer func() { _ = s.Close() }()

	game := GameEntry{Title: "Obscure", System: "sfc", Versions: []GameVersion{{Path: rom}}}
	s.Enqueue([]GameEntry{game})

	marker := ssMissingPath(romsDir, "sfc", "Obscure")
	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})

	// The marker suppresses retries.
	s.Enqueue([]GameEntry{game})
	time.Sleep(300 * time.Millisecond)
	if n := infoHits.Load(); n != 1 {
		t.Errorf("info requests = %d, want 1", n)
	}

	// Stale markers are retried after the negative-cache window.
	stale := time.Now().Add(-ssMissingRetryAfter - time.Hour)
	if err := os.Chtimes(marker, stale, stale); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	s.Enqueue([]GameEntry{game})
	waitFor(t, 5*time.Second, func() bool {
		return infoHits.Load() == 2
	})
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
	settings.Update(func(s *Settings) {
		s.ScreenscraperUser = new("user")
		s.ScreenscraperPassword = new("pass")
	})

	wifi := newStubWiFi(nil)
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

func TestLibretroNameSanitize(t *testing.T) {
	if got := libretroSanitize(`A/B: C&D *E? "F" <G>`); got != "A_B_ C_D _E_ _F_ _G_" {
		t.Errorf("libretroSanitize = %q", got)
	}
	names := libretroNames("md", filepath.Join("roms", "md", "Sonic & Knuckles (World).md"), "Sonic & Knuckles")
	want := []string{"Sonic _ Knuckles (World)", "Sonic _ Knuckles"}
	if !slices.Equal(names, want) {
		t.Errorf("libretroNames = %q, want %q", names, want)
	}
}

func TestArcadeTitlesVendored(t *testing.T) {
	titles := arcadeTitles()
	if len(titles) < 5000 {
		t.Fatalf("arcadeTitles has only %d entries, expected the full FBNeo dat", len(titles))
	}
	if got := titles["mslug"]; got != "Metal Slug - Super Vehicle-001" {
		t.Errorf("mslug = %q", got)
	}
	if got := titles["kof97"]; got != "The King of Fighters '97 (NGM-2320)" {
		t.Errorf("kof97 = %q", got)
	}
}

func TestScraperLibretroArcadeResolvesTitle(t *testing.T) {
	romsDir := t.TempDir()
	rom := filepath.Join(romsDir, "arcade", "mslug.zip")
	if err := os.MkdirAll(filepath.Dir(rom), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(rom, []byte("romdata"), 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}

	var gotPath atomic.Value
	fbneo := url.PathEscape("FBNeo - Arcade Games")
	pngData := testPNG(t, 4, 4)
	mux := http.NewServeMux()
	mux.HandleFunc("/"+fbneo+"/", func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.EscapedPath())
		_, _ = w.Write(pngData)
	})
	srv := httptest.NewServer(mux)
	stubLibretroEnv(t, srv.URL)
	t.Cleanup(srv.Close)

	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	s := NewScraper(settings, newStubWiFi(nil), romsDir, nil, nil)
	defer func() { _ = s.Close() }()

	// Zip-name games have a bare title; the vendored dat must resolve it.
	game := GameEntry{Title: "mslug", System: "arcade", Versions: []GameVersion{{Path: rom}}}
	s.Enqueue([]GameEntry{game})

	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(romsDir, "arcade", ".info", "media", "mslug.png"))
		return err == nil
	})
	want := "/" + fbneo + "/Named_Titles/" + url.PathEscape("Metal Slug - Super Vehicle-001") + ".png"
	if p, _ := gotPath.Load().(string); p != want {
		t.Errorf("requested %q, want %q", p, want)
	}
}

// libretroHarness wires a Scraper in libretro mode against a stub thumbnail
// server and returns hit counters per art set.
func libretroHarness(t *testing.T, romsDir string) (*Scraper, *atomic.Int32, *atomic.Int32, *atomic.Int32) {
	t.Helper()

	var titlesHits, snapsHits, boxHits atomic.Int32
	pngData := testPNG(t, 8, 6)
	sfc := url.PathEscape("Nintendo - Super Nintendo Entertainment System")
	mux := http.NewServeMux()
	mux.HandleFunc("/"+sfc+"/Named_Titles/", func(w http.ResponseWriter, _ *http.Request) {
		titlesHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/"+sfc+"/Named_Snaps/", func(w http.ResponseWriter, _ *http.Request) {
		snapsHits.Add(1)
		_, _ = w.Write(pngData)
	})
	mux.HandleFunc("/"+sfc+"/Named_Boxarts/", func(w http.ResponseWriter, _ *http.Request) {
		boxHits.Add(1)
		_, _ = w.Write(pngData)
	})
	srv := httptest.NewServer(mux)
	stubLibretroEnv(t, srv.URL)
	t.Cleanup(srv.Close)

	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	s := NewScraper(settings, newStubWiFi(nil), romsDir, nil, nil)
	t.Cleanup(func() { _ = s.Close() })

	return s, &titlesHits, &snapsHits, &boxHits
}

func TestScraperLibretroFallbackChain(t *testing.T) {
	romsDir := t.TempDir()
	rom := filepath.Join(romsDir, "sfc", "Super Game (USA).sfc")
	if err := os.MkdirAll(filepath.Dir(rom), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(rom, []byte("romdata"), 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}

	s, titlesHits, snapsHits, boxHits := libretroHarness(t, romsDir)
	game := GameEntry{Title: "Super Game", System: "sfc", Versions: []GameVersion{{Path: rom}}}
	s.Enqueue([]GameEntry{game})

	art := filepath.Join(romsDir, "sfc", ".info", "media", "Super Game.png")
	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(art)
		return err == nil
	})

	// Titles missed, snaps answered — and the file is the stub PNG.
	pngData := testPNG(t, 8, 6)
	got, err := os.ReadFile(art)
	if err != nil {
		t.Fatalf("read art: %v", err)
	}
	if !bytes.Equal(got, pngData) {
		t.Errorf("saved art content mismatch")
	}
	if n := titlesHits.Load(); n < 1 {
		t.Errorf("expected at least one Named_Titles attempt, got %d", n)
	}
	if n := snapsHits.Load(); n != 1 {
		t.Errorf("Named_Snaps attempts = %d, want 1 (rom name hit)", n)
	}
	if n := boxHits.Load(); n != 0 {
		t.Errorf("Named_Boxarts attempts = %d, want 0", n)
	}

	// With art present, re-enqueueing must not hit the server at all.
	before := titlesHits.Load() + snapsHits.Load() + boxHits.Load()
	s.Enqueue([]GameEntry{game})
	time.Sleep(300 * time.Millisecond)
	after := titlesHits.Load() + snapsHits.Load() + boxHits.Load()
	if after != before {
		t.Errorf("unexpected extra thumbnail requests after art landed: %d -> %d", before, after)
	}
}

func TestScraperLibretroNegativeCache(t *testing.T) {
	romsDir := t.TempDir()
	rom := filepath.Join(romsDir, "sfc", "Obscure (EU).sfc")
	if err := os.MkdirAll(filepath.Dir(rom), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(rom, []byte("romdata"), 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}

	var hits atomic.Int32
	sfc := url.PathEscape("Nintendo - Super Nintendo Entertainment System")
	mux := http.NewServeMux()
	mux.HandleFunc("/"+sfc+"/", func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	stubLibretroEnv(t, srv.URL)
	t.Cleanup(srv.Close)

	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	s := NewScraper(settings, newStubWiFi(nil), romsDir, nil, nil)
	defer func() { _ = s.Close() }()

	game := GameEntry{Title: "Obscure", System: "sfc", Versions: []GameVersion{{Path: rom}}}
	s.Enqueue([]GameEntry{game})

	marker := ssMissingPath(romsDir, "sfc", "Obscure")
	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})

	// The marker suppresses retries.
	s.Enqueue([]GameEntry{game})
	time.Sleep(300 * time.Millisecond)
	if n := hits.Load(); n != 6 { // 3 sets x 2 name candidates
		t.Errorf("thumbnail attempts = %d, want 6", n)
	}
}

func TestScraperLibretroNeedsNoAccount(t *testing.T) {
	romsDir := t.TempDir()
	rom := filepath.Join(romsDir, "sfc", "Game (World).sfc")
	if err := os.MkdirAll(filepath.Dir(rom), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(rom, []byte("romdata"), 0644); err != nil {
		t.Fatalf("write rom: %v", err)
	}

	var hits atomic.Int32
	sfc := url.PathEscape("Nintendo - Super Nintendo Entertainment System")
	pngData := testPNG(t, 4, 4)
	mux := http.NewServeMux()
	mux.HandleFunc("/"+sfc+"/", func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(pngData)
	})
	srv := httptest.NewServer(mux)
	stubLibretroEnv(t, srv.URL)
	t.Cleanup(srv.Close)

	// Settings store without any ScreenScraper account configured.
	settings := NewSettingsStore(filepath.Join(t.TempDir(), "settings.json"))
	s := NewScraper(settings, newStubWiFi(nil), romsDir, nil, nil)
	defer func() { _ = s.Close() }()

	game := GameEntry{Title: "Game", System: "sfc", Versions: []GameVersion{{Path: rom}}}
	s.Enqueue([]GameEntry{game})

	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(romsDir, "sfc", ".info", "media", "Game.png"))
		return err == nil
	})
}
