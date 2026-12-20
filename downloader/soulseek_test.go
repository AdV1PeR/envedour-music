package downloader

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSoulseekDownloadTrackLive exercises the full slskd flow (search, rank,
// enqueue, transfer, file pickup) against a running instance. It only runs
// when SLSKD_URL points at one, e.g.:
//
//	SLSKD_URL=http://127.0.0.1:5030 SLSKD_API_KEY=... \
//	  SLSKD_DOWNLOADS_DIR=... go test -run Live -v ./downloader/
func TestSoulseekDownloadTrackLive(t *testing.T) {
	if os.Getenv("SLSKD_URL") == "" {
		t.Skip("SLSKD_URL not set; skipping live slskd test")
	}
	client, err := NewSoulseekClientFromEnv()
	if err != nil {
		t.Fatalf("NewSoulseekClientFromEnv: %v", err)
	}

	track := SoulseekTrack{
		Artist:      envDefault("SLSKD_TEST_ARTIST", "Daft Punk"),
		Title:       envDefault("SLSKD_TEST_TITLE", "Get Lucky"),
		DurationSec: intEnvDefault("SLSKD_TEST_DURATION", 369),
	}
	outputBase := filepath.Join(t.TempDir(), "out")
	path, err := client.DownloadTrack(context.Background(), track, outputBase, func(s string) { t.Log(s) })
	if err != nil {
		t.Fatalf("DownloadTrack: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if info.Size() < 1<<20 {
		t.Fatalf("downloaded file is suspiciously small: %d bytes", info.Size())
	}
	t.Logf("downloaded %s (%d bytes)", path, info.Size())
}

func envDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func intEnvDefault(name string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	n := 0
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return fallback
		}
		n = n*10 + int(ch-'0')
	}
	if n <= 0 {
		return fallback
	}
	return n
}

// pickBestSlskFile is a convenience wrapper over rankSlskFiles used by tests.
func pickBestSlskFile(files []slskFile, track SoulseekTrack) *slskFile {
	ranked := rankSlskFiles(files, track)
	if len(ranked) == 0 {
		return nil
	}
	return &ranked[0]
}

func TestPickBestSlskFilePrefersExactFLAC(t *testing.T) {
	track := SoulseekTrack{Artist: "Daft Punk", Title: "Get Lucky", DurationSec: 369}
	files := []slskFile{
		{Username: "a", RemotePath: "Daft Punk - Get Lucky.mp3", Extension: "mp3", BitRate: 320, Size: 9 << 20, HasFreeUploadSlot: true},
		{Username: "b", RemotePath: "Daft Punk\\Random Access Memories\\01 Get Lucky (feat. Pharrell Williams).flac", Extension: "flac", Size: 34 << 20, LengthSec: 369},
		{Username: "c", RemotePath: "Daft Punk - Get Lucky (Radio Edit).mp3", Extension: "mp3", BitRate: 320, Size: 9 << 20, LengthSec: 245},
	}

	best := pickBestSlskFile(files, track)
	if best == nil {
		t.Fatal("expected a candidate")
	}
	if best.Username != "b" {
		t.Fatalf("picked %q, want the FLAC from user b", best.RemotePath)
	}
}

func TestPickBestSlskFileRejectsWrongDurationAndName(t *testing.T) {
	track := SoulseekTrack{Artist: "Daft Punk", Title: "Get Lucky", DurationSec: 369}
	files := []slskFile{
		{Username: "a", RemotePath: "Daft Punk - Get Lucky.flac", Extension: "flac", Size: 30 << 20, LengthSec: 460},
		{Username: "b", RemotePath: "Daft Punk - Human After All.flac", Extension: "flac", Size: 30 << 20, LengthSec: 369},
		{Username: "c", RemotePath: "Daft Punk - Get Lucky Live at Wembley.flac", Extension: "flac", Size: 30 << 20, LengthSec: 369},
		{Username: "d", RemotePath: "Daft Punk - Get Lucky (Full Album).flac", Extension: "flac", Size: 500 << 20, LengthSec: 5400},
	}

	if best := pickBestSlskFile(files, track); best != nil {
		t.Fatalf("expected no candidate, got %q", best.RemotePath)
	}
}

func TestPickBestSlskFileFallsBackToHighBitrateMP3(t *testing.T) {
	track := SoulseekTrack{Artist: "Kate Bush", Title: "Running Up That Hill", DurationSec: 296}
	files := []slskFile{
		{Username: "a", RemotePath: "Kate Bush - Running Up That Hill.mp3", Extension: "mp3", BitRate: 128, Size: 5 << 20},
		{Username: "b", RemotePath: "Kate Bush\\Hounds of Love\\Running Up That Hill.mp3", Extension: "mp3", BitRate: 320, Size: 11 << 20, LengthSec: 296},
	}

	best := pickBestSlskFile(files, track)
	if best == nil || best.Username != "b" {
		t.Fatalf("expected the 320 kbps copy, got %+v", best)
	}
}

func TestPickBestSlskFileAcceptsRemasterButNotMislabelledRip(t *testing.T) {
	track := SoulseekTrack{Artist: "Fleetwood Mac", Title: "Dreams", DurationSec: 257}
	files := []slskFile{
		{Username: "a", RemotePath: "Fleetwood Mac - Dreams (2004 Remaster).flac", Extension: "flac", Size: 25 << 20, LengthSec: 258},
		{Username: "b", RemotePath: "Fleetwood Mac - Dreams.flac", Extension: "flac", Size: 4 << 20, LengthSec: 257},
	}

	best := pickBestSlskFile(files, track)
	if best == nil || best.Username != "a" {
		t.Fatalf("expected the properly sized remaster, got %+v", best)
	}
}

func TestPickBestSlskFilePrefersFreeUploadSlot(t *testing.T) {
	track := SoulseekTrack{Artist: "Abba", Title: "Gimme Gimme Gimme", DurationSec: 289}
	files := []slskFile{
		{Username: "slow", RemotePath: "Abba - Gimme Gimme Gimme.flac", Extension: "flac", Size: 26 << 20, LengthSec: 289, QueueLength: 0, UploadSpeed: 10_000},
		{Username: "fast", RemotePath: "Abba - Gimme Gimme Gimme.flac", Extension: "flac", Size: 26 << 20, LengthSec: 289, HasFreeUploadSlot: true, UploadSpeed: 900_000},
	}

	best := pickBestSlskFile(files, track)
	if best == nil || best.Username != "fast" {
		t.Fatalf("expected the fast free-slot peer, got %+v", best)
	}
}

func TestPickBestSlskFileRejectsShortClipsWithoutReferenceDuration(t *testing.T) {
	track := SoulseekTrack{Artist: "Kenshi Yonezu", Title: "KICK BACK"} // duration unknown
	files := []slskFile{
		{Username: "a", RemotePath: "Kenshi Yonezu - KICK BACK (TV Size).flac", Extension: "flac", Size: 5 << 20, LengthSec: 29},
		{Username: "b", RemotePath: "Kenshi Yonezu - KICK BACK.mp3", Extension: "mp3", BitRate: 320, Size: 6 << 20, LengthSec: 29},
		{Username: "c", RemotePath: "Kenshi Yonezu - KICK BACK.flac", Extension: "flac", Size: 26 << 20, LengthSec: 161},
	}

	best := pickBestSlskFile(files, track)
	if best == nil || best.Username != "c" {
		t.Fatalf("expected the full-length FLAC, got %+v", best)
	}
}

func TestPickBestSlskFileRejectsVideosAndLowBitrates(t *testing.T) {
	track := SoulseekTrack{Artist: "Artist", Title: "Track", DurationSec: 200}
	files := []slskFile{
		{Username: "a", RemotePath: "Artist - Track.mp4", Extension: "mp4", Size: 50 << 20},
		{Username: "b", RemotePath: "Artist - Track.mp3", Extension: "mp3", BitRate: 96, Size: 3 << 20},
		{Username: "c", RemotePath: "Artist - Track.flac", Extension: "flac", Size: 1 << 20},
	}

	if best := pickBestSlskFile(files, track); best != nil {
		t.Fatalf("expected no candidate, got %q", best.RemotePath)
	}
}

func TestNameMatchScoreHandlesFeatAndShortNames(t *testing.T) {
	base := normalizeName("Artist - Track (feat. Someone).flac")
	if score, ok := nameMatchScore(base, normalizeName("Artist - Track")); !ok || score < 1 {
		t.Fatalf("core phrase should match a file with extra feat info: %d %v", score, ok)
	}

	if _, ok := nameMatchScore(normalizeName("The Beatles - Let It Be.flac"), normalizeName("The Beatles")); !ok {
		t.Fatal("short artist name should match")
	}
}

func TestNormalizeNameStripsPunctuation(t *testing.T) {
	got := normalizeName("AC/DC - Back_In_Black (2011).flac")
	if got != "ac dc back in black 2011 flac" {
		t.Fatalf("normalizeName = %q", got)
	}
}

func TestParseClockSeconds(t *testing.T) {
	cases := map[string]int{"4:02": 242, "242": 242, "1:02:03": 3723, "": 0, "n/a": 0}
	for input, want := range cases {
		if got := parseClockSeconds(input); got != want {
			t.Fatalf("parseClockSeconds(%q) = %d, want %d", input, got, want)
		}
	}
}

func TestSlskRawFileLenientParsing(t *testing.T) {
	raw := slskRawFile{
		Filename: "X\\Y - Z.flac",
		Size:     []byte(`23456789`),
		BitRate:  []byte(`null`),
		Duration: []byte(`"4:02"`),
	}
	if raw.size() != 23456789 {
		t.Fatalf("size = %d", raw.size())
	}
	if raw.bitRate() != 0 {
		t.Fatalf("bitRate = %d", raw.bitRate())
	}
	if raw.lengthSeconds() != 242 {
		t.Fatalf("lengthSeconds = %d", raw.lengthSeconds())
	}
	if slskBaseName(raw.Filename) != "Y - Z.flac" || !strings.HasSuffix(raw.Filename, ".flac") {
		t.Fatalf("base name handling broke: %q", slskBaseName(raw.Filename))
	}
}

// TestWaitForTransferParsesSlskdFilesKey guards against the regression where
// the bot looked for "transfers" while slskd returns the list under "files",
// causing every queued download to be abandoned after peerConnectWait.
func TestWaitForTransferParsesSlskdFilesKey(t *testing.T) {
	const (
		username   = "peer1"
		remotePath = `Music\Artist\Album\01 Track.flac`
		size       = 4
	)
	downloadsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(downloadsDir, "01 Track.flac"), []byte("data"), 0o644); err != nil {
		t.Fatalf("write fake download: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/transfers/downloads" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"username":"peer1","directories":[{"directory":"Music\\Artist\\Album","fileCount":1,"files":[{"filename":"Music\\Artist\\Album\\01 Track.flac","size":4,"state":"Completed, Succeeded","bytesTransferred":4}]}]}]`))
	}))
	defer server.Close()

	client := &SoulseekClient{
		client:          server.Client(),
		apiURL:          server.URL,
		downloadsDir:    downloadsDir,
		peerConnectWait: 2 * time.Second,
		downloadWait:    2 * time.Second,
		pollInterval:    10 * time.Millisecond,
	}
	got, err := client.waitForTransfer(context.Background(), username, slskFile{
		Username:   username,
		RemotePath: remotePath,
		Size:       size,
	}, nil)
	if err != nil {
		t.Fatalf("waitForTransfer: %v", err)
	}
	if filepath.Base(got) != "01 Track.flac" {
		t.Fatalf("waitForTransfer returned %q, want the downloaded file", got)
	}
}

// TestLocateFileAcceptsSlskdCollisionSuffix covers slskd renaming a moved file
// to "<stem>_<ticks><ext>" when the downloads folder already has that name.
func TestLocateFileAcceptsSlskdCollisionSuffix(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "VA - 90s Club Hits")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	moved := filepath.Join(nested, "10 - Dr. Alban - It's My Life_639333736010558371.flac")
	if err := os.WriteFile(moved, []byte("data"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Unrelated suffix with a different size must not match.
	wrong := filepath.Join(nested, "10 - Dr. Alban - It's My Life_639333736010558372.flac")
	if err := os.WriteFile(wrong, []byte("other-size"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	client := &SoulseekClient{downloadsDir: dir}
	got, err := client.locateFile("10 - Dr. Alban - It's My Life.flac", 4)
	if err != nil {
		t.Fatalf("locateFile: %v", err)
	}
	if got != moved {
		t.Fatalf("locateFile returned %q, want %q", got, moved)
	}
}
