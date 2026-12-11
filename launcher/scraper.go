package main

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
)

// ScreenScraper API credentials. Every API v2 call identifies the frontend
// with a developer account (registered by presenting the software on the
// WebAPI forum) plus the per-user account entered in the Online accounts menu.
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

// ssLocalized is one region-tagged value of a game record: a title from noms
// or a release date from dates.
type ssLocalized struct {
	Region string `json:"region"`
	Text   string `json:"text"`
}

// ssGame is one ScreenScraper game record. jeuInfos returns the full record;
// jeuRecherche returns the same shape without the ROM block.
type ssGame struct {
	ID      string            `json:"id"`
	Nom     string            `json:"nom"`
	Noms    []ssLocalized     `json:"noms"`
	Dates   []ssLocalized     `json:"dates"`
	Regions map[string]string `json:"regions"`
	System  struct {
		Name string `json:"text"`
	} `json:"systeme"`
	Medias []ssMedia `json:"medias"`
}

// searchName is the title used to look for other releases of the same game:
// ScreenScraper's internal name, which is how the database groups the game
// and what regional entries for it share. Regional titles are the fallback.
func (g ssGame) searchName() string {
	if name := strings.TrimSpace(g.Nom); name != "" {
		return name
	}
	for _, region := range []string{"us", "wor", "eu", "jp"} {
		for _, n := range g.Noms {
			if n.Region == region && strings.TrimSpace(n.Text) != "" {
				return strings.TrimSpace(n.Text)
			}
		}
	}
	for _, n := range g.Noms {
		if strings.TrimSpace(n.Text) != "" {
			return strings.TrimSpace(n.Text)
		}
	}
	return ""
}

type ssGameResp struct {
	Response struct {
		Game ssGame `json:"jeu"`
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
func ssLookup(ctx context.Context, user, pass, system string, h ssROMHash, byHash bool) (ssGame, error) {
	sysID, ok := systemScreenscraperIDs[system]
	if !ok {
		return ssGame{}, fmt.Errorf("screenscraper: no system id for %q", system)
	}

	u, err := url.Parse(ssBaseURL)
	if err != nil {
		return ssGame{}, fmt.Errorf("screenscraper: parsing base url: %w", err)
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
	u.RawQuery = q.Encode()

	body, err := ssGet(ctx, u.String())
	if err != nil {
		return ssGame{}, err
	}

	var parsed ssGameResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		// ScreenScraper answers some lookup misses as plain text.
		if strings.Contains(string(body), "non trouv") {
			return ssGame{}, ErrNotFound
		}
		return ssGame{}, fmt.Errorf("screenscraper: parsing response: %w", err)
	}
	return parsed.Response.Game, nil
}

// ssMatch is one game found by a ScreenScraper name search: a rescrape
// candidate the game options menu can preview and apply.
type ssMatch struct {
	ID     string
	Name   string
	System string
	Region string
	Noms   []ssLocalized
	Dates  []ssLocalized
}

// sameName reports whether the hit is the searched title, either under its
// internal name or any regional title. A game is often renamed abroad (Life
// Force - Salamander on NES keeps "Salamander" as its Japanese name), so an
// exact match on a regional title is the reliable link between releases.
func (m ssMatch) sameName(title string) bool {
	if strings.EqualFold(strings.TrimSpace(m.Name), title) {
		return true
	}
	for _, n := range m.Noms {
		if strings.EqualFold(strings.TrimSpace(n.Text), title) {
			return true
		}
	}
	return false
}

// westernRelease reports whether the hit shipped in the USA or Europe. Release
// dates are the real signal; when the search response carries none, a regional
// title stands in for a release.
func (m ssMatch) westernRelease() bool {
	for _, d := range m.Dates {
		if d.Region == "us" || d.Region == "eu" {
			return true
		}
	}
	if len(m.Dates) > 0 {
		return false
	}
	for _, n := range m.Noms {
		if n.Region == "us" || n.Region == "eu" {
			return true
		}
	}
	return false
}

// Value renders the match's platform and region for the result list.
func (m ssMatch) Value() string {
	value := strings.TrimSpace(m.System + " " + m.Region)
	if value != "" {
		return value
	}
	return "Unknown platform"
}

// ssSearch queries ScreenScraper's game search by name. No system filter: a rescrape is correcting a bad match, and the right game may sit on another platform.
func ssSearch(ctx context.Context, user, pass, query string) ([]ssMatch, error) {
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
			Games []ssGame `json:"jeux"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		// A search without results can arrive as plain text.
		if strings.Contains(string(body), "non trouv") {
			return nil, nil
		}
		return nil, fmt.Errorf("screenscraper: parsing search response: %w", err)
	}
	matches := make([]ssMatch, 0, len(parsed.Response.Games))
	for _, g := range parsed.Response.Games {
		// A miss comes back as a list holding one empty object.
		if g.ID == "" && g.Nom == "" {
			continue
		}
		regions := make([]string, 0, len(g.Regions))
		for _, name := range g.Regions {
			if name != "" {
				regions = append(regions, name)
			}
		}
		slices.Sort(regions)
		matches = append(matches, ssMatch{
			ID:     g.ID,
			Name:   g.Nom,
			System: g.System.Name,
			Region: strings.Join(regions, ", "),
			Noms:   g.Noms,
			Dates:  g.Dates,
		})
	}
	return matches, nil
}

// ssGameMedias fetches the media list of one ScreenScraper game by its id.
func ssGameMedias(ctx context.Context, user, pass, id string) ([]ssMedia, error) {
	u, err := url.Parse(ssBaseURL)
	if err != nil {
		return nil, fmt.Errorf("screenscraper: parsing base url: %w", err)
	}
	q := ssAPIQuery(user, pass)
	q.Set("jeuid", id)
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

// ssWheelTypes are the wheel media type synonyms, best first: ScreenScraper
// files HD and alternate wheel art under separate type names.
var ssWheelTypes = []string{"wheel", "wheel-hd", "wheel-carbon", "wheel-steel"}

// ssWesternRegions is the artwork region order of an overseas release: US art
// is preferred over EU.
var ssWesternRegions = []string{"us", "eu"}

// ssPickMedia returns the URL and format of the highest-priority media of the requested type, preferring regions wor → us → eu → jp over any region.
func ssPickMedia(medias []ssMedia, mediaType string) (url, format string, ok bool) {
	return ssPickMediaTypes(medias, mediaType)
}

// ssPickMediaTypes is ssPickMedia with synonyms: ScreenScraper files HD and alternate wheel art under wheel-hd, wheel-carbon and wheel-steel, so only asking for "wheel" silently misses games that carry just one of those.
func ssPickMediaTypes(medias []ssMedia, mediaTypes ...string) (url, format string, ok bool) {
	m, ok := ssPickMediaEntry(medias, ssRegions, true, mediaTypes...)
	if !ok {
		return "", "", false
	}
	return m.URL, m.Format, true
}

// ssPickMediaEntry returns the entry ssPickMediaTypes would pick, so a caller
// can inspect its region. Regions are tried in order; fallbackAny also accepts
// a media with an unlisted region.
func ssPickMediaEntry(medias []ssMedia, regions []string, fallbackAny bool, mediaTypes ...string) (ssMedia, bool) {
	for _, region := range regions {
		for _, mediaType := range mediaTypes {
			for _, m := range medias {
				if m.Parent == "jeu" && m.Type == mediaType && m.Region == region && m.URL != "" {
					return m, true
				}
			}
		}
	}
	if !fallbackAny {
		return ssMedia{}, false
	}
	for _, mediaType := range mediaTypes {
		for _, m := range medias {
			if m.Parent == "jeu" && m.Type == mediaType && m.URL != "" {
				return m, true
			}
		}
	}
	return ssMedia{}, false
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

// ssMediaDir is where scraped art lives for a system. The dot-prefixed .info directory is ignored by the ROM scanner and file watcher.
func ssMediaDir(romsDir, system string) string {
	return filepath.Join(romsDir, system, ".info", "media")
}

// artBgPaths lists the screenshot candidates for a game: the dimmed background layer of the game card. This function owns the on-disk art naming contract for the whole package: the scraper writes to these paths and the browser reads from them, so neither side may guess a layout the other doesn't know.
func artBgPaths(romsDir, system, title string) []string {
	dir := ssMediaDir(romsDir, system)
	return []string{
		filepath.Join(dir, title+".png"),
		filepath.Join(dir, title+".jpg"),
		filepath.Join(dir, title+".jpeg"),
	}
}

// artLogoPaths lists the wheel-logo candidates drawn over the screenshot.
func artLogoPaths(romsDir, system, title string) []string {
	dir := ssMediaDir(romsDir, system)
	return []string{
		filepath.Join(dir, title+"_wheel.png"),
		filepath.Join(dir, title+"_wheel.jpg"),
		filepath.Join(dir, title+"_wheel.jpeg"),
	}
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
	status := libraryRecord(romsDir, g.System, g.Title).ScrapeStatus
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
	ssg, err := ssLookup(ctx, user, pass, g.System, rom, true)
	// A miss can arrive as 404, plain text, a rejected request, or a 200 with
	// an empty jeu. Treat them the same: retry by exact filename and size,
	// which rescues repacked archives and trimmed/headered dumps the hashes
	// don't know.
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrBadRequest) || (err == nil && len(ssg.Medias) == 0) {
		s.pace()
		ssg, err = ssLookup(ctx, user, pass, g.System, rom, false)
		// If the API rejects a name-only query too, persist it as unmatched
		// instead of retrying a request it will never accept.
		if errors.Is(err, ErrBadRequest) {
			return ErrNotFound
		}
	}
	if err != nil {
		return err
	}
	medias := ssg.Medias

	ssURL, ssFormat, hasSS := ssPickMedia(medias, "ss")
	wheel, hasWheel := ssPickMediaEntry(medias, ssRegions, true, ssWheelTypes...)
	if !hasSS && !hasWheel {
		return ErrNotFound
	}

	// A Japanese-only wheel is often unreadable as a card label. Borrow the
	// wheel of the same game's USA/EU release instead, leaving the Japanese
	// screenshot untouched. When no overseas release carries a wheel, the
	// Japanese one is kept.
	if hasWheel && wheel.Region == "jp" {
		if western, ok := s.westernWheel(ctx, user, pass, ssg); ok {
			wheel = western
		}
	}

	dir := ssMediaDir(s.romsDirFor(g), g.System)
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
		if err := ssDownload(ctx, wheel.URL, filepath.Join(dir, ssArtName(g.Title+"_wheel", wheel.Format))); err == nil {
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

// westernWheel searches ScreenScraper for another release of the same game
// that shipped in the USA or Europe and returns its wheel, preferring US art
// over EU. Hits are scanned in the API's relevance order and the first
// qualifying release that carries a wheel wins. Only the wheel is borrowed:
// the screenshot stays the original Japanese game's. The lookup is
// best-effort — any failure leaves the Japanese wheel in place.
func (s *Scraper) westernWheel(ctx context.Context, user, pass string, game ssGame) (ssMedia, bool) {
	name := game.searchName()
	if name == "" {
		return ssMedia{}, false
	}
	s.pace()
	matches, err := ssSearch(ctx, user, pass, name)
	if err != nil {
		return ssMedia{}, false
	}

	// Bound the extra requests one Japanese game can cost against the quota.
	const maxLookups = 3
	lookups := 0
	for _, m := range matches {
		if m.ID == game.ID || !m.sameName(name) || !m.westernRelease() {
			continue
		}
		if lookups == maxLookups {
			break
		}
		lookups++
		s.pace()
		medias, err := ssGameMedias(ctx, user, pass, m.ID)
		if err != nil {
			continue
		}
		if wheel, ok := ssPickMediaEntry(medias, ssWesternRegions, false, ssWheelTypes...); ok {
			return wheel, true
		}
	}
	return ssMedia{}, false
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
func (s *Scraper) SearchGames(ctx context.Context, query string) ([]ssMatch, error) {
	user, pass := s.creds()
	s.pace()
	return ssSearch(ctx, user, pass, query)
}

// ssMatchArt holds the artwork of a rescrape match, fetched into memory so
// the game options menu can preview it before applying.
type ssMatchArt struct {
	BG       []byte
	Wheel    []byte
	BGExt    string
	WheelExt string
}

// MatchArt fetches a match's screenshot and wheel art.
func (s *Scraper) MatchArt(ctx context.Context, match ssMatch) (ssMatchArt, error) {
	user, pass := s.creds()
	s.pace()
	medias, err := ssGameMedias(ctx, user, pass, match.ID)
	if err != nil {
		return ssMatchArt{}, err
	}
	var art ssMatchArt
	if url, format, ok := ssPickMedia(medias, "ss"); ok {
		s.pace()
		if data, err := ssFetch(ctx, url); err == nil {
			art.BG, art.BGExt = data, format
		}
	}
	if url, format, ok := ssPickMediaTypes(medias, ssWheelTypes...); ok {
		s.pace()
		if data, err := ssFetch(ctx, url); err == nil {
			art.Wheel, art.WheelExt = data, format
		}
	}
	if art.BG == nil && art.Wheel == nil {
		return ssMatchArt{}, ErrNotFound
	}
	return art, nil
}

// ApplyMatch writes a match's art under the game's title — the on-disk naming contract the browser reads — and marks the game scraped.
func (s *Scraper) ApplyMatch(g GameEntry, art ssMatchArt) error {
	romsDir := s.romsDirFor(g)
	dir := ssMediaDir(romsDir, g.System)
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

// removeGameMedia deletes a game's scraped art from its card and empties the .info directory when nothing is left in it. Called by the game removal flow and by library reconcile when the watcher finds a game's ROM gone.
func removeGameMedia(romsDir, system, title string) {
	for _, p := range append(
		artBgPaths(romsDir, system, title),
		artLogoPaths(romsDir, system, title)...,
	) {
		_ = os.Remove(p)
	}
	mediaDir := ssMediaDir(romsDir, system)
	_ = os.Remove(mediaDir)
	_ = os.Remove(filepath.Dir(mediaDir)) // .info, when now empty
}
