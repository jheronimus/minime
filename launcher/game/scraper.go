package game

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/util"
)

// ScreenScraper API credentials. Every API v2 call identifies the frontend
// with a developer account (registered by presenting the software on the
// WebAPI forum) plus the per-user account entered in the ScreenScraper page.
//
// The developer pair is never committed. scripts/build-launcher.sh injects it
// at link time (-ldflags -X) from repository secrets in CI. The scraper stays
// idle while either is empty, so a keyless local build still works.
var (
	ssDevID       = ""
	ssDevPassword = ""
)

// Vars so tests can point the client at a stub server and drop the pacing.
var (
	ssBaseURL     = "https://www.screenscraper.fr/api2/jeuInfos.php"
	ssSearchURL   = "https://www.screenscraper.fr/api2/jeuRecherche.php"
	ssSoftName    = "minime"
	ssHTTP        = &http.Client{Timeout: 30 * time.Second}
	ssMinInterval = time.Second
	ssOfflineWait = 30 * time.Second
)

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
	"ngp":    25,  // Neo Geo Pocket
	"pce":    31,  // PC Engine
	"pcecd":  114, // PC Engine CD
	"psx":    57,  // PlayStation
	"sfc":    4,   // Super Nintendo
	"sgfx":   105, // PC Engine SuperGrafx
	"sms":    2,   // Master System
	"ws":     45,  // WonderSwan
}

// Sentinel errors surfaced by the API client, matched by the worker.
var (
	ErrNotFound        = errors.New("screenscraper: game not found")
	ErrBadRequest      = errors.New("screenscraper: bad request")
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

// ssROMHash carries the identity sent with a jeuInfos query. Name and Size
// describe the file the user launched; the hashes describe the same bytes, so
// every value in the query is a consistent fingerprint of one artifact.
type ssROMHash struct {
	Name string
	SHA1 string
	MD5  string
	CRC  string
	Size int64
}

// ssHashROM computes the checksums ScreenScraper should match for a local file. Cue/M3U playlists are hashed through their largest referenced track (the actual game data). Everything is hashed as stored: mixing a zip container's SHA1 with an inner entry's CRC produces a fingerprint no database row can match, which silently sent most zipped ROMs to ErrNotFound.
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

	sha1w, md5w, crcw := sha1.New(), md5.New(), crc32.NewIEEE()
	size, err := io.Copy(io.MultiWriter(sha1w, md5w, crcw), f)
	if err != nil {
		return ssROMHash{}, err
	}

	return ssROMHash{
		Name: filepath.Base(path),
		SHA1: strings.ToUpper(hex.EncodeToString(sha1w.Sum(nil))),
		MD5:  strings.ToUpper(hex.EncodeToString(md5w.Sum(nil))),
		CRC:  fmt.Sprintf("%08X", crcw.Sum32()),
		Size: size,
	}, nil
}

// ssLargestPlaylistFile resolves a .cue/.m3u playlist to the largest file it references (following one .cue indirection from .m3u), falling back to the playlist itself.
func ssLargestPlaylistFile(path string) string {
	candidates := []string{path}
	for _, ref := range ParsePlaylistRefs(path, strings.ToLower(filepath.Ext(path))) {
		p := filepath.Join(filepath.Dir(path), ref)
		candidates = append(candidates, p)
		if strings.EqualFold(filepath.Ext(p), ".cue") {
			for _, sub := range ParsePlaylistRefs(p, ".cue") {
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

// ssAPIQuery returns the query parameters every ScreenScraper v2 call carries: the output format, the developer pair and the user account.
func ssAPIQuery(user, pass string) url.Values {
	q := url.Values{}
	q.Set("output", "json")
	q.Set("devid", ssDevID)
	q.Set("devpassword", ssDevPassword)
	q.Set("softname", ssSoftName)
	q.Set("ssid", user)
	q.Set("sspassword", pass)
	return q
}

// ssLookup performs one jeuInfos query. With byHash the request carries the complete CRC/MD5/SHA1/size fingerprint; without it only the filename, size and system are sent so ScreenScraper can match by name.
func ssLookup(ctx context.Context, user, pass, system string, h ssROMHash, byHash bool) ([]ssMedia, error) {
	sysID, ok := systemScreenscraperIDs[system]
	if !ok {
		return nil, fmt.Errorf("screenscraper: no system id for %q", system)
	}

	q := ssAPIQuery(user, pass)
	q.Set("romtype", "rom")
	q.Set("romnom", h.Name)
	q.Set("romtaille", strconv.FormatInt(h.Size, 10))
	q.Set("systemeid", strconv.Itoa(sysID))
	if byHash {
		q.Set("sha1", h.SHA1)
		q.Set("md5", h.MD5)
		q.Set("crc", h.CRC)
	}
	return ssFetchMedias(ctx, q)
}

// SSMatch is one game found by a ScreenScraper name search: a rescrape
// candidate the game options menu can preview and apply.
type SSMatch struct {
	ID     string
	Name   string
	System string
	Region string
}

// Value renders the match's platform and region for the result list.
func (m SSMatch) Value() string {
	value := strings.TrimSpace(m.System + " " + m.Region)
	if value != "" {
		return value
	}
	return "Unknown platform"
}

// ssSearch queries ScreenScraper's game search by name. No system filter: a rescrape is correcting a bad match, and the right game may sit on another platform.
func ssSearch(ctx context.Context, user, pass, query string) ([]SSMatch, error) {
	u, err := url.Parse(ssSearchURL)
	if err != nil {
		return nil, fmt.Errorf("screenscraper: parsing search url: %w", err)
	}
	q := ssAPIQuery(user, pass)
	q.Set("recherche", query)
	u.RawQuery = q.Encode()

	body, err := ssGet(ctx, u.String())
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Response struct {
			Games []struct {
				ID      string            `json:"id"`
				Name    string            `json:"nom"`
				Regions map[string]string `json:"regions"`
				System  struct {
					Name string `json:"text"`
				} `json:"systeme"`
			} `json:"jeux"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		// A search without results can arrive as plain text.
		if strings.Contains(string(body), "non trouv") {
			return nil, nil
		}
		return nil, fmt.Errorf("screenscraper: parsing search response: %w", err)
	}
	matches := make([]SSMatch, 0, len(parsed.Response.Games))
	for _, g := range parsed.Response.Games {
		regions := make([]string, 0, len(g.Regions))
		for _, name := range g.Regions {
			if name != "" {
				regions = append(regions, name)
			}
		}
		slices.Sort(regions)
		matches = append(matches, SSMatch{
			ID:     g.ID,
			Name:   g.Name,
			System: g.System.Name,
			Region: strings.Join(regions, ", "),
		})
	}
	return matches, nil
}

// ssGameMedias fetches the media list of one ScreenScraper game by its id.
func ssGameMedias(ctx context.Context, user, pass, id string) ([]ssMedia, error) {
	q := ssAPIQuery(user, pass)
	q.Set("jeuid", id)
	return ssFetchMedias(ctx, q)
}

// ssFetchMedias runs one jeuInfos query and decodes the game's media list.
// ScreenScraper answers some lookup misses as plain text.
func ssFetchMedias(ctx context.Context, q url.Values) ([]ssMedia, error) {
	u, err := url.Parse(ssBaseURL)
	if err != nil {
		return nil, fmt.Errorf("screenscraper: parsing base url: %w", err)
	}
	u.RawQuery = q.Encode()

	body, err := ssGet(ctx, u.String())
	if err != nil {
		return nil, err
	}

	var parsed ssGameResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		if strings.Contains(string(body), "non trouv") {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("screenscraper: parsing response: %w", err)
	}
	return parsed.Response.Game.Medias, nil
}

// ssGet performs a GET against the ScreenScraper API and maps the documented HTTP statuses to their sentinel errors.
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
		return nil, fmt.Errorf("%w: %s", ErrBadRequest, ssTrimBody(body))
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

// ssPickMedia returns the URL and format of the highest-priority media of the requested type, preferring regions wor → us → eu → jp over any region.
func ssPickMedia(medias []ssMedia, mediaType string) (url, format string, ok bool) {
	return ssPickMediaTypes(medias, mediaType)
}

// ssPickMediaTypes is ssPickMedia with synonyms: ScreenScraper files HD and alternate wheel art under wheel-hd, wheel-carbon and wheel-steel, so only asking for "wheel" silently misses games that carry just one of those.
func ssPickMediaTypes(medias []ssMedia, mediaTypes ...string) (url, format string, ok bool) {
	for _, region := range ssRegions {
		for _, mediaType := range mediaTypes {
			for _, m := range medias {
				if m.Parent == "jeu" && m.Type == mediaType && m.Region == region && m.URL != "" {
					return m.URL, m.Format, true
				}
			}
		}
	}
	for _, mediaType := range mediaTypes {
		for _, m := range medias {
			if m.Parent == "jeu" && m.Type == mediaType && m.URL != "" {
				return m.URL, m.Format, true
			}
		}
	}
	return "", "", false
}

// ssFetch downloads a URL and returns its body.
func ssFetch(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("downloading media: %w", err)
	}
	resp, err := ssHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading media: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading media: HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

// ssDownload saves a media URL to dst atomically.
func ssDownload(ctx context.Context, rawURL, dst string) error {
	data, err := ssFetch(ctx, rawURL)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(dst, data, 0644); err != nil {
		return fmt.Errorf("saving media to %s: %w", dst, err)
	}
	return nil
}

// SSMediaDir is where scraped art lives for a system. The dot-prefixed .info directory is ignored by the ROM scanner and file watcher.
func SSMediaDir(romsDir, system string) string {
	return filepath.Join(romsDir, system, ".info", "media")
}

// artPaths lists the art-file candidates for a game under the media
// directory: stem plus each supported image extension.
func artPaths(romsDir, system, stem string) []string {
	dir := SSMediaDir(romsDir, system)
	return []string{
		filepath.Join(dir, stem+".png"),
		filepath.Join(dir, stem+".jpg"),
		filepath.Join(dir, stem+".jpeg"),
	}
}

// artBgPaths lists the screenshot candidates for a game: the dimmed background layer of the game card. This function owns the on-disk art naming contract for the whole package: the scraper writes to these paths and the browser reads from them, so neither side may guess a layout the other doesn't know.
func artBgPaths(romsDir, system, title string) []string {
	return artPaths(romsDir, system, title)
}

// artLogoPaths lists the wheel-logo candidates drawn over the screenshot.
func artLogoPaths(romsDir, system, title string) []string {
	return artPaths(romsDir, system, title+"_wheel")
}

// ssArtName builds an art filename with an extension matching the source media format (defaulting to png).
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

// Scraper fetches box art for games from ScreenScraper in a single background
// worker. It is a no-op until developer credentials are baked in and the user
// configures an account in the ScreenScraper page.
type Scraper struct {
	settings *platform.SettingsStore
	wifi     platform.WiFiBackend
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
func NewScraper(settings *platform.SettingsStore, wifi platform.WiFiBackend, romsDir string, onArt func(system, title string), onStatus func(msg string)) *Scraper {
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

// Enqueue adds games to the scrape queue. Safe to call on every rescan; entries whose library status is already final are skipped when processed.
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
		util.Kick(s.queued)
	}
}

// Nudge re-kicks the worker, e.g. right after credentials were configured.
func (s *Scraper) Nudge() {
	util.Kick(s.queued)
}

// ssJobKey identifies a game within the queue. The card is part of the key: the same title can exist on both cards.
func ssJobKey(g GameEntry) string {
	return g.Root + "\x00" + g.System + "\x00" + g.Title
}

// romsDirFor resolves the ROM root a game belongs to. Art is always written next to the ROMs it belongs to, on that game's card.
func (s *Scraper) romsDirFor(g GameEntry) string {
	if g.Root != "" {
		return filepath.Join(g.Root, "roms")
	}
	return s.romsDir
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

// drain processes pending games until the queue is empty or scraping must pause (offline, no credentials, quota exhausted, API closed).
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
				if err := s.markMissing(job.entry); err != nil {
					s.report(fmt.Sprintf("Saving scraper status for %s failed: %v", job.entry.Title, err))
				}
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
				s.report("ScreenScraper login failed — check the ScreenScraper page")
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

// canScrape reports whether scraping can run at all: the build must carry developer credentials and the user must have configured an account.
func (s *Scraper) canScrape() bool {
	if ssDevID == "" || ssDevPassword == "" {
		return false
	}
	st := s.settings.Snapshot()
	return st.ScreenscraperUser != nil && st.ScreenscraperPassword != nil
}

// wifiConnected reports whether the device has network. A missing backend is treated as online — actual connectivity is proven by the HTTP request itself.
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

// needsArt reports whether the library still considers a game pending. A screenshot alone is not complete: it gets one lookup for the wheel.
func (s *Scraper) needsArt(g GameEntry) bool {
	// fileExists reports whether path is a regular file or directory.
	fileExists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}
	romsDir := s.romsDirFor(g)
	status := LibraryRecord(romsDir, g.System, g.Title).ScrapeStatus
	if status == ScrapeStatusPending &&
		slices.ContainsFunc(artBgPaths(romsDir, g.System, g.Title), fileExists) &&
		slices.ContainsFunc(artLogoPaths(romsDir, g.System, g.Title), fileExists) {
		if err := librarySetScrapeStatus(romsDir, g.System, g.Title, ScrapeStatusScraped); err != nil {
			s.report(fmt.Sprintf("Saving scraper status for %s failed: %v", g.Title, err))
		}
		return false
	}
	return status != ScrapeStatusScraped && status != ScrapeStatusUnmatched
}

// requeue puts a job back at the front of the pending queue.
func (s *Scraper) requeue(job ssJob) {
	s.mu.Lock()
	s.pending = append([]ssJob{job}, s.pending...)
	s.mu.Unlock()
}

// scrapeOne fetches and saves the artwork of a single game: the screenshot background and the wheel logo. A hash miss is retried by filename before it is persisted as unmatched.
func (s *Scraper) scrapeOne(g GameEntry) error {
	if len(g.Versions) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	user, pass := s.creds()
	rom, err := ssHashROM(g.Versions[0].Path)
	if err != nil {
		return fmt.Errorf("screenscraper: hashing %s: %w", filepath.Base(g.Versions[0].Path), err)
	}

	s.pace()
	medias, err := ssLookup(ctx, user, pass, g.System, rom, true)
	// A miss can arrive as 404, plain text, a rejected request, or a 200 with
	// an empty jeu. Treat them the same: retry by exact filename and size,
	// which rescues repacked archives and trimmed/headered dumps the hashes
	// don't know.
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrBadRequest) || (err == nil && len(medias) == 0) {
		s.pace()
		medias, err = ssLookup(ctx, user, pass, g.System, rom, false)
		// If the API rejects a name-only query too, persist it as unmatched
		// instead of retrying a request it will never accept.
		if errors.Is(err, ErrBadRequest) {
			return ErrNotFound
		}
	}
	if err != nil {
		return err
	}

	ssURL, ssFormat, hasSS := ssPickMedia(medias, "ss")
	wheelURL, wheelFormat, hasWheel := ssPickMediaTypes(medias,
		"wheel", "wheel-hd", "wheel-carbon", "wheel-steel")
	if !hasSS && !hasWheel {
		return ErrNotFound
	}

	dir := SSMediaDir(s.romsDirFor(g), g.System)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("screenscraper: creating media dir: %w", err)
	}

	saved, failed := false, false
	if hasSS {
		s.pace()
		if err := ssDownload(ctx, ssURL, filepath.Join(dir, ssArtName(g.Title, ssFormat))); err == nil {
			saved = true
		} else {
			failed = true
		}
	}
	if hasWheel {
		s.pace()
		if err := ssDownload(ctx, wheelURL, filepath.Join(dir, ssArtName(g.Title+"_wheel", wheelFormat))); err == nil {
			saved = true
		} else {
			failed = true
		}
	}
	if saved && s.onArt != nil {
		s.onArt(g.System, g.Title)
	}
	if failed {
		return fmt.Errorf("screenscraper: downloading art for %s failed", g.Title)
	}

	// The API answered. Remember it even when it had no wheel, so a game
	// without one is not looked up again on every rescan.
	if err := s.markScraped(g); err != nil {
		return fmt.Errorf("screenscraper: saving library status: %w", err)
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

// markMissing persists that the API could not match this game.
func (s *Scraper) markMissing(g GameEntry) error {
	romsDir := s.romsDirFor(g)
	if err := librarySetScrapeStatus(romsDir, g.System, g.Title, ScrapeStatusUnmatched); err != nil {
		return err
	}
	if s.onArt != nil {
		s.onArt(g.System, g.Title)
	}
	return nil
}

// markScraped persists that the API provided artwork for this game.
func (s *Scraper) markScraped(g GameEntry) error {
	romsDir := s.romsDirFor(g)
	return librarySetScrapeStatus(romsDir, g.System, g.Title, ScrapeStatusScraped)
}

// report surfaces a rare scraping event in the browser status bar.
func (s *Scraper) report(msg string) {
	if s.onStatus != nil {
		s.onStatus(msg)
	}
}

// --- Interactive rescrape flow ---

// Available reports whether scraping can run at all: the build must carry developer credentials and the user must have configured an account.
func (s *Scraper) Available() bool {
	return s.canScrape()
}

// SearchGames runs one name search against ScreenScraper.
func (s *Scraper) SearchGames(ctx context.Context, query string) ([]SSMatch, error) {
	user, pass := s.creds()
	s.pace()
	return ssSearch(ctx, user, pass, query)
}

// SSMatchArt holds the artwork of a rescrape match, fetched into memory so
// the game options menu can preview it before applying.
type SSMatchArt struct {
	BG       []byte
	Wheel    []byte
	BGExt    string
	WheelExt string
}

// MatchArt fetches a match's screenshot and wheel art.
func (s *Scraper) MatchArt(ctx context.Context, match SSMatch) (SSMatchArt, error) {
	user, pass := s.creds()
	s.pace()
	medias, err := ssGameMedias(ctx, user, pass, match.ID)
	if err != nil {
		return SSMatchArt{}, err
	}
	var art SSMatchArt
	if url, format, ok := ssPickMedia(medias, "ss"); ok {
		s.pace()
		if data, err := ssFetch(ctx, url); err == nil {
			art.BG, art.BGExt = data, format
		}
	}
	if url, format, ok := ssPickMediaTypes(medias,
		"wheel", "wheel-hd", "wheel-carbon", "wheel-steel"); ok {
		s.pace()
		if data, err := ssFetch(ctx, url); err == nil {
			art.Wheel, art.WheelExt = data, format
		}
	}
	if art.BG == nil && art.Wheel == nil {
		return SSMatchArt{}, ErrNotFound
	}
	return art, nil
}

// ApplyMatch writes a match's art under the game's title — the on-disk naming contract the browser reads — and marks the game scraped.
func (s *Scraper) ApplyMatch(g GameEntry, art SSMatchArt) error {
	romsDir := s.romsDirFor(g)
	dir := SSMediaDir(romsDir, g.System)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("screenscraper: creating media dir: %w", err)
	}
	wrote := false
	if len(art.BG) > 0 {
		if err := writeArtCandidates(dir, artBgPaths(romsDir, g.System, g.Title),
			ssArtName(g.Title, art.BGExt), art.BG); err != nil {
			return err
		}
		wrote = true
	}
	if len(art.Wheel) > 0 {
		if err := writeArtCandidates(dir, artLogoPaths(romsDir, g.System, g.Title),
			ssArtName(g.Title+"_wheel", art.WheelExt), art.Wheel); err != nil {
			return err
		}
		wrote = true
	}
	if !wrote {
		return ErrNotFound
	}
	if s.onArt != nil {
		s.onArt(g.System, g.Title)
	}
	return librarySetScrapeStatus(romsDir, g.System, g.Title, ScrapeStatusScraped)
}

// writeArtCandidates saves one art file under its media name and removes the other extension candidates, so an old png cannot shadow a new jpg.
func writeArtCandidates(dir string, candidates []string, name string, data []byte) error {
	target := filepath.Join(dir, name)
	for _, c := range candidates {
		if c != target {
			_ = os.Remove(c)
		}
	}
	return writeFileAtomic(target, data, 0644)
}

// RemoveGameMedia deletes a game's scraped art from its card and empties the .info directory when nothing is left in it, and clears the persisted last-game focus when it pointed at the removed game. Called by the game removal flow and by library reconcile when the watcher finds a game's ROM gone.
func RemoveGameMedia(settings *platform.SettingsStore, romsDir, system, title string) {
	for _, p := range append(
		artBgPaths(romsDir, system, title),
		artLogoPaths(romsDir, system, title)...,
	) {
		_ = os.Remove(p)
	}
	mediaDir := SSMediaDir(romsDir, system)
	_ = os.Remove(mediaDir)
	_ = os.Remove(filepath.Dir(mediaDir)) // .info, when now empty
	if settings == nil {
		return
	}
	root := filepath.Dir(filepath.Clean(romsDir))
	_ = settings.Update(func(s *platform.Settings) {
		if g := s.LastGame; g != nil && g.Root == root && g.System == system && strings.EqualFold(g.Title, title) {
			s.LastGame = nil
		}
	})
}

// StubScraperEnv points the scraper's endpoints, developer credentials and
// pacing at a test server and returns a function restoring production values.
// Tests in other packages use it; production code never calls it.
func StubScraperEnv(baseURL, searchURL string) func() {
	oldBase, oldSearch := ssBaseURL, ssSearchURL
	oldID, oldPass := ssDevID, ssDevPassword
	oldMin, oldWait := ssMinInterval, ssOfflineWait
	ssBaseURL, ssSearchURL = baseURL, searchURL
	ssDevID, ssDevPassword = "dev", "devpass"
	ssMinInterval, ssOfflineWait = 0, 50*time.Millisecond
	return func() {
		ssBaseURL, ssSearchURL = oldBase, oldSearch
		ssDevID, ssDevPassword = oldID, oldPass
		ssMinInterval, ssOfflineWait = oldMin, oldWait
	}
}
