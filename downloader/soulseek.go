package downloader

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
)

// sleepContext waits for d or until ctx is cancelled.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// SoulseekClient downloads lossless audio from the Soulseek peer-to-peer
// network through a local slskd instance (https://github.com/slskd/slskd).
type SoulseekClient struct {
	client          *http.Client
	apiURL          string
	apiKey          string
	downloadsDir    string
	searchWait      time.Duration
	downloadWait    time.Duration
	peerConnectWait time.Duration
	pollInterval    time.Duration
}

// SoulseekTrack describes the track to search for on the network.
type SoulseekTrack struct {
	Artist      string
	Title       string
	DurationSec int
}

func NewSoulseekClientFromEnv() (*SoulseekClient, error) {
	apiURL := strings.TrimRight(strings.TrimSpace(os.Getenv("SLSKD_URL")), "/")
	if apiURL == "" {
		return nil, fmt.Errorf("SLSKD_URL is not set")
	}
	apiKey := strings.TrimSpace(os.Getenv("SLSKD_API_KEY"))
	if apiKey == "" {
		return nil, fmt.Errorf("SLSKD_API_KEY is not set")
	}
	downloadsDir := strings.TrimSpace(os.Getenv("SLSKD_DOWNLOADS_DIR"))
	if downloadsDir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			downloadsDir = filepath.Join(home, "slskd-downloads")
		}
	}
	if downloadsDir == "" {
		return nil, fmt.Errorf("SLSKD_DOWNLOADS_DIR is not set")
	}
	return &SoulseekClient{
		client:          &http.Client{Timeout: 30 * time.Second},
		apiURL:          apiURL,
		apiKey:          apiKey,
		downloadsDir:    downloadsDir,
		searchWait:      envDuration("SLSKD_SEARCH_SECONDS", 25*time.Second),
		downloadWait:    envDuration("SLSKD_DOWNLOAD_TIMEOUT", 4*time.Minute),
		peerConnectWait: envDuration("SLSKD_PEER_WAIT", 30*time.Second),
		pollInterval:    2 * time.Second,
	}, nil
}

func envDuration(name string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	if seconds, err := parseDurationSeconds(value); err == nil && seconds > 0 {
		return seconds
	}
	return fallback
}

func parseDurationSeconds(value string) (time.Duration, error) {
	if seconds, err := time.ParseDuration(value); err == nil {
		return seconds, nil
	}
	if n, err := jsonNumberToInt64(json.RawMessage(value)); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	return 0, fmt.Errorf("invalid duration %q", value)
}

// DownloadTrack searches the Soulseek network for the track, queues the best
// match on slskd and waits for the transfer to finish. outputBase is the
// destination path without extension; the extension of the source file is
// appended. The returned path may live on a different filesystem entry: the
// completed download is moved out of the slskd downloads directory.
func (s *SoulseekClient) DownloadTrack(ctx context.Context, track SoulseekTrack, outputBase string, progress func(string)) (string, error) {
	files, responses, err := s.search(ctx, track)
	if err != nil {
		return "", fmt.Errorf("soulseek search: %w", err)
	}
	if len(files) == 0 && track.Artist != "" && track.Title != "" {
		// Nothing answered the combined query; some shares live under
		// compilations, VA folders or transliterated names — retry with the
		// title alone before giving the track to the next source.
		report(progress, "No Soulseek responses for the full query; retrying with the title only...")
		titleOnly := SoulseekTrack{Title: track.Title, DurationSec: track.DurationSec}
		if more, moreResponses, retryErr := s.search(ctx, titleOnly); retryErr == nil && len(more) > 0 {
			files = append(files, more...)
			responses += moreResponses
		}
	}
	if len(files) == 0 {
		return "", fmt.Errorf("soulseek returned no files for %q (%d responses)", searchText(track), responses)
	}

	ranked := rankSlskFiles(files, track)
	if len(ranked) == 0 {
		return "", fmt.Errorf("no suitable Soulseek result for %s - %s among %d files", track.Artist, track.Title, len(files))
	}
	report(progress, fmt.Sprintf("Best match: %s (from @%s)", slskBaseName(ranked[0].RemotePath), ranked[0].Username))

	// Peers are often offline or unreachable, so walk down the ranked list
	// until one of them accepts the transfer.
	var lastErr error
	for attempt, cand := range ranked {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if attempt >= 5 {
			break
		}
		if attempt > 0 {
			report(progress, fmt.Sprintf("Peer @%s failed (%v); trying @%s: %s",
				ranked[attempt-1].Username, lastErr, cand.Username, slskBaseName(cand.RemotePath)))
		}
		if err := s.enqueue(ctx, cand.Username, cand); err != nil {
			lastErr = fmt.Errorf("enqueue from @%s: %w", cand.Username, err)
			continue
		}
		sourcePath, err := s.waitForTransfer(ctx, cand.Username, cand, progress)
		if err == nil {
			outputPath := outputBase + strings.ToLower(filepath.Ext(slskBaseName(cand.RemotePath)))
			if outputPath == outputBase {
				outputPath = outputBase + ".bin"
			}
			if err := moveFile(sourcePath, outputPath); err != nil {
				return "", err
			}
			return outputPath, nil
		}
		lastErr = err
		if !errors.Is(err, errTransferNotQueued) && !errors.Is(err, errTransferRefused) {
			// The transfer was underway; retrying other peers would discard
			// progress for no clear reason.
			return "", err
		}
	}
	return "", fmt.Errorf("soulseek download failed: %w", lastErr)
}

func searchText(track SoulseekTrack) string {
	return strings.TrimSpace(strings.Join(nonEmptyStrings(track.Artist, track.Title), " "))
}

func (s *SoulseekClient) apiGet(ctx context.Context, path string, out interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.apiURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", s.apiKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("GET %s: HTTP %d %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

func (s *SoulseekClient) apiDelete(ctx context.Context, path string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.apiURL+path, nil)
	if err != nil {
		return
	}
	req.Header.Set("X-API-Key", s.apiKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return
	}
	resp.Body.Close()
}

// search polls a slskd search until it leaves the InProgress state and returns
// the flattened candidate files together with the number of peer responses.
func (s *SoulseekClient) search(ctx context.Context, track SoulseekTrack) ([]slskFile, int, error) {
	searchID := newSearchID()
	payload, err := json.Marshal(map[string]string{"id": searchID, "searchText": searchText(track)})
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiURL+"/api/v0/searches", bytes.NewReader(payload))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("X-API-Key", s.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return nil, 0, fmt.Errorf("POST /api/v0/searches: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	deadline := time.Now().Add(s.searchWait)
	for {
		if err := sleepContext(ctx, s.pollInterval); err != nil {
			return nil, 0, err
		}
		var status struct {
			State         string `json:"state"`
			ResponseCount int    `json:"responseCount"`
		}
		if err := s.apiGet(ctx, "/api/v0/searches/"+url.PathEscape(searchID), &status); err != nil {
			return nil, 0, err
		}
		if done := status.State != "" && status.State != "InProgress"; done || time.Now().After(deadline) {
			break
		}
	}

	var responses []slskResponse
	if err := s.apiGet(ctx, "/api/v0/searches/"+url.PathEscape(searchID)+"/responses", &responses); err != nil {
		return nil, 0, err
	}
	// Harvested: remove the search record from slskd so its memory does not
	// grow over a long-running instance. The delete is best-effort and must
	// not be cancelled together with the job.
	s.apiDelete(context.Background(), "/api/v0/searches/"+url.PathEscape(searchID))
	files := make([]slskFile, 0, len(responses)*4)
	for _, r := range responses {
		for _, raw := range r.Files {
			if raw.IsLocked {
				continue // locked files cannot be downloaded
			}
			files = append(files, slskFile{
				Username:          r.Username,
				RemotePath:        raw.Filename,
				Size:              raw.size(),
				BitRate:           raw.bitRate(),
				LengthSec:         raw.lengthSeconds(),
				Extension:         strings.TrimPrefix(strings.ToLower(filepath.Ext(slskBaseName(raw.Filename))), "."),
				HasFreeUploadSlot: r.HasFreeUploadSlot,
				UploadSpeed:       r.UploadSpeed,
				QueueLength:       r.QueueLength,
			})
		}
	}
	return files, len(responses), nil
}

type slskQueueRequest struct {
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
}

func (s *SoulseekClient) enqueue(ctx context.Context, username string, file slskFile) error {
	payload, err := json.Marshal([]slskQueueRequest{{Filename: file.RemotePath, Size: file.Size}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.apiURL+"/api/v0/transfers/downloads/"+url.PathEscape(username), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", s.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// waitForTransfer polls the slskd download queue until the transfer completes
// or reaches a terminal failure state. slskd removes completed transfers from
// the queue shortly after they finish, so the downloads directory is checked
// optimistically whenever the record disappears.
func (s *SoulseekClient) waitForTransfer(ctx context.Context, username string, file slskFile, progress func(string)) (string, error) {
	remotePath := file.RemotePath
	baseName := slskBaseName(remotePath)
	expectedSize := file.Size
	report(progress, "Waiting for the peer to start the transfer...")
	poll := 0
	appeared := false
	// Capture the deadline once: `time.Now().Before(time.Now().Add(...))`
	// is tautologically true and would spin this loop forever when a peer
	// never picks up the transfer.
	connectDeadline := time.Now().Add(s.peerConnectWait)
	var transferDeadline time.Time
	for time.Now().Before(connectDeadline) || appeared {
		if err := sleepContext(ctx, s.pollInterval); err != nil {
			return "", err
		}
		poll++
		seen := false
		var users []slskUserTransfers
		if err := s.apiGet(ctx, "/api/v0/transfers/downloads", &users); err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			continue // transient API errors should not abort a running transfer
		}
		for _, u := range users {
			if u.Username != username {
				continue
			}
			for _, d := range u.Directories {
				for _, tr := range d.Transfers {
					if tr.Filename != remotePath {
						continue
					}
					if !appeared {
						appeared = true
						transferDeadline = time.Now().Add(s.downloadWait)
						report(progress, fmt.Sprintf("Peer @%s accepted the transfer", username))
					}
					seen = true
					state := strings.ToLower(tr.State)
					report(progress, fmt.Sprintf("Transfer from @%s: %s (%s)", username, strings.TrimSpace(tr.State), humanTransferProgress(tr, expectedSize)))
					switch {
					case strings.Contains(state, "completed"):
						return s.locateFile(baseName, expectedSize)
					case strings.Contains(state, "rejected"):
						return "", fmt.Errorf("%w: transfer rejected by @%s", errTransferRefused, username)
					case strings.Contains(state, "aborted"),
						strings.Contains(state, "cancelled"),
						strings.Contains(state, "timedout"),
						strings.Contains(state, "errored"):
						return "", fmt.Errorf("transfer failed: %s", tr.State)
					}
				}
			}
		}
		// The record vanished (completed and auto-cleared, or never queued):
		// look for the finished file on disk every third poll.
		if !seen && poll%3 == 0 {
			if path, err := s.locateFile(baseName, expectedSize); err == nil {
				return path, nil
			}
		}
		if appeared && time.Now().After(transferDeadline) {
			return "", fmt.Errorf("transfer from @%s timed out after %s", username, s.downloadWait)
		}
	}
	if appeared {
		return "", fmt.Errorf("transfer from @%s timed out after %s", username, s.downloadWait)
	}
	return "", fmt.Errorf("%w: @%s never picked up the transfer", errTransferNotQueued, username)
}

// locateFile finds the completed download inside the slskd downloads tree.
// slskd stores files under <downloads>/<username>/<remote path>, but the
// layout may change between versions, so the directory is walked instead.
func (s *SoulseekClient) locateFile(baseName string, expectedSize int64) (string, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(2 * time.Second)
		}
		var exact, suffixed []string
		walkErr := filepath.WalkDir(s.downloadsDir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil // unreadable subtree: skip rather than fail the search
			}
			if d.IsDir() {
				return nil
			}
			name := d.Name()
			isExact := name == baseName
			if !isExact && !slskdCollisionSuffixMatch(name, baseName) {
				return nil
			}
			if expectedSize > 0 {
				if info, err := d.Info(); err == nil && info.Size() != expectedSize {
					return nil
				}
			}
			if isExact {
				exact = append(exact, path)
			} else {
				suffixed = append(suffixed, path)
			}
			return nil
		})
		if walkErr != nil {
			lastErr = walkErr
			continue
		}
		found := exact
		if len(found) == 0 {
			found = suffixed
		}
		if len(found) == 0 {
			lastErr = fmt.Errorf("completed download %q not found in slskd downloads", baseName)
			continue
		}
		// Several peers may have supplied the same file name; take the newest.
		newest := found[0]
		for _, path := range found[1:] {
			if newerFile(path, newest) {
				newest = path
			}
		}
		return newest, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("completed download %q not found in slskd downloads", baseName)
	}
	return "", lastErr
}

// slskdCollisionSuffixMatch reports whether name is baseName as renamed by
// slskd when the destination already contains a file with that name. slskd
// inserts "_<ticks>" before the extension, e.g. "10 - Track.flac" becomes
// "10 - Track_639333736010558371.flac".
func slskdCollisionSuffixMatch(name, baseName string) bool {
	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)
	if !strings.HasPrefix(name, stem+"_") {
		return false
	}
	rest := name[len(stem)+1:]
	if !strings.EqualFold(filepath.Ext(rest), ext) {
		return false
	}
	digits := strings.TrimSuffix(rest, filepath.Ext(rest))
	if digits == "" {
		return false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func newerFile(a, b string) bool {
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	if errA != nil || errB != nil {
		return false
	}
	return ia.ModTime().After(ib.ModTime())
}

// moveFile copies the download to the bot's temp directory and removes the
// original best-effort. A plain rename races with a second pipeline
// harvesting the same completed transfer: both locateFile calls find the file,
// the first rename moves it away, and the second fails with ENOENT. Copying
// degrades gracefully in that case.
func moveFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	os.Remove(src)
	return nil
}

// slskd API response types. Numeric fields arrive as JSON numbers, but the
// exact shape has changed between slskd versions, so they are parsed leniently.

type slskRawFile struct {
	Filename string          `json:"filename"`
	Size     json.RawMessage `json:"size"`
	BitRate  json.RawMessage `json:"bitRate"`
	Duration json.RawMessage `json:"duration"`
	Length   json.RawMessage `json:"length"`
	IsLocked bool            `json:"isLocked"`
}

func (f slskRawFile) size() int64 {
	n, _ := jsonNumberToInt64(f.Size)
	return n
}

func (f slskRawFile) bitRate() int {
	n, _ := jsonNumberToInt64(f.BitRate)
	return int(n)
}

// lengthSeconds reads the track duration from whichever field the slskd
// version provides: "duration"/"length" may be seconds (number) or mm:ss.
func (f slskRawFile) lengthSeconds() int {
	for _, raw := range []json.RawMessage{f.Duration, f.Length} {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		if n, err := jsonNumberToInt64(raw); err == nil {
			return int(n)
		}
		var text string
		if err := json.Unmarshal(raw, &text); err == nil {
			if seconds := parseClockSeconds(text); seconds > 0 {
				return seconds
			}
		}
	}
	return 0
}

func jsonNumberToInt64(raw json.RawMessage) (int64, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return 0, fmt.Errorf("empty number")
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, nil
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return int64(f), nil
	}
	return 0, fmt.Errorf("not a number: %s", text)
}

func parseClockSeconds(text string) int {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	parts := strings.Split(text, ":")
	total := 0
	for _, part := range parts {
		n := 0
		for _, ch := range part {
			if ch < '0' || ch > '9' {
				return 0
			}
			n = n*10 + int(ch-'0')
		}
		total = total*60 + n
	}
	return total
}

type slskResponse struct {
	Username          string        `json:"username"`
	HasFreeUploadSlot bool          `json:"hasFreeUploadSlot"`
	UploadSpeed       int64         `json:"uploadSpeed"`
	QueueLength       int           `json:"queueLength"`
	Files             []slskRawFile `json:"files"`
}

type slskUserTransfers struct {
	Username    string          `json:"username"`
	Directories []slskDirectory `json:"directories"`
}

type slskDirectory struct {
	// slskd exposes the transfer list of each directory under "files" in
	// /api/v0/transfers/downloads, the same key used by search responses.
	Transfers []slskTransfer `json:"files"`
}

type slskTransfer struct {
	Filename         string          `json:"filename"`
	State            string          `json:"state"`
	Size             json.RawMessage `json:"size"`
	BytesTransferred json.RawMessage `json:"bytesTransferred"`
}

func humanTransferProgress(tr slskTransfer, expectedSize int64) string {
	total := tr.size()
	if total <= 0 {
		total = expectedSize
	}
	if total <= 0 {
		return "waiting"
	}
	done, _ := jsonNumberToInt64(tr.BytesTransferred)
	if done <= 0 {
		return "0%"
	}
	percent := int(float64(done) / float64(total) * 100)
	if percent > 100 {
		percent = 100
	}
	return fmt.Sprintf("%d%%", percent)
}

func (t slskTransfer) size() int64 {
	n, _ := jsonNumberToInt64(t.Size)
	return n
}

func newSearchID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func slskBaseName(remotePath string) string {
	if idx := strings.LastIndex(remotePath, "\\"); idx >= 0 {
		return remotePath[idx+1:]
	}
	return filepath.Base(remotePath)
}

func nonEmptyStrings(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func report(progress func(string), text string) {
	if progress != nil {
		progress(text)
	}
}

// ---- Candidate ranking ----

type slskFile struct {
	Username          string
	RemotePath        string
	Size              int64
	BitRate           int
	LengthSec         int
	Extension         string
	HasFreeUploadSlot bool
	UploadSpeed       int64
	QueueLength       int
}

var slskLosslessExtensions = map[string]bool{
	"flac": true, "wav": true, "aiff": true, "aif": true, "alac": true, "ape": true, "wv": true,
}

var slskLossyExtensions = map[string]bool{
	"mp3": true, "m4a": true, "aac": true, "ogg": true, "oga": true, "opus": true,
}

// slskBlacklistedWords mark uploads that are almost never the requested
// studio recording. They only reject a file when the requested title does not
// contain the word itself ("Original Mix" must stay downloadable).
var slskBlacklistedWords = []string{
	"bootleg", "mashup", "karaoke", "instrumental", "acapella", "cover",
	"tutorial", "album", "mixtape", "full", "tribute", "edit",
	"remix", "mix", "live", "remixes",
}

// Terminal transfer failures that justify trying the next peer instead of
// aborting the whole download.
var (
	errTransferNotQueued = errors.New("transfer not queued")
	errTransferRefused   = errors.New("transfer refused")
)

// rankSlskFiles returns the acceptable candidates ordered by score: lossless
// formats, name matches and fast peers first.
func rankSlskFiles(files []slskFile, track SoulseekTrack) []slskFile {
	type scored struct {
		file  slskFile
		score int
	}
	var candidates []scored
	for _, f := range files {
		if score, ok := scoreSlskFile(f, track); ok {
			candidates = append(candidates, scored{file: f, score: score})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].score > candidates[j].score })
	ranked := make([]slskFile, 0, len(candidates))
	for _, c := range candidates {
		ranked = append(ranked, c.file)
	}
	return ranked
}

// scoreSlskFile returns a positive score for an acceptable candidate.
// Scoring tiers: name match (0..160), format quality (up to +400), duration
// agreement (up to +70) and peer quality (up to +250).
func scoreSlskFile(f slskFile, track SoulseekTrack) (int, bool) {
	base := normalizeName(f.RemotePath)
	artist := normalizeName(track.Artist)
	title := normalizeName(track.Title)

	artistScore, artistOK := nameMatchScore(base, artist)
	titleScore, titleOK := nameMatchScore(base, title)
	if !artistOK || !titleOK {
		return 0, false
	}

	// Without a known reference duration, files shorter than a minute are
	// almost always shorts or TV-size rips rather than the full track.
	if track.DurationSec == 0 && f.LengthSec > 0 && f.LengthSec < 60 {
		return 0, false
	}
	if f.LengthSec > 0 && track.DurationSec > 0 {
		diff := f.LengthSec - track.DurationSec
		if diff < 0 {
			diff = -diff
		}
		if diff > 20 {
			return 0, false
		}
	}

	for _, word := range slskBlacklistedWords {
		if containsWord(base, word) && !containsWord(title, word) {
			return 0, false
		}
	}

	score := artistScore*40 + titleScore*40

	minSize := int64(2 << 20) // 2 MB floor for any audio file
	switch {
	case slskLosslessExtensions[f.Extension]:
		minSize = 8 << 20 // 8 MB floor rejects mislabeled lossy rips
		score += 400
	case slskLossyExtensions[f.Extension]:
		switch {
		case f.BitRate == 0 || f.BitRate >= 290:
			score += 200
		case f.BitRate >= 190:
			score += 120
		case f.BitRate >= 150:
			score += 40
		default:
			return 0, false
		}
	default:
		return 0, false
	}
	if f.Size > 0 && f.Size < minSize {
		return 0, false
	}

	if f.LengthSec > 0 && track.DurationSec > 0 {
		diff := f.LengthSec - track.DurationSec
		if diff < 0 {
			diff = -diff
		}
		switch {
		case diff <= 3:
			score += 50
		case diff <= 7:
			score += 20
		}
	}

	if f.HasFreeUploadSlot {
		score += 150
	}
	speedBonus := f.UploadSpeed
	if speedBonus > 1_000_000 {
		speedBonus = 1_000_000
	}
	score += int(speedBonus / 10_000)
	score -= f.QueueLength * 2

	if score <= 0 {
		return 0, false
	}
	return score, true
}

// nameMatchScore checks how well the expected phrase is present in the file
// name: 2 for the full phrase, 1 when every significant word matches, and
// ok=false otherwise. Phrases are matched against word boundaries so that
// "live" does not match "olive".
func nameMatchScore(base, phrase string) (int, bool) {
	if phrase == "" {
		return 1, true
	}
	if containsPhrase(base, phrase) {
		return 2, true
	}
	tokens := significantTokens(phrase)
	if len(tokens) == 0 {
		return 0, false
	}
	for _, token := range tokens {
		if !tokenMatches(base, token) {
			return 0, false
		}
	}
	return 1, true
}

func containsPhrase(base, phrase string) bool {
	return strings.Contains(" "+base+" ", " "+phrase+" ")
}

func containsWord(base, word string) bool {
	for _, token := range strings.Fields(base) {
		if token == word {
			return true
		}
	}
	return false
}

func significantTokens(phrase string) []string {
	tokens := strings.Fields(phrase)
	significant := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if len([]rune(token)) >= 3 {
			significant = append(significant, token)
		}
	}
	if len(significant) == 0 {
		// Names like "U2" or "AC DC" have no 3+ letter words; fall back to
		// every token so they can still be matched.
		return tokens
	}
	return significant
}

// normalizeName lowers the text and collapses punctuation and spacing so that
// "AC/DC - Back_In_Black (2011).flac" and "ac dc back in black" match.
func normalizeName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}
