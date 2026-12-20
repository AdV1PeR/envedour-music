package downloader

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// YouTubeDownloader downloads the best available audio stream from YouTube via
// yt-dlp and transcodes it to MP3 320 kbps. It is the availability fallback for
// tracks the Soulseek network cannot provide losslessly.
type YouTubeDownloader struct {
	binPath string
	timeout time.Duration
}

func NewYouTubeDownloaderFromEnv() *YouTubeDownloader {
	bin := strings.TrimSpace(os.Getenv("YTDLP_BIN"))
	if bin == "" {
		bin = "yt-dlp"
	}
	return &YouTubeDownloader{
		binPath: bin,
		timeout: envDuration("YTDLP_TIMEOUT", 2*time.Minute),
	}
}

// Download searches YouTube for "artist - title" and writes MP3 320 kbps to
// outputPath. The search runs in two phases: a flat listing (no extraction)
// narrows the candidates by duration and title, then only the winner is
// extracted — YouTube solves a JS challenge for every extraction, which costs
// 30-60 seconds each on small ARM boards.
// youtubeCookiesPath returns the configured cookie jar path, or "" when the
// operator has not supplied one.
func youtubeCookiesPath() string {
	return strings.TrimSpace(os.Getenv("YOUTUBE_COOKIES"))
}

// authErrorMarkers identify yt-dlp failures that a signed-in cookie jar can
// actually fix. Everything else (network, format) must not trigger a retry.
var authErrorMarkers = []string{
	"403",
	"sign in",
	"login required",
	"log in for access",
	"confirm your age",
	"age-restricted",
	"private video",
	"members-only",
	"not comfortable for some audiences",
	"cookies",
}

func needsCookies(errText string) bool {
	low := strings.ToLower(errText)
	for _, marker := range authErrorMarkers {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

// baseExtractArgs is the common yt-dlp invocation for audio extraction,
// shared by the search and direct-URL paths so they cannot drift apart.
//
// The default player client list is used, not a pinned one: forcing
// player_client=android made yt-dlp answer "Requested format is not
// available" for videos whose bestaudio the default clients serve fine
// (verified on the Pi with oW0VovnyjPY, BMQX-QyOY6c, o9YyEeHSC4U). The
// default clients solve the n-challenge via deno, which is installed there.
//
// Cookies are opt-in per attempt: a stale cookie jar makes YouTube answer
// 403 on the media URL while the same video downloads fine anonymously, so
// the default invocation stays cookie-free and caller retries with cookies
// only when the failure looks like a sign-in wall (see runAllowCookies).
func (y *YouTubeDownloader) baseExtractArgs(useCookies bool) []string {
	args := []string{
		"--no-playlist",
		"--no-warnings",
		"--no-cache-dir",
		"--no-cookies-from-browser",
		"-f", "bestaudio/best",
		"-x", "--audio-format", "mp3", "--audio-quality", "320K",
		"--embed-metadata",
		"--socket-timeout", "15", "--retries", "3",
	}
	if useCookies {
		args = append(args, "--cookies", youtubeCookiesPath())
	}
	if ffmpeg := strings.TrimSpace(os.Getenv("FFMPEG_BIN")); ffmpeg != "" {
		args = append(args, "--ffmpeg-location", filepath.Dir(ffmpeg))
	}
	return args
}

func (y *YouTubeDownloader) Download(ctx context.Context, artist, title string, durationSec int, outputPath string) error {
	if _, err := os.Stat(y.binPath); err != nil {
		if _, lookErr := exec.LookPath(y.binPath); lookErr != nil {
			return fmt.Errorf("yt-dlp binary %q not found: %w", y.binPath, lookErr)
		}
	}

	query := strings.TrimSpace(strings.Join(nonEmptyStrings(artist, title), " - "))
	if query == "" {
		return fmt.Errorf("empty artist and title")
	}

	candidates, err := y.SearchAllPlatforms(ctx, query, 6)
	if err != nil {
		return err
	}
	ranked := rankYouTubeCandidates(candidates, artist, title, durationSec)
	if len(ranked) == 0 {
		return fmt.Errorf("no suitable YouTube results for %q among %d candidates", query, len(candidates))
	}

	// The chain passes outputPath already ending in .mp3; yt-dlp appends the
	// real extension itself, so the template must not double it.
	template := strings.TrimSuffix(outputPath, ".mp3") + ".%(ext)s"

	// Extractions occasionally fail outright (premieres slipped through, a
	// hanging JS challenge); fall back to the next best candidate.
	var lastErr error
	for attempt, cand := range ranked {
		if attempt >= 2 {
			break
		}
		log.Printf("youtube: extracting candidate %d/%d: %s", attempt+1, len(ranked), cand.Title)
		link := cand.URL
		if link == "" {
			link = "https://www.youtube.com/watch?v=" + cand.ID
		}
		attemptLink, attemptTemplate := link, template
		release, slotErr := acquireYTExtractSlot(ctx)
		if slotErr != nil {
			return slotErr
		}
		err := y.runAllowCookies(ctx, func(useCookies bool) []string {
			return append(append([]string{}, y.baseExtractArgs(useCookies)...),
				"--no-progress", "-o", attemptTemplate, attemptLink)
		})
		release()
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return err
			}
			continue
		}
		if err := ensureMP3(outputPath); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	return lastErr
}

// YTCandidate is a search result before extraction. DurationSec is 0 when the
// search listing did not include it. Platform is "youtube" or "soundcloud".
type YTCandidate struct {
	ID          string
	Title       string
	DurationSec int
	LiveStatus  string
	Platform    string
	URL         string
}

// liveStatuses that must never be picked for a track download.
var ytSkipLiveStatuses = map[string]bool{
	"is_upcoming": true, // premieres: the video does not exist yet
	"is_live":     true,
	"post_live":   true,
}

// searchPlatforms are the sources searchable through yt-dlp flat queries.
// The prefix must match yt-dlp's search-info-extractor keys (ytsearch,
// scsearch); ytmsearch was removed upstream.
var searchPlatforms = []struct {
	name   string
	prefix string
}{
	{"youtube", "ytsearch"},
	{"soundcloud", "scsearch"},
}

func PlatformTag(platform string) string {
	switch platform {
	case "youtube":
		return "YT"
	case "soundcloud":
		return "SC"
	}
	tag := strings.ToUpper(platform)
	if len(tag) > 3 {
		tag = tag[:3]
	}
	return tag
}

// flatSearchCache makes repeated identical queries (chain failure -> picker,
// user retries) instant instead of re-running yt-dlp.
var (
	flatSearchCache   = make(map[string]flatSearchCacheEntry)
	flatSearchCacheMu sync.Mutex
)

const flatSearchCacheTTL = 10 * time.Minute

type flatSearchCacheEntry struct {
	candidates []YTCandidate
	expires    time.Time
}

// SearchAllPlatforms runs the flat search on every supported platform
// concurrently and merges the results. A platform that fails is skipped; an
// error is returned only when nothing came back at all. Identical queries
// within the cache TTL are served without invoking yt-dlp.
func (y *YouTubeDownloader) SearchAllPlatforms(ctx context.Context, query string, perPlatform int) ([]YTCandidate, error) {
	cacheKey := fmt.Sprintf("%s|%d", strings.ToLower(strings.TrimSpace(query)), perPlatform)
	flatSearchCacheMu.Lock()
	if entry, ok := flatSearchCache[cacheKey]; ok && time.Now().Before(entry.expires) {
		flatSearchCacheMu.Unlock()
		return entry.candidates, nil
	}
	// Bound the cache: drop expired entries, then evict arbitrarily at 128.
	for key, entry := range flatSearchCache {
		if time.Now().After(entry.expires) {
			delete(flatSearchCache, key)
		}
	}
	if len(flatSearchCache) >= 128 {
		for key := range flatSearchCache {
			delete(flatSearchCache, key)
			break
		}
	}
	flatSearchCacheMu.Unlock()

	candidates, err := y.searchAllPlatformsUncached(ctx, query, perPlatform)
	if err != nil {
		return nil, err
	}
	flatSearchCacheMu.Lock()
	flatSearchCache[cacheKey] = flatSearchCacheEntry{candidates: candidates, expires: time.Now().Add(flatSearchCacheTTL)}
	flatSearchCacheMu.Unlock()
	return candidates, nil
}

func (y *YouTubeDownloader) searchAllPlatformsUncached(ctx context.Context, query string, perPlatform int) ([]YTCandidate, error) {
	type result struct {
		candidates []YTCandidate
		err        error
	}
	results := make(chan result, len(searchPlatforms))
	for _, platform := range searchPlatforms {
		go func(name, prefix string) {
			cands, err := y.searchPlatform(ctx, name, prefix, query, perPlatform)
			results <- result{candidates: cands, err: err}
		}(platform.name, platform.prefix)
	}

	var merged []YTCandidate
	var firstErr error
	for range searchPlatforms {
		r := <-results
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		merged = append(merged, r.candidates...)
	}
	if len(merged) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, fmt.Errorf("no results for %q on any platform", query)
	}
	return merged, nil
}

// searchPlatform lists search results from one platform without extracting
// them. The print order puts the title last so pipes inside titles survive.
func (y *YouTubeDownloader) searchPlatform(ctx context.Context, name, prefix, query string, count int) ([]YTCandidate, error) {
	args := []string{
		"--no-playlist",
		"--no-warnings",
		"--quiet",
		"--flat-playlist",
		"--socket-timeout", "15", "--retries", "2",
		"--print", "%(id)s|%(duration)s|%(live_status)s|%(url)s|%(title)s",
		"--default-search", fmt.Sprintf("%s%d", prefix, count),
		// A user-controlled query starting with "-" would otherwise be parsed
		// as yt-dlp options (argument injection).
		"--",
		query,
	}
	out, err := y.runOutput(ctx, args)
	if err != nil {
		return nil, err
	}

	var candidates []YTCandidate
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if candidate, ok := parseFlatSearchLine(line, name); ok {
			candidates = append(candidates, candidate)
		}
	}
	return candidates, nil
}

// parseFlatSearchLine parses one flat-search line in the print order
// id|duration|live_status|url|title (title last: it may contain pipes).
func parseFlatSearchLine(line, platform string) (YTCandidate, bool) {
	parts := strings.SplitN(strings.TrimSpace(line), "|", 5)
	if len(parts) < 4 || parts[0] == "" || parts[0] == "NA" {
		return YTCandidate{}, false
	}
	liveStatus := strings.TrimSpace(parts[2])
	if ytSkipLiveStatuses[liveStatus] {
		return YTCandidate{}, false
	}
	candidate := YTCandidate{
		ID:         parts[0],
		Title:      strings.TrimSpace(parts[4]),
		LiveStatus: liveStatus,
		Platform:   platform,
		URL:        strings.TrimSpace(parts[3]),
	}
	if seconds, parseErr := jsonNumberToInt64(json.RawMessage(strings.TrimSpace(parts[1]))); parseErr == nil {
		candidate.DurationSec = int(seconds)
	}
	if candidate.Title == "" {
		candidate.Title = candidate.ID
	}
	return candidate, true
}

// ytJunkWords mark uploads whose audio is not the plain studio track. They
// only reject a candidate when the requested artist/title does not contain
// the word itself ("Original Mix" must stay searchable).
var ytJunkWords = []string{
	"reaction", "реакция", "lyrics", "текст", "разбор", "cover", "кавер",
	"karaoke", "tutorial", "instrumental", "slowed", "reverb", "sped",
	"nightcore", "8d", "remix", "mix", "live", "accordion", "piano",
}

// rankYouTubeCandidates orders the search results by how well they match the
// requested track: duration agreement (±10 s against Spotify metadata, or at
// least a minute when unknown), title-token overlap, official-audio bonus and
// junk-video rejection. Russian word-form suffixes are tolerated via prefix
// matching so «гиас» matches «Гиаса».
func rankYouTubeCandidates(candidates []YTCandidate, artist, title string, durationSec int) []YTCandidate {
	artistTokens := significantTokens(normalizeName(artist))
	titleTokens := significantTokens(normalizeName(title))
	requested := normalizeName(strings.Join(nonEmptyStrings(artist, title), " "))

	type scored struct {
		candidate YTCandidate
		score     int
	}
	var matches []scored
	for _, candidate := range candidates {
		if candidate.DurationSec > 0 {
			if durationSec > 0 {
				diff := candidate.DurationSec - durationSec
				if diff < 0 {
					diff = -diff
				}
				if diff > 10 {
					continue
				}
			} else if candidate.DurationSec < 60 {
				continue
			}
		}

		base := normalizeName(candidate.Title)
		if isJunkYouTubeTitle(base, requested) {
			continue
		}

		score := 0
		for _, token := range append(append([]string{}, artistTokens...), titleTokens...) {
			if tokenMatches(base, token) {
				score++
			}
		}
		// New releases usually surface as auto-generated "Artist - Topic"
		// channels or official audio uploads; prefer them over fan uploads.
		if containsWord(base, "topic") {
			score += 2
		}
		if strings.Contains(base, "official audio") {
			score += 2
		} else if strings.Contains(base, "official") {
			score++
		}
		matches = append(matches, scored{candidate: candidate, score: score})
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].score > matches[j].score })
	ranked := make([]YTCandidate, 0, len(matches))
	for _, m := range matches {
		ranked = append(ranked, m.candidate)
	}
	return ranked
}

// isJunkYouTubeTitle rejects reaction/lyrics/slowed-style uploads unless the
// requested track name itself contains the word.
func isJunkYouTubeTitle(base, requested string) bool {
	for _, word := range ytJunkWords {
		if containsWord(base, word) && !containsWord(requested, word) {
			return true
		}
	}
	return false
}

// pickYouTubeCandidate is a convenience wrapper used by tests.
func pickYouTubeCandidate(candidates []YTCandidate, artist, title string, durationSec int) *YTCandidate {
	ranked := rankYouTubeCandidates(candidates, artist, title, durationSec)
	if len(ranked) == 0 {
		return nil
	}
	return &ranked[0]
}

// tokenMatches reports whether the token is present in the normalized name as
// a word, or as a prefix of a word long enough to span Russian inflections.
func tokenMatches(base, token string) bool {
	for _, word := range strings.Fields(base) {
		if word == token {
			return true
		}
		if len([]rune(token)) >= 4 && strings.HasPrefix(word, token) {
			return true
		}
	}
	return false
}

// DownloadURL fetches the exact media page (YouTube, SoundCloud, Bandcamp,
// Mixcloud, Yandex Music, ...) without searching and writes MP3 320 kbps to
// outputBase+".mp3". The page thumbnail, when available, is written to
// outputBase+".jpg". No duration filtering happens: the user picked the exact
// media.
func (y *YouTubeDownloader) DownloadURL(ctx context.Context, rawURL, outputBase string) (string, string, error) {
	if _, err := os.Stat(y.binPath); err != nil {
		if _, lookErr := exec.LookPath(y.binPath); lookErr != nil {
			return "", "", fmt.Errorf("yt-dlp binary %q not found: %w", y.binPath, lookErr)
		}
	}

	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return "", "", fmt.Errorf("only http(s) URLs are supported, got %q", rawURL)
	}

	baseArgs := []string{
		"--no-progress",
		"--write-thumbnail", "--convert-thumbnails", "jpg",
		// Direct user links must not be able to fill the disk.
		"--max-filesize", strconv.FormatInt(maxDownloadBytes(), 10),
	}
	if ffmpeg := strings.TrimSpace(os.Getenv("FFMPEG_BIN")); ffmpeg != "" {
		baseArgs = append(baseArgs, "--ffmpeg-location", filepath.Dir(ffmpeg))
	}

	release, slotErr := acquireYTExtractSlot(ctx)
	if slotErr != nil {
		return "", "", slotErr
	}
	err := y.runAllowCookies(ctx, func(useCookies bool) []string {
		args := append(y.baseExtractArgs(useCookies), baseArgs...)
		return append(args, "-o", outputBase+".%(ext)s", rawURL)
	})
	release()
	if err != nil {
		return "", "", err
	}
	mp3Path := outputBase + ".mp3"
	// outputBase carries no extension; the produced file is outputBase+".mp3".
	if err := ensureMP3(mp3Path); err != nil {
		return "", "", err
	}
	thumbPath := ""
	if fileExists(outputBase + ".jpg") {
		thumbPath = outputBase + ".jpg"
	}
	return mp3Path, thumbPath, nil
}

// ProbeTitle asks yt-dlp for the page title, uploader and duration without
// downloading anything.
func (y *YouTubeDownloader) ProbeTitle(rawURL string) (title, uploader string, durationSec int, err error) {
	out, runErr := y.runOutput(context.Background(), []string{
		"--no-playlist", "--no-warnings", "--skip-download",
		"--print", "%(title)s", "--print", "%(uploader)s", "--print", "%(duration)s",
		rawURL,
	})
	if runErr != nil {
		return "", "", 0, runErr
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) > 0 {
		title = strings.TrimSpace(lines[0])
	}
	if len(lines) > 1 {
		uploader = strings.TrimSpace(lines[1])
	}
	if len(lines) > 2 {
		if ms, parseErr := jsonNumberToInt64(json.RawMessage(strings.TrimSpace(lines[2]))); parseErr == nil {
			durationSec = int(ms)
		}
	}
	return title, uploader, durationSec, nil
}

func (y *YouTubeDownloader) run(ctx context.Context, args []string) error {
	_, err := y.runOutput(ctx, args)
	return err
}

// runAllowCookies executes build(false) first and retries with cookies only
// when that failure looks like a sign-in wall and a cookie jar is configured.
// The anonymous attempt stays the default because a stale jar is worse than
// no jar: YouTube then returns 403 for the media URL of videos that download
// fine unauthenticated.
func (y *YouTubeDownloader) runAllowCookies(ctx context.Context, build func(useCookies bool) []string) error {
	err := y.run(ctx, build(false))
	if err == nil || ctx.Err() != nil {
		return err
	}
	if youtubeCookiesPath() == "" || !needsCookies(err.Error()) {
		return err
	}
	log.Printf("youtube: retrying with YOUTUBE_COOKIES: %v", err)
	if retryErr := y.run(ctx, build(true)); retryErr == nil {
		return nil
	}
	return err
}

// ytExtractSlots bounds the number of concurrent yt-dlp downloads/transcodes.
// Each extraction runs deno + ffmpeg (libmp3lame); a handful in parallel
// saturated the 4-core Pi, pushed single runs past the timeout and left
// orphaned children behind.
var ytExtractSlots = make(chan struct{}, ytdlpConcurrency())

func ytdlpConcurrency() int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("YTDLP_MAX_CONCURRENCY")))
	if err != nil || n <= 0 {
		return 2
	}
	return n
}

func acquireYTExtractSlot(ctx context.Context) (func(), error) {
	select {
	case ytExtractSlots <- struct{}{}:
		return func() { <-ytExtractSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (y *YouTubeDownloader) runOutput(parent context.Context, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, y.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, y.binPath, args...)
	// yt-dlp spawns deno and ffmpeg children. Killing only the Python parent
	// on timeout/cancel left them running as orphans (transcoding forever or
	// holding the output pipe open) and piling up load. Run it in its own
	// process group and kill the whole group; WaitDelay closes inherited pipes
	// if a child still lingers.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
	output, err := cmd.CombinedOutput()
	if err != nil {
		// Cancellation from the caller (/stop) must stay recognisable so the
		// chat shows "stopped" instead of a cryptic signal error.
		if parent.Err() != nil {
			return "", parent.Err()
		}
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("yt-dlp timed out after %s", y.timeout)
		}
		preview := strings.TrimSpace(string(output))
		if len(preview) > 400 {
			preview = preview[len(preview)-400:]
		}
		return "", fmt.Errorf("yt-dlp: %w: %s", err, sanitizeErrTail(preview))
	}
	return string(output), nil
}

// maxDownloadBytes is the per-file disk budget for direct downloads.
func maxDownloadBytes() int64 {
	mb, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("TELEGRAM_MAX_UPLOAD_MB")), 10, 64)
	if err != nil || mb <= 0 {
		mb = 2000
	}
	return mb * 1024 * 1024
}

// ensureMP3 verifies that yt-dlp's extraction produced the expected .mp3 file.
func ensureMP3(outputPath string) error {
	stat, err := os.Stat(outputPath)
	if err != nil {
		// yt-dlp appends the real extension; anything other than .mp3 here
		// means the post-processing did not run.
		if candidate := outputPath + ".mp3"; fileExists(candidate) {
			return fmt.Errorf("yt-dlp left %s in place", candidate)
		}
		return fmt.Errorf("yt-dlp produced no file")
	}
	if stat.Size() == 0 {
		return fmt.Errorf("yt-dlp produced an empty file")
	}
	return nil
}

func fileExists(path string) bool {
	stat, err := os.Stat(path)
	return err == nil && !stat.IsDir()
}

// errTailPathRegex matches host filesystem paths leaked into tool output.
var errTailPathRegex = regexp.MustCompile(`/home/[^\s"']+`)

// sanitizeErrTail strips host paths and file:// markers from error tails
// before they are shown in the chat.
func sanitizeErrTail(s string) string {
	s = strings.ReplaceAll(s, "file://", "")
	return errTailPathRegex.ReplaceAllString(s, "/home/…")
}
