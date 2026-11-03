package downloader

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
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
		timeout: envDuration("YTDLP_TIMEOUT", 3*time.Minute),
	}
}

// Download searches YouTube for "artist - title" and writes MP3 320 kbps to
// outputPath. The search runs in two phases: a flat listing (no extraction)
// narrows the candidates by duration and title, then only the winner is
// extracted — YouTube solves a JS challenge for every extraction, which costs
// 30-60 seconds each on small ARM boards.
func (y *YouTubeDownloader) Download(artist, title string, durationSec int, outputPath string) error {
	if _, err := os.Stat(y.binPath); err != nil {
		if _, lookErr := exec.LookPath(y.binPath); lookErr != nil {
			return fmt.Errorf("yt-dlp binary %q not found: %w", y.binPath, lookErr)
		}
	}

	query := strings.TrimSpace(strings.Join(nonEmptyStrings(artist, title), " - "))
	if query == "" {
		return fmt.Errorf("empty artist and title")
	}

	candidates, err := y.SearchCandidates(query, 10)
	if err != nil {
		return err
	}
	ranked := rankYouTubeCandidates(candidates, artist, title, durationSec)
	if len(ranked) == 0 {
		return fmt.Errorf("no suitable YouTube results for %q among %d candidates", query, len(candidates))
	}

	// Borrowed from the envedour-downloader bot: the android player client
	// usually avoids YouTube's JS challenges entirely (no deno run needed),
	// and a disabled cache keeps behaviour predictable in a sandbox.
	args := []string{
		"--no-playlist",
		"--no-warnings",
		"--no-progress",
		"--no-cache-dir",
		"--no-cookies-from-browser",
		"--extractor-args", "youtube:player_client=android",
		"-f", "bestaudio/best",
		"-x", "--audio-format", "mp3", "--audio-quality", "320K",
		"--embed-metadata",
		"--socket-timeout", "15", "--retries", "3",
	}
	if ffmpeg := strings.TrimSpace(os.Getenv("FFMPEG_BIN")); ffmpeg != "" {
		args = append(args, "--ffmpeg-location", filepath.Dir(ffmpeg))
	}

	// The chain passes outputPath already ending in .mp3; yt-dlp appends the
	// real extension itself, so the template must not double it.
	template := strings.TrimSuffix(outputPath, ".mp3") + ".%(ext)s"

	// Extractions occasionally fail outright (premieres slipped through, a
	// hanging JS challenge); fall back to the next best candidate.
	var lastErr error
	for attempt, cand := range ranked {
		if attempt >= 3 {
			break
		}
		log.Printf("youtube: extracting candidate %d/%d: %s", attempt+1, len(ranked), cand.Title)
		attemptArgs := append(append([]string{}, args...),
			"-o", template,
			"https://www.youtube.com/watch?v="+cand.ID)
		if err := y.run(attemptArgs); err != nil {
			lastErr = err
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

// YTCandidate is a YouTube search result before extraction. DurationSec is 0 when the
// search listing did not include it.
type YTCandidate struct {
	ID          string
	Title       string
	DurationSec int
	LiveStatus  string
}

// liveStatuses that must never be picked for a track download.
var ytSkipLiveStatuses = map[string]bool{
	"is_upcoming": true, // premieres: the video does not exist yet
	"is_live":     true,
	"post_live":   true,
}

// SearchCandidates lists YouTube search results without extracting them.
func (y *YouTubeDownloader) SearchCandidates(query string, count int) ([]YTCandidate, error) {
	args := []string{
		"--no-playlist",
		"--no-warnings",
		"--quiet",
		"--flat-playlist",
		"--socket-timeout", "15", "--retries", "2",
		"--print", "%(id)s|%(title)s|%(duration)s|%(live_status)s",
		"--default-search", fmt.Sprintf("ytsearch%d", count),
		query,
	}
	out, err := y.runOutput(args)
	if err != nil {
		return nil, err
	}

	var candidates []YTCandidate
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "|", 4)
		if len(parts) < 3 || parts[0] == "" || parts[0] == "NA" {
			continue
		}
		liveStatus := ""
		if len(parts) > 3 {
			liveStatus = strings.TrimSpace(parts[3])
		}
		if ytSkipLiveStatuses[liveStatus] {
			continue
		}
		candidate := YTCandidate{ID: parts[0], Title: parts[1], LiveStatus: liveStatus}
		if seconds, parseErr := jsonNumberToInt64(json.RawMessage(strings.TrimSpace(parts[2]))); parseErr == nil {
			candidate.DurationSec = int(seconds)
		}
		candidates = append(candidates, candidate)
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("youtube search returned no results for %q", query)
	}
	return candidates, nil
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
func (y *YouTubeDownloader) DownloadURL(rawURL, outputBase string) (string, string, error) {
	if _, err := os.Stat(y.binPath); err != nil {
		if _, lookErr := exec.LookPath(y.binPath); lookErr != nil {
			return "", "", fmt.Errorf("yt-dlp binary %q not found: %w", y.binPath, lookErr)
		}
	}

	args := []string{
		"--no-playlist",
		"--no-warnings",
		"--no-progress",
		"-f", "bestaudio/best",
		"-x", "--audio-format", "mp3", "--audio-quality", "320K",
		"--embed-metadata",
		"--write-thumbnail", "--convert-thumbnails", "jpg",
	}
	if ffmpeg := strings.TrimSpace(os.Getenv("FFMPEG_BIN")); ffmpeg != "" {
		args = append(args, "--ffmpeg-location", filepath.Dir(ffmpeg))
	}
	args = append(args, "-o", outputBase+".%(ext)s", rawURL)

	if err := y.run(args); err != nil {
		return "", "", err
	}
	mp3Path := outputBase + ".mp3"
	if err := ensureMP3(outputBase); err != nil {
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
	out, runErr := y.runOutput([]string{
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

func (y *YouTubeDownloader) run(args []string) error {
	_, err := y.runOutput(args)
	return err
}

func (y *YouTubeDownloader) runOutput(args []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), y.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, y.binPath, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("yt-dlp timed out after %s", y.timeout)
		}
		preview := strings.TrimSpace(string(output))
		if len(preview) > 400 {
			preview = preview[len(preview)-400:]
		}
		return "", fmt.Errorf("yt-dlp: %w: %s", err, preview)
	}
	return string(output), nil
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
