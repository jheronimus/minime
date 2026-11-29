package main

import (
	"archive/zip"
	"context"
	"crypto/md5"
	"crypto/sha1"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ScreenScraper API credentials. Every API v2 call identifies the frontend
// with a developer account (registered by presenting the software on the
// WebAPI forum) plus the per-user account entered in the Online accounts menu.
//
// TODO: fill in Minime's developer credentials once the screenscraper.fr
// team issues them. The scraper stays idle while either is empty.
var (
	ssDevID       = ""
	ssDevPassword = ""
)

// ssUseLibretro selects the art source. While Minime's ScreenScraper developer
// credentials are pending, art comes from the anonymous libretro thumbnail
// server (no account, no quotas). Flip to false once the key is baked in.
var ssUseLibretro = true

// Vars so tests can point the client at a stub server and drop the pacing.
var (
	ssBaseURL     = "https://www.screenscraper.fr/api2/jeuInfos.php"
	ssSoftName    = "minime"
	ssHTTP        = &http.Client{Timeout: 30 * time.Second}
	ssMinInterval = time.Second
	ssOfflineWait = 30 * time.Second

	libretroThumbsURL = "https://thumbnails.libretro.com"
)

// systemLibretroNames maps roms/<system> folder names to the libretro
// thumbnail system directories that may hold its art, first match wins.
var systemLibretroNames = map[string][]string{
	"32x":    {"Sega - 32X"},
	"arcade": {"FBNeo - Arcade Games", "MAME"},
	"dc":     {"Sega - Dreamcast"},
	"fc":     {"Nintendo - Nintendo Entertainment System", "Nintendo - Family Computer Disk System"},
	"gb":     {"Nintendo - Game Boy"},
	"gba":    {"Nintendo - Game Boy Advance"},
	"gbc":    {"Nintendo - Game Boy Color"},
	"gg":     {"Sega - Game Gear"},
	"lynx":   {"Atari - Lynx"},
	"md":     {"Sega - Mega Drive - Genesis"},
	"mdcd":   {"Sega - Mega-CD - Sega CD"},
	"n64":    {"Nintendo - Nintendo 64"},
	"nds":    {"Nintendo - Nintendo DS"},
	"ngp":    {"SNK - Neo Geo Pocket Color", "SNK - Neo Geo Pocket"},
	"pce":    {"NEC - PC Engine - TurboGrafx 16"},
	"pcecd":  {"NEC - PC Engine CD - TurboGrafx-CD"},
	"psp":    {"Sony - PlayStation Portable"},
	"psx":    {"Sony - PlayStation"},
	"sfc":    {"Nintendo - Super Nintendo Entertainment System"},
	"sgfx":   {"NEC - PC Engine SuperGrafx"},
	"sms":    {"Sega - Master System - Mark III"},
	"ss":     {"Sega - Saturn"},
	"ws":     {"Bandai - WonderSwan", "Bandai - WonderSwan Color"},
}

// libretroArtSets is the thumbnail-set fallback order: title screens first
// (the look the grid mimics), then in-game snapshots, then box art.
var libretroArtSets = []string{"Named_Titles", "Named_Snaps", "Named_Boxarts"}

// arcadeNamesTxt holds the vendored FinalBurn Neo arcade set names mapped to
// game titles, one "romname<TAB>title" pair per line. Generated from the
// libretro/FBNeo dat "FinalBurn Neo (ClrMame Pro XML, Arcade only).dat"
// (v1.0.0.03) by extracting every <game>/<description> pair; regenerate the
// same way when the dat is refreshed.
//
//go:embed arcade_names.txt
var arcadeNamesTxt string

// arcadeTitles lazily parses arcadeNamesTxt into a lookup keyed by ROM set
// name (the zip basename).
var arcadeTitles = sync.OnceValue(func() map[string]string {
	m := make(map[string]string, 9000)
	for line := range strings.SplitSeq(arcadeNamesTxt, "\n") {
		name, title, ok := strings.Cut(line, "\t")
		if ok && name != "" && title != "" {
			m[strings.ToLower(name)] = title
		}
	}
	return m
})

// ssMissingRetryAfter is how long a "game not found" answer is cached on disk
// before the entry is retried.
const ssMissingRetryAfter = 7 * 24 * time.Hour

// ssRegions is the artwork region priority order.
var ssRegions = []string{"wor", "us", "eu", "jp"}

// systemScreenscraperIDs maps roms/<system> folder names to ScreenScraper
// system IDs (WebAPI systemeid).
var systemScreenscraperIDs = map[string]int{
	"32x":    19,  // Sega 32X
	"arcade": 75,  // Arcade (FBNeo)
	"dc":     23,  // Dreamcast
	"fc":     3,   // NES / Famicom
	"gb":     9,   // Game Boy
	"gba":    12,  // Game Boy Advance
	"gbc":    10,  // Game Boy Color
	"gg":     21,  // Game Gear
	"lynx":   28,  // Atari Lynx
	"md":     1,   // Mega Drive / Genesis
	"mdcd":   20,  // Mega CD / Sega CD
	"n64":    14,  // Nintendo 64
	"nds":    15,  // Nintendo DS
	"ngp":    25,  // Neo Geo Pocket
	"pce":    31,  // PC Engine
	"pcecd":  114, // PC Engine CD
	"psp":    61,  // PlayStation Portable
	"psx":    57,  // PlayStation
	"sfc":    4,   // Super Nintendo
	"sgfx":   105, // PC Engine SuperGrafx
	"sms":    2,   // Master System
	"ss":     22,  // Saturn
	"ws":     45,  // WonderSwan
}

// Sentinel errors surfaced by the API client, matched by the worker.
var (
	ErrNotFound        = errors.New("screenscraper: game not found")
	ErrRateLimited     = errors.New("screenscraper: rate limited")
	ErrQuotaExceeded   = errors.New("screenscraper: daily quota exceeded")
	ErrServerSaturated = errors.New("screenscraper: server overloaded")
	ErrAPIClosed       = errors.New("screenscraper: API closed")
	ErrAuth            = errors.New("screenscraper: authentication failed")
)

// ssMedia is one artwork entry of a jeuInfos response. ScreenScraper returns
// ready-to-download URLs, one per type/region combination.
type ssMedia struct {
	Type   string `json:"type"`
	Parent string `json:"parent"`
	URL    string `json:"url"`
	Format string `json:"format"`
	Region string `json:"region"`
}

type ssGameResp struct {
	Response struct {
		Game struct {
			Medias []ssMedia `json:"medias"`
		} `json:"jeu"`
	} `json:"response"`
}

// ssROMHash carries the checksums sent with a jeuInfos query.
type ssROMHash struct {
	SHA1 string
	MD5  string
	CRC  string // CRC32 of the payload inside a .zip, empty otherwise
	Size int64
}

// ssHashROM computes the checksums ScreenScraper should match for a local
// file. Cue/M3U playlists are hashed through their largest referenced track,
// and zips additionally report the inner file's CRC (read from the central
// directory, no decompression) because zip containers themselves are not
// reliably indexed.
func ssHashROM(path string) (ssROMHash, error) {
	target := path
	if ext := filepath.Ext(path); strings.EqualFold(ext, ".cue") || strings.EqualFold(ext, ".m3u") {
		if biggest := ssLargestPlaylistFile(path); biggest != "" {
			target = biggest
		}
	}

	f, err := os.Open(target)
	if err != nil {
		return ssROMHash{}, err
	}
	defer func() { _ = f.Close() }()

	sha1w, md5w := sha1.New(), md5.New()
	size, err := io.Copy(io.MultiWriter(sha1w, md5w), f)
	if err != nil {
		return ssROMHash{}, err
	}

	h := ssROMHash{
		SHA1: hex.EncodeToString(sha1w.Sum(nil)),
		MD5:  hex.EncodeToString(md5w.Sum(nil)),
		Size: size,
	}
	if strings.EqualFold(filepath.Ext(path), ".zip") {
		h.CRC = ssZipInnerCRC(path)
	}
	return h, nil
}

// ssLargestPlaylistFile resolves a .cue/.m3u playlist to the largest file it
// references (following one .cue indirection from .m3u), falling back to the
// playlist itself.
func ssLargestPlaylistFile(path string) string {
	candidates := []string{path}
	for _, ref := range parsePlaylistRefs(path, strings.ToLower(filepath.Ext(path))) {
		p := filepath.Join(filepath.Dir(path), ref)
		candidates = append(candidates, p)
		if strings.EqualFold(filepath.Ext(p), ".cue") {
			for _, sub := range parsePlaylistRefs(p, ".cue") {
				candidates = append(candidates, filepath.Join(filepath.Dir(p), sub))
			}
		}
	}

	best, bestSize := "", int64(-1)
	for _, c := range candidates {
		fi, err := os.Stat(c)
		if err != nil || fi.Size() <= bestSize {
			continue
		}
		best, bestSize = c, fi.Size()
	}
	return best
}

// ssZipInnerCRC returns the hex CRC32 of the largest file inside a zip, read
// from the central directory.
func ssZipInnerCRC(path string) string {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return ""
	}
	defer func() { _ = zr.Close() }()

	bestCRC, bestSize := uint32(0), int64(-1)
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || int64(f.UncompressedSize64) <= bestSize {
			continue
		}
		bestCRC, bestSize = f.CRC32, int64(f.UncompressedSize64)
	}
	if bestSize < 0 {
		return ""
	}
	return fmt.Sprintf("%08x", bestCRC)
}

// ssGameInfo queries ScreenScraper for the game matching a local ROM file and
// returns its available media entries.
func ssGameInfo(ctx context.Context, user, pass, system, path string) ([]ssMedia, error) {
	sysID, ok := systemScreenscraperIDs[system]
	if !ok {
		return nil, fmt.Errorf("screenscraper: no system id for %q", system)
	}
	h, err := ssHashROM(path)
	if err != nil {
		return nil, fmt.Errorf("screenscraper: hashing %s: %w", filepath.Base(path), err)
	}

	u, err := url.Parse(ssBaseURL)
	if err != nil {
		return nil, fmt.Errorf("screenscraper: parsing base url: %w", err)
	}
	q := u.Query()
	q.Set("output", "json")
	q.Set("devid", ssDevID)
	q.Set("devpassword", ssDevPassword)
	q.Set("softname", ssSoftName)
	q.Set("ssid", user)
	q.Set("sspassword", pass)
	q.Set("sha1", h.SHA1)
	q.Set("md5", h.MD5)
	if h.CRC != "" {
		q.Set("crc", h.CRC)
	}
	q.Set("romtaille", strconv.FormatInt(h.Size, 10))
	q.Set("romtype", "rom")
	q.Set("romnom", filepath.Base(path))
	q.Set("systemeid", strconv.Itoa(sysID))
	u.RawQuery = q.Encode()

	body, err := ssGet(ctx, u.String())
	if err != nil {
		return nil, err
	}

	var parsed ssGameResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		// ScreenScraper answers some lookup misses as plain text.
		if strings.Contains(string(body), "non trouv") {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("screenscraper: parsing response: %w", err)
	}
	return parsed.Response.Game.Medias, nil
}

// ssGet performs a GET against the ScreenScraper API and maps the documented
// HTTP statuses to their sentinel errors.
func ssGet(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("screenscraper: building request: %w", err)
	}
	resp, err := ssHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("screenscraper: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("screenscraper: reading response: %w", err)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return body, nil
	case http.StatusBadRequest:
		return nil, fmt.Errorf("screenscraper: bad request: %s", ssTrimBody(body))
	case http.StatusUnauthorized: // server saturated, retry later
		return nil, ErrServerSaturated
	case http.StatusForbidden:
		return nil, ErrAuth
	case http.StatusNotFound:
		return nil, ErrNotFound
	case http.StatusLocked: // API fully closed
		return nil, fmt.Errorf("%w: %s", ErrAPIClosed, ssTrimBody(body))
	case http.StatusUpgradeRequired: // client blacklisted
		return nil, fmt.Errorf("%w: client blacklisted", ErrAPIClosed)
	case http.StatusTooManyRequests:
		return nil, ErrRateLimited
	case 430: // daily scrape quota exhausted
		return nil, ErrQuotaExceeded
	case http.StatusRequestHeaderFieldsTooLarge: // reused as "too many unknown roms"
		return nil, fmt.Errorf("%w: too many unknown roms", ErrQuotaExceeded)
	default:
		return nil, fmt.Errorf("screenscraper: HTTP %d: %s", resp.StatusCode, ssTrimBody(body))
	}
}

// ssTrimBody shortens a plain-text error body for display.
func ssTrimBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// ssPickMedia returns the URL and format of the highest-priority media of the
// requested type, preferring regions wor → us → eu → jp over any region.
func ssPickMedia(medias []ssMedia, mediaType string) (url, format string, ok bool) {
	for _, region := range ssRegions {
		for _, m := range medias {
			if m.Parent == "jeu" && m.Type == mediaType && m.Region == region && m.URL != "" {
				return m.URL, m.Format, true
			}
		}
	}
	for _, m := range medias {
		if m.Parent == "jeu" && m.Type == mediaType && m.URL != "" {
			return m.URL, m.Format, true
		}
	}
	return "", "", false
}

// errHTTP404 marks a missing remote file so callers can distinguish "no such
// art" from server hiccups.
var errHTTP404 = errors.New("HTTP 404")

// ssDownload saves a media URL to dst atomically via temp file + rename.
func ssDownload(ctx context.Context, rawURL, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("downloading media: %w", err)
	}
	resp, err := ssHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("downloading media: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("downloading media: %w", errHTTP404)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading media: HTTP %d", resp.StatusCode)
	}

	tmp := dst + ".tmp"
	err = func() error {
		f, err := os.Create(tmp)
		if err != nil {
			return fmt.Errorf("creating %s: %w", tmp, err)
		}
		_, err = io.Copy(f, resp.Body)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return err
	}()
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("downloading media: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("saving media to %s: %w", dst, err)
	}
	return nil
}

// ssMediaDir is where scraped art lives for a system. The dot-prefixed .info
// directory is ignored by the ROM scanner and file watcher.
func ssMediaDir(romsDir, system string) string {
	return filepath.Join(romsDir, system, ".info", "media")
}

// artPaths lists the candidate image files for a game in display preference
// order: screenshot first, then the wheel logo. This function owns the
// on-disk art naming contract for the whole package: the scraper writes to
// these paths and the browser reads from them, so neither side may guess a
// layout the other doesn't know.
func artPaths(romsDir, system, title string) []string {
	dir := ssMediaDir(romsDir, system)
	return []string{
		filepath.Join(dir, title+".png"),
		filepath.Join(dir, title+".jpg"),
		filepath.Join(dir, title+".jpeg"),
		filepath.Join(dir, title+"_wheel.png"),
		filepath.Join(dir, title+"_wheel.jpg"),
	}
}

// ssMissingPath is the negative-cache marker for a game without API data.
func ssMissingPath(romsDir, system, title string) string {
	return filepath.Join(ssMediaDir(romsDir, system), title+".missing")
}

// ssArtName builds an art filename with an extension matching the source
// media format (defaulting to png).
func ssArtName(base, format string) string {
	switch strings.ToLower(format) {
	case "jpg":
		return base + ".jpg"
	case "jpeg":
		return base + ".jpeg"
	default:
		return base + ".png"
	}
}

// libretroNames lists the thumbnail filenames to try for a game: the ROM file
// name first (libretro names thumbnails after the ROM, region brackets
// included), then the display title without brackets. Arcade sets resolve
// through the vendored FBNeo dat first, since thumbnails are titled by game
// name, not by zip name.
func libretroNames(system, romPath, title string) []string {
	base := strings.TrimSuffix(filepath.Base(romPath), filepath.Ext(romPath))
	var out []string
	if system == "arcade" && base != "" {
		if resolved, ok := arcadeTitles()[strings.ToLower(base)]; ok {
			out = append(out, libretroSanitize(resolved))
		}
	}
	if base != "" {
		out = append(out, libretroSanitize(base))
	}
	if title != "" && title != base {
		out = append(out, libretroSanitize(title))
	}
	return out
}

// libretroSanitize replaces filesystem-illegal characters with "_", matching
// the libretro thumbnail naming convention.
func libretroSanitize(name string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '&', '*', '/', ':', '`', '<', '>', '?', '\\', '|', '"':
			return '_'
		}
		return r
	}, name)
}

// Scraper fetches box art for games from ScreenScraper in a single background
// worker. It is a no-op until developer credentials are baked in and the user
// configures an account in the Online accounts menu.
type Scraper struct {
	settings *SettingsStore
	wifi     WiFiBackend
	romsDir  string
	onArt    func(system, title string)
	onStatus func(msg string)

	mu      sync.Mutex
	pending []ssJob
	queued  chan struct{}

	lastReq   time.Time
	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// ssJob pairs a game with its attempt count so permanently failing entries
// are dropped instead of looping forever.
type ssJob struct {
	entry    GameEntry
	attempts int
}

// NewScraper constructs the scraper and starts its worker goroutine.
func NewScraper(settings *SettingsStore, wifi WiFiBackend, romsDir string, onArt func(system, title string), onStatus func(msg string)) *Scraper {
	s := &Scraper{
		settings: settings,
		wifi:     wifi,
		romsDir:  romsDir,
		onArt:    onArt,
		onStatus: onStatus,
		queued:   make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
	}
	s.wg.Go(s.run)
	return s
}

// Close stops the worker goroutine. Safe to call twice.
func (s *Scraper) Close() error {
	s.closeOnce.Do(func() { close(s.stopCh) })
	s.wg.Wait()
	return nil
}

// Enqueue adds games to the scrape queue. Safe to call on every rescan;
// entries that already have art (or a fresh negative-cache marker) are
// skipped when processed.
func (s *Scraper) Enqueue(games []GameEntry) {
	s.mu.Lock()
	inQueue := make(map[string]bool, len(s.pending))
	for _, j := range s.pending {
		inQueue[ssJobKey(j.entry)] = true
	}
	added := false
	for _, g := range games {
		if g.Title == "" {
			continue
		}
		key := ssJobKey(g)
		if inQueue[key] {
			continue
		}
		inQueue[key] = true
		s.pending = append(s.pending, ssJob{entry: g})
		added = true
	}
	s.mu.Unlock()

	if added {
		select {
		case s.queued <- struct{}{}:
		default:
		}
	}
}

// Nudge re-kicks the worker, e.g. right after credentials were configured.
func (s *Scraper) Nudge() {
	select {
	case s.queued <- struct{}{}:
	default:
	}
}

// ssJobKey identifies a game within the queue.
func ssJobKey(g GameEntry) string {
	return g.System + "\x00" + g.Title
}

func (s *Scraper) run() {
	for {
		select {
		case <-s.stopCh:
			return
		case <-s.queued:
			s.drain()
		}
	}
}

// drain processes pending games until the queue is empty or scraping must
// pause (offline, no credentials, quota exhausted, API closed).
func (s *Scraper) drain() {
	for {
		select {
		case <-s.stopCh:
			return
		default:
		}
		if !s.canScrape() {
			return
		}
		if !s.wifiConnected() {
			s.sleep(ssOfflineWait)
			continue
		}

		job, ok := s.next()
		if !ok {
			return
		}
		if err := s.scrapeOne(job.entry); err != nil {
			switch {
			case errors.Is(err, ErrNotFound):
				s.markMissing(job.entry)
			case errors.Is(err, ErrRateLimited):
				s.requeue(job)
				s.sleep(10 * time.Second)
			case errors.Is(err, ErrQuotaExceeded):
				s.report("Daily ScreenScraper quota reached — resuming later")
				s.requeue(job)
				s.sleep(10 * time.Minute)
			case errors.Is(err, ErrServerSaturated):
				s.requeue(job)
				s.sleep(time.Minute)
			case errors.Is(err, ErrAPIClosed):
				return
			case errors.Is(err, ErrAuth):
				s.report("ScreenScraper login failed — check Online accounts")
				return
			default:
				job.attempts++
				if job.attempts < 3 {
					s.requeue(job)
					s.sleep(30 * time.Second)
				}
			}
		}
	}
}

// canScrape reports whether scraping can run at all. The libretro thumbnail
// server is anonymous and always allowed; the screenscraper flow additionally
// requires baked-in developer credentials and a configured user account.
func (s *Scraper) canScrape() bool {
	if ssUseLibretro {
		return true
	}
	if ssDevID == "" || ssDevPassword == "" {
		return false
	}
	st := s.settings.Snapshot()
	return st.ScreenscraperUser != nil && st.ScreenscraperPassword != nil
}

// scrapeLibretro fetches art from the anonymous libretro thumbnail server,
// trying Named_Titles, then Named_Snaps, then Named_Boxarts of each candidate
// system directory, and saves the first hit as the game's display art.
func (s *Scraper) scrapeLibretro(g GameEntry) error {
	systems := systemLibretroNames[g.System]
	names := libretroNames(g.System, g.Versions[0].Path, g.Title)
	if len(systems) == 0 || len(names) == 0 {
		return ErrNotFound
	}

	dir := ssMediaDir(s.romsDir, g.System)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("libretro: creating media dir: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dst := filepath.Join(dir, ssArtName(g.Title, "png"))
	var retryable error
	for _, set := range libretroArtSets {
		for _, sys := range systems {
			for _, name := range names {
				s.pace()
				u := fmt.Sprintf("%s/%s/%s/%s.png", libretroThumbsURL, url.PathEscape(sys), set, url.PathEscape(name))
				err := ssDownload(ctx, u, dst)
				if err == nil {
					if s.onArt != nil {
						s.onArt(g.System, g.Title)
					}
					return nil
				}
				if !errors.Is(err, errHTTP404) {
					retryable = err
				}
			}
		}
	}
	if retryable != nil {
		return retryable
	}
	return ErrNotFound
}

// wifiConnected reports whether the device has network. A missing or
// unavailable backend (desktop simulator) is treated as online — actual
// connectivity is proven by the HTTP request itself.
func (s *Scraper) wifiConnected() bool {
	if s.wifi == nil {
		return true
	}
	st := s.wifi.State()
	if !st.Available {
		return true
	}
	return st.ConnectedSSID != ""
}

// next pops the first game that still needs art from the pending queue.
func (s *Scraper) next() (ssJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.pending) > 0 {
		job := s.pending[0]
		s.pending = s.pending[1:]
		if s.needsArt(job.entry) {
			return job, true
		}
	}
	return ssJob{}, false
}

// needsArt reports whether a game lacks art and isn't inside the
// negative-cache window for a previous "not found" answer.
func (s *Scraper) needsArt(g GameEntry) bool {
	for _, p := range artPaths(s.romsDir, g.System, g.Title) {
		if _, err := os.Stat(p); err == nil {
			return false
		}
	}
	if fi, err := os.Stat(ssMissingPath(s.romsDir, g.System, g.Title)); err == nil {
		return time.Since(fi.ModTime()) >= ssMissingRetryAfter
	}
	return true
}

// requeue puts a job back at the front of the pending queue.
func (s *Scraper) requeue(job ssJob) {
	s.mu.Lock()
	s.pending = append([]ssJob{job}, s.pending...)
	s.mu.Unlock()
}

// scrapeOne fetches and saves the artwork of a single game from the active
// art source. The screenscraper flow prefers the screenshot as display art
// and stores the wheel logo as fallback.
func (s *Scraper) scrapeOne(g GameEntry) error {
	if len(g.Versions) == 0 {
		return nil
	}
	if ssUseLibretro {
		return s.scrapeLibretro(g)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	user, pass := s.creds()
	s.pace()
	medias, err := ssGameInfo(ctx, user, pass, g.System, g.Versions[0].Path)
	if err != nil {
		return err
	}

	dir := ssMediaDir(s.romsDir, g.System)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("screenscraper: creating media dir: %w", err)
	}

	saved := false
	if u, format, ok := ssPickMedia(medias, "ss"); ok {
		s.pace()
		if err := ssDownload(ctx, u, filepath.Join(dir, ssArtName(g.Title, format))); err == nil {
			saved = true
		}
	}
	if u, format, ok := ssPickMedia(medias, "wheel"); ok {
		s.pace()
		if err := ssDownload(ctx, u, filepath.Join(dir, ssArtName(g.Title+"_wheel", format))); err == nil {
			saved = true
		}
	}
	if saved && s.onArt != nil {
		s.onArt(g.System, g.Title)
	}
	return nil
}

// creds returns the configured ScreenScraper account.
func (s *Scraper) creds() (user, pass string) {
	st := s.settings.Snapshot()
	if st.ScreenscraperUser != nil {
		user = *st.ScreenscraperUser
	}
	if st.ScreenscraperPassword != nil {
		pass = *st.ScreenscraperPassword
	}
	return user, pass
}

// pace enforces the minimum interval between ScreenScraper HTTP requests.
func (s *Scraper) pace() {
	if wait := ssMinInterval - time.Since(s.lastReq); wait > 0 {
		s.sleep(wait)
	}
	s.lastReq = time.Now()
}

// sleep waits for d, returning early when the scraper is stopped.
func (s *Scraper) sleep(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.stopCh:
	case <-t.C:
	}
}

// markMissing records the negative-cache marker for a game the API has no
// data for, so it isn't retried on every rescan.
func (s *Scraper) markMissing(g GameEntry) {
	if err := os.MkdirAll(ssMediaDir(s.romsDir, g.System), 0755); err != nil {
		return
	}
	stamp := time.Now().Format(time.RFC3339)
	_ = os.WriteFile(ssMissingPath(s.romsDir, g.System, g.Title), []byte(stamp+"\n"), 0644)
}

// report surfaces a rare scraping event in the browser status bar.
func (s *Scraper) report(msg string) {
	if s.onStatus != nil {
		s.onStatus(msg)
	}
}
