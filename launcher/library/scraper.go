package library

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

	"github.com/jheronimus/minime/launcher/logger"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/settings"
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
	ssBaseURL   = "https://www.screenscraper.fr/api2/jeuInfos.php"
	ssSearchURL = "https://www.screenscraper.fr/api2/jeuRecherche.php"
	ssSoftName  = "minime"
	// ssHTTP sets no client Timeout: every request is already bounded by the
	// caller's context (2 minutes for the background worker, 1 for the
	// interactive rescrape). A fixed cap here cut the jeuInfos JSON off on a
	// slow link before that context ran out, which reads as a dead scraper.
	ssHTTP        = &http.Client{}
	ssMinInterval = time.Second
	ssOfflineWait = 30 * time.Second

	// ssStall is how long a response may stay silent before its connection is
	// abandoned and resumed. A transfer that keeps delivering bytes is never
	// interrupted, however slow it is: only a connection that stops moving is
	// a stall. ssMaxBody caps one document so a resume loop cannot fill memory.
	ssStall   = 15 * time.Second
	ssMaxBody = int64(8 << 20)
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
	"nds":    15,  // Nintendo DS
	"ngp":    25,  // Neo Geo Pocket
	"pce":    31,  // PC Engine
	"pcecd":  114, // PC Engine CD
	"psx":    57,  // PlayStation
	"sfc":    4,   // Super Nintendo
	"sgfx":   105, // PC Engine SuperGrafx
	"sms":    2,   // Master System
	"ss":     22,  // Sega Saturn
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
	ErrStalled         = errors.New("screenscraper: transfer stalled")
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

// ssQuery sends one API GET against base with q encoded as its query string.
func ssQuery(ctx context.Context, base string, q url.Values) ([]byte, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("screenscraper: parsing %s: %w", base, err)
	}
	u.RawQuery = q.Encode()
	return ssGet(ctx, u.String())
}

// ssSearch queries ScreenScraper's game search by name. No system filter: a rescrape is correcting a bad match, and the right game may sit on another platform.
func ssSearch(ctx context.Context, user, pass, query string) ([]SSMatch, error) {
	q := ssAPIQuery(user, pass)
	q.Set("recherche", query)
	body, err := ssQuery(ctx, ssSearchURL, q)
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

// ssFetchMedias runs one jeuInfos query and decodes the game's media list.
// ScreenScraper answers some lookup misses as plain text.
func ssFetchMedias(ctx context.Context, q url.Values) ([]ssMedia, error) {
	body, err := ssQuery(ctx, ssBaseURL, q)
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
	body, status, err := ssTransfer(ctx, rawURL)
	if err != nil {
		return nil, err
	}

	switch status {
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
		return nil, fmt.Errorf("screenscraper: HTTP %d: %s", status, ssTrimBody(body))
	}
}

// ssTransfer fetches rawURL and reassembles its body across stalled
// connections. The path from this device to the ScreenScraper endpoints stops a
// download dead after roughly twenty kilobytes, so one GET never completes a
// jeuInfos document: asking for the remaining bytes with a Range header turns
// that ceiling into a handful of small requests instead of a truncated answer.
func ssTransfer(ctx context.Context, rawURL string) ([]byte, int, error) {
	var body []byte
	status := 0
	for {
		chunk, code, done, _, err := ssTransferOnce(ctx, rawURL, int64(len(body)))
		if err != nil {
			return nil, 0, err
		}
		if status == 0 {
			status = code
		}
		// A resumed request the server answered in full (it ignored Range)
		// restarts the document, so nothing already read can be kept: appending
		// it would silently graft a second copy onto the partial body.
		if len(body) > 0 && code != http.StatusPartialContent {
			return nil, 0, fmt.Errorf("%w after %d bytes", ErrStalled, len(body))
		}
		body = append(body, chunk...)
		// Error pages are small and never worth resuming; a finished body is
		// simply complete.
		if status != http.StatusOK || done {
			return body, status, nil
		}
		if len(chunk) == 0 {
			return nil, 0, fmt.Errorf("%w after %d bytes", ErrStalled, len(body))
		}
	}
}

// ssTransferOnce performs one GET, asking for the bytes from offset onward when
// offset is positive. It reports the bytes read before the connection went
// quiet, the status, whether the body reached its end, and the full length the
// response declares (-1 when it does not say).
func ssTransferOnce(ctx context.Context, rawURL string, offset int64) (chunk []byte, status int, done bool, total int64, err error) {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, false, 0, fmt.Errorf("screenscraper: building request: %w", err)
	}
	if offset > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
	}
	resp, err := ssHTTP.Do(req)
	if err != nil {
		return nil, 0, false, 0, fmt.Errorf("screenscraper: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// A silent connection is only recognisable as dead once it stays silent:
	// give up after ssStall without a single byte, and push that deadline out
	// on every byte that arrives.
	timer := time.AfterFunc(ssStall, cancel)
	defer timer.Stop()
	chunk, readErr := io.ReadAll(io.LimitReader(&ssStallReader{r: resp.Body, timer: timer}, ssMaxBody))
	// Only the caller can end this request for good: a deadline of its own, or
	// shutdown. Everything else is the link going quiet, and the bytes that did
	// arrive are worth keeping so the caller can ask for the rest.
	if readErr != nil && ctx.Err() != nil {
		return nil, 0, false, 0, ctx.Err()
	}
	// Deflate and friends decode to EOF on a truncated stream, so only the
	// declared length says whether the document is complete, and a clean read is
	// the only thing that can complete it. A response declaring no length is
	// readable to EOF alone, which this read has reached.
	total = ssContentTotal(resp)
	done = readErr == nil && (total < 0 || int64(len(chunk))+offsetFor(resp) >= total)
	return chunk, resp.StatusCode, done, total, nil
}

// offsetFor reports where the returned body starts within the document: a
// partial response states it in Content-Range, and a full one starts at zero.
func offsetFor(resp *http.Response) int64 {
	if resp.StatusCode != http.StatusPartialContent {
		return 0
	}
	rng := resp.Header.Get("Content-Range")
	_, after, ok := strings.Cut(rng, "bytes ")
	if !ok {
		return 0
	}
	first, _, ok := strings.Cut(after, "-")
	if !ok {
		return 0
	}
	n, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// ssStallReader extends a request's stall deadline by ssStall on every read that
// delivers bytes. Its timer cancels the request, which surfaces as a read
// error, so a transfer that is slow but alive is never interrupted.
type ssStallReader struct {
	r     io.Reader
	timer *time.Timer
}

func (s *ssStallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.timer.Reset(ssStall)
	}
	return n, err
}

// ssContentTotal reports the full body length a response declares, or -1 when
// it does not declare one.
func ssContentTotal(resp *http.Response) int64 {
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		_, after, ok := strings.Cut(cr, "/")
		if !ok {
			return -1
		}
		n, err := strconv.ParseInt(after, 10, 64)
		if err != nil {
			return -1
		}
		return n
	}
	return resp.ContentLength
}

// ssTrimBody shortens a plain-text error body for display.
func ssTrimBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// ssPickMediaTypes returns the URL and format of the highest-priority media of
// the requested types, preferring regions wor → us → eu → jp over any region.
// Synonyms cover ScreenScraper's wheel-hd, wheel-carbon and wheel-steel art.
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

// ssFetch downloads a URL and returns its body, resuming it the same way the
// API documents are resumed.
func ssFetch(ctx context.Context, rawURL string) ([]byte, error) {
	body, status, err := ssTransfer(ctx, rawURL)
	if err != nil {
		return nil, fmt.Errorf("downloading media: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("downloading media: HTTP %d", status)
	}
	return body, nil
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
	settings *settings.SettingsStore
	wifi     platform.WiFiBackend
	romsDir  string
	onArt    func(system, title string)
	onStatus func(msg string)
	monitor  *logger.Monitor // nil or disabled leaves the "scrape" tag inert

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
	entry    Game
	attempts int
}

// NewScraper constructs the scraper and starts its worker goroutine.
func NewScraper(store *settings.SettingsStore, wifi platform.WiFiBackend, romsDir string, onArt func(system, title string), onStatus func(msg string), monitor *logger.Monitor) *Scraper {
	s := &Scraper{
		settings: store,
		wifi:     wifi,
		romsDir:  romsDir,
		onArt:    onArt,
		onStatus: onStatus,
		monitor:  monitor,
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
func (s *Scraper) Enqueue(games []Game) {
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
		kick(s.queued)
	}
}

// Nudge re-kicks the worker, e.g. right after credentials were configured.
func (s *Scraper) Nudge() {
	kick(s.queued)
}

// ssJobKey identifies a game within the queue. The card is part of the key: the same title can exist on both cards.
func ssJobKey(g Game) string {
	return g.Root + "\x00" + g.System + "\x00" + g.Title
}

// romsDirFor resolves the ROM root a game belongs to. Art is always written next to the ROMs it belongs to, on that game's card.
func (s *Scraper) romsDirFor(g Game) string {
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
		if !s.Available() {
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

// ScraperSupported reports whether the build carries ScreenScraper developer
// credentials. Without them scraping cannot run whatever the user enters.
func ScraperSupported() bool {
	return ssDevID != "" && ssDevPassword != ""
}

// Available reports whether scraping can run at all: the build must carry developer credentials and the user must have configured an account.
func (s *Scraper) Available() bool {
	if !ScraperSupported() {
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
func (s *Scraper) needsArt(g Game) bool {
	romsDir := s.romsDirFor(g)
	status := LibraryRecord(romsDir, g.System, g.Title).ScrapeStatus
	if status == ScrapeStatusPending &&
		slices.ContainsFunc(artPaths(romsDir, g.System, g.Title), settings.FileExists) &&
		slices.ContainsFunc(artLogoPaths(romsDir, g.System, g.Title), settings.FileExists) {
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
func (s *Scraper) scrapeOne(g Game) error {
	if len(g.Versions) == 0 {
		return nil
	}
	defer s.monitor.Hold("scrape")()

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

	ssURL, ssFormat, hasSS := ssPickMediaTypes(medias, "ss")
	wheelURL, wheelFormat, hasWheel := ssPickMediaTypes(medias,
		"wheel", "wheel-hd", "wheel-carbon", "wheel-steel")
	if !hasSS && !hasWheel {
		return ErrNotFound
	}

	fetch := func(u string) []byte {
		s.pace()
		data, err := ssFetch(ctx, u)
		if err != nil {
			return nil
		}
		return data
	}
	var bg, wheel []byte
	var bgExt, wheelExt string
	failed := false
	if hasSS {
		bg, bgExt = fetch(ssURL), ssFormat
		failed = failed || bg == nil
	}
	if hasWheel {
		wheel, wheelExt = fetch(wheelURL), wheelFormat
		failed = failed || wheel == nil
	}
	saved, err := writeGameArt(s.romsDirFor(g), g.System, g.Title, bg, wheel, bgExt, wheelExt)
	if err != nil {
		return err
	}
	if saved && s.onArt != nil {
		s.onArt(g.System, g.Title)
	}
	if failed {
		return fmt.Errorf("screenscraper: downloading art for %s failed", g.Title)
	}

	// The API answered. Remember it even when it had no wheel, so a game
	// without one is not looked up again on every rescan.
	if err := librarySetScrapeStatus(s.romsDirFor(g), g.System, g.Title, ScrapeStatusScraped); err != nil {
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
func (s *Scraper) markMissing(g Game) error {
	romsDir := s.romsDirFor(g)
	if err := librarySetScrapeStatus(romsDir, g.System, g.Title, ScrapeStatusUnmatched); err != nil {
		return err
	}
	if s.onArt != nil {
		s.onArt(g.System, g.Title)
	}
	return nil
}

// report surfaces a rare scraping event in the browser status bar.
func (s *Scraper) report(msg string) {
	if s.onStatus != nil {
		s.onStatus(msg)
	}
}

// --- Interactive rescrape flow ---

// SearchGames runs one name search against ScreenScraper.
func (s *Scraper) SearchGames(ctx context.Context, query string) ([]SSMatch, error) {
	defer s.monitor.Hold("scrape")()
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
	q := ssAPIQuery(user, pass)
	q.Set("jeuid", match.ID)
	medias, err := ssFetchMedias(ctx, q)
	if err != nil {
		return SSMatchArt{}, err
	}
	fetch := func(types ...string) (data []byte, format string) {
		url, format, ok := ssPickMediaTypes(medias, types...)
		if !ok {
			return nil, ""
		}
		s.pace()
		data, _ = ssFetch(ctx, url)
		return data, format
	}
	var art SSMatchArt
	art.BG, art.BGExt = fetch("ss")
	art.Wheel, art.WheelExt = fetch("wheel", "wheel-hd", "wheel-carbon", "wheel-steel")
	if art.BG == nil && art.Wheel == nil {
		return SSMatchArt{}, ErrNotFound
	}
	return art, nil
}

// ApplyMatch writes a match's art under the game's title — the on-disk naming contract the browser reads — and marks the game scraped.
func (s *Scraper) ApplyMatch(g Game, art SSMatchArt) error {
	romsDir := s.romsDirFor(g)
	wrote, err := writeGameArt(romsDir, g.System, g.Title, art.BG, art.Wheel, art.BGExt, art.WheelExt)
	if err != nil {
		return err
	}
	if !wrote {
		return ErrNotFound
	}
	if s.onArt != nil {
		s.onArt(g.System, g.Title)
	}
	return librarySetScrapeStatus(romsDir, g.System, g.Title, ScrapeStatusScraped)
}

// writeGameArt writes a game's screenshot and wheel under its media directory
// and cleans stale extension candidates, so an old png cannot shadow new jpg
// art. It reports whether anything was written.
func writeGameArt(romsDir, system, title string, bg, wheel []byte, bgExt, wheelExt string) (bool, error) {
	dir := SSMediaDir(romsDir, system)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return false, fmt.Errorf("screenscraper: creating media dir: %w", err)
	}
	wrote := false
	for _, art := range []struct {
		data      []byte
		stem, ext string
	}{{bg, title, bgExt}, {wheel, title + "_wheel", wheelExt}} {
		if len(art.data) == 0 {
			continue
		}
		if err := writeArtCandidates(dir, artPaths(romsDir, system, art.stem), ssArtName(art.stem, art.ext), art.data); err != nil {
			return false, err
		}
		wrote = true
	}
	return wrote, nil
}

// writeArtCandidates saves one art file under its media name and removes the other extension candidates, so an old png cannot shadow a new jpg.
func writeArtCandidates(dir string, candidates []string, name string, data []byte) error {
	target := filepath.Join(dir, name)
	for _, c := range candidates {
		if c != target {
			_ = os.Remove(c)
		}
	}
	return settings.WriteFileAtomic(target, data, 0644)
}

// RemoveGameMedia deletes a game's scraped art from its card and empties the .info directory when nothing is left in it, and clears the persisted last-game focus when it pointed at the removed game. Called by the game removal flow and by library reconcile when the watcher finds a game's ROM gone.
func RemoveGameMedia(store *settings.SettingsStore, romsDir, system, title string) {
	for _, p := range append(
		artPaths(romsDir, system, title),
		artLogoPaths(romsDir, system, title)...,
	) {
		_ = os.Remove(p)
	}
	mediaDir := SSMediaDir(romsDir, system)
	_ = os.Remove(mediaDir)
	_ = os.Remove(filepath.Dir(mediaDir)) // .info, when now empty
	if store == nil {
		return
	}
	root := filepath.Dir(filepath.Clean(romsDir))
	_ = store.Update(func(s *settings.Settings) {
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
	oldStall := ssStall
	ssBaseURL, ssSearchURL = baseURL, searchURL
	ssDevID, ssDevPassword = "dev", "devpass"
	ssMinInterval, ssOfflineWait = 0, 50*time.Millisecond
	// A stub that goes quiet must not make the test wait the production stall.
	ssStall = 100 * time.Millisecond
	return func() {
		ssBaseURL, ssSearchURL = oldBase, oldSearch
		ssDevID, ssDevPassword = oldID, oldPass
		ssMinInterval, ssOfflineWait = oldMin, oldWait
		ssStall = oldStall
	}
}

// kick delivers a wake token without blocking.
func kick(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
