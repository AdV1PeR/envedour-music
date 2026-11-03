package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"envedour-music/downloader"
	"envedour-music/spotify"

	"github.com/joho/godotenv"
	"gopkg.in/telebot.v3"
)

func main() {
	// Load .env file if it exists
	_ = godotenv.Load()

	token := os.Getenv("TELEGRAM_BOT_TOKEN")
	if token == "" {
		log.Fatal("TELEGRAM_BOT_TOKEN is not set")
	}

	apiURL := strings.TrimRight(strings.TrimSpace(os.Getenv("TELEGRAM_API_URL")), "/")
	if apiURL != "" {
		log.Printf("Using local Telegram Bot API: %s", apiURL)
	}

	pref := telebot.Settings{
		Token:  token,
		URL:    apiURL, // Empty string means the default api.telegram.org endpoint
		Poller: &telebot.LongPoller{Timeout: 10 * time.Second},
	}

	b, err := telebot.NewBot(pref)
	if err != nil {
		log.Fatal(err)
	}

	spotifyClient := spotify.NewSpotifyClient()

	b.Handle("/start", func(c telebot.Context) error {
		return c.Send("Send me a track link from Spotify, Apple Music, Deezer, YouTube, SoundCloud, Yandex Music and more — or type a query to search.")
	})

	// Handle Text (Link or Search)
	b.Handle(telebot.OnText, func(c telebot.Context) error {
		msg := strings.TrimSpace(c.Text())
		if msg == "" {
			return nil
		}

		// Links from streaming services go to the download flow.
		if strings.Contains(msg, "open.spotify.com/track/") {
			return handleLink(c, b, spotifyClient, msg)
		}
		if link := firstURL(msg); link != "" {
			if isYouTubeURL(link) {
				return handleYouTubeLink(c, b, link)
			}
			return handleOtherLink(c, b, spotifyClient, link)
		}
		return handleSearch(c, b, spotifyClient, msg)
	})

	// Handle Callbacks
	b.Handle(telebot.OnCallback, func(c telebot.Context) error {
		// Always respond to stop the spinner
		defer c.Respond()

		data := strings.TrimSpace(c.Data())
		parts := strings.Split(data, "|")
		if len(parts) < 2 {
			log.Printf("Invalid callback data: %s", data)
			return nil
		}
		action := parts[0]
		id := parts[1]

		switch action {
		case "sel":
			return handleSelectCallback(c, b, spotifyClient, id)
		case "dl":
			return handleDownloadCallback(c, b, spotifyClient, id)
		case "pre":
			return handlePreviewCallback(c, b, spotifyClient, id)
		case "page":
			return handlePageCallback(c, b, spotifyClient, id)
		case "yts":
			return handleYouTubeSearchCallback(c, b, spotifyClient, id)
		case "ytp":
			return handleYouTubePickCallback(c, b, id)
		default:
			log.Printf("Unknown callback action: %s", action)
		}
		return nil
	})

	fmt.Println("Bot started...")
	b.Start()
}

// Simple in-memory store for user queries (ChatID -> Query). telebot handles
// updates concurrently, so the map needs a mutex. Entries expire so the map
// cannot grow without bound on a long-running box.
const userQueryTTL = 30 * time.Minute

type queryEntry struct {
	query string
	at    time.Time
}

var (
	userQueries   = make(map[int64]queryEntry)
	userQueriesMu sync.RWMutex
)

func setUserQuery(chatID int64, query string) {
	now := time.Now()
	userQueriesMu.Lock()
	userQueries[chatID] = queryEntry{query: query, at: now}
	// Sweep expired entries on insert; the map stays small, O(n) is fine.
	for id, e := range userQueries {
		if now.Sub(e.at) > userQueryTTL {
			delete(userQueries, id)
		}
	}
	userQueriesMu.Unlock()
}

func getUserQuery(chatID int64) (string, bool) {
	userQueriesMu.RLock()
	entry, ok := userQueries[chatID]
	userQueriesMu.RUnlock()
	if !ok || time.Since(entry.at) > userQueryTTL {
		return "", false
	}
	return entry.query, true
}

// dlSem bounds heavy download pipelines (Soulseek/YouTube + ffmpeg). Two run
// concurrently: each peaks at ~300-400 MB (yt-dlp + deno + ffmpeg), which
// fits the 4 GB SBC, while CPU stays capped by CPUQuota=30%. Extra requests
// wait in a visible queue instead of racing ffmpeg against ffmpeg.
var dlSem = make(chan struct{}, 2)

func handleSearch(c telebot.Context, b *telebot.Bot, sc *spotify.SpotifyClient, query string) error {
	setUserQuery(c.Chat().ID, query)
	return showSearchResults(c, b, sc, query, 0)
}

func showSearchResults(c telebot.Context, b *telebot.Bot, sc *spotify.SpotifyClient, query string, offset int) error {
	if offset < 0 {
		offset = 0
	}
	results, err := sc.Search(query, offset)
	if err != nil {
		return c.Send(fmt.Sprintf("❌ Search failed: %v", err))
	}

	if len(results) == 0 {
		return c.Send("No results found.")
	}

	menu := &telebot.ReplyMarkup{}
	var rows []telebot.Row

	for _, r := range results {
		label := fmt.Sprintf("%s - %s", r.Artists, r.Name)
		btn := menu.Data(label, "sel|"+r.ID)
		rows = append(rows, menu.Row(btn))
	}

	// Pagination buttons
	var navBtns []telebot.Btn
	if offset > 0 {
		prev := offset - 10
		if prev < 0 {
			prev = 0
		}
		navBtns = append(navBtns, menu.Data("⬅️ Prev", fmt.Sprintf("page|%d", prev)))
	}
	navBtns = append(navBtns, menu.Data("➡️ Next", fmt.Sprintf("page|%d", offset+10)))
	rows = append(rows, menu.Row(navBtns...))

	menu.Inline(rows...)

	msgText := fmt.Sprintf("🔎 Results for: %s (Page %d)", query, (offset/10)+1)

	// If it's a callback, edit the existing message
	if c.Callback() != nil {
		return c.Edit(msgText, menu)
	}
	return c.Send(msgText, menu)
}

func handlePageCallback(c telebot.Context, b *telebot.Bot, sc *spotify.SpotifyClient, offsetStr string) error {
	offset, err := strconv.Atoi(offsetStr)
	if err != nil || offset < 0 {
		offset = 0
	}
	query, ok := getUserQuery(c.Chat().ID)
	if !ok {
		return c.Respond(&telebot.CallbackResponse{Text: "Session expired, please search again."})
	}
	return showSearchResults(c, b, sc, query, offset)
}

func handleSelectCallback(c telebot.Context, b *telebot.Bot, sc *spotify.SpotifyClient, trackID string) error {
	log.Printf("Handling selection for: %s", trackID)
	menu := &telebot.ReplyMarkup{}
	btnDl := menu.Data("⬇️ Download", "dl|"+trackID)
	btnPre := menu.Data("▶️ Preview", "pre|"+trackID)
	btnYt := menu.Data("🎧 YouTube", "yts|"+trackID)

	menu.Inline(menu.Row(btnDl, btnPre), menu.Row(btnYt))

	if err := c.Edit("Select an action:", menu); err != nil {
		log.Printf("Error editing message: %v", err)
		return err
	}
	return nil
}

func handlePreviewCallback(c telebot.Context, b *telebot.Bot, sc *spotify.SpotifyClient, trackID string) error {
	url, err := sc.GetPreviewURL(trackID)
	if err != nil || strings.TrimSpace(url) == "" {
		return c.Respond(&telebot.CallbackResponse{Text: "Preview unavailable"})
	}

	audio := &telebot.Audio{File: telebot.FromURL(url), Title: "Preview"}
	return c.Send(audio)
}

func handleDownloadCallback(c telebot.Context, b *telebot.Bot, sc *spotify.SpotifyClient, trackID string) error {
	_ = c.Respond(&telebot.CallbackResponse{Text: "Starting download..."})
	// The menu has served its purpose; the download flow posts its own status.
	_ = b.Delete(c.Message())
	return handleLink(c, b, sc, "https://open.spotify.com/track/"+trackID)
}

func handleLink(c telebot.Context, b *telebot.Bot, spotifyClient *spotify.SpotifyClient, spotifyURL string) error {
	statusMsg, err := b.Send(c.Chat(), "🔍 Searching metadata...")
	if err != nil {
		return err
	}

	// 1. Get Spotify metadata
	meta, err := spotifyClient.GetMetadata(spotifyURL)
	if err != nil {
		_, _ = b.Edit(statusMsg, fmt.Sprintf("❌ Error getting metadata: %v", err))
		return err
	}

	return downloadAndSend(c, b, spotifyClient, statusMsg, meta)
}

// downloadAndSend is the shared pipeline: metadata in `meta` (keys artists,
// name, id, cover_url, duration-ms) → download chain → tagging → upload.
// One heavy pipeline runs at a time; everything else waits here.
func downloadAndSend(c telebot.Context, b *telebot.Bot, spotifyClient *spotify.SpotifyClient, statusMsg *telebot.Message, meta map[string]interface{}) error {
	artist := stringFromMap(meta, "artists")
	title := stringFromMap(meta, "name")
	trackID := stringFromMap(meta, "id")
	coverURL := stringFromMap(meta, "cover_url")

	if title == "" {
		err := fmt.Errorf("track has no title")
		_, _ = b.Edit(statusMsg, "❌ Error getting metadata: "+err.Error())
		return err
	}
	if artist == "" {
		artist = "Unknown artist"
	}
	if title == "" {
		title = "Unknown track"
	}

	durationSec := 0
	if ms, ok := meta["duration"].(float64); ok && ms > 0 {
		durationSec = int(ms / 1000)
	}

	// The GraphQL response sometimes comes back without the artist or the
	// duration; without them the download filters cannot tell a full track
	// from a 30-second TV rip, so backfill both from the gid endpoint. Only
	// possible for tracks with a Spotify id (links from other services skip
	// this: song.link already provides complete metadata).
	if trackID != "" && (artist == "Unknown artist" || durationSec == 0) {
		if facts, err := spotifyClient.GetTrackFacts(trackID); err == nil {
			if artist == "Unknown artist" && facts.Artist != "" {
				artist = facts.Artist
				log.Printf("Artist backfilled from gid metadata for %s: %s", trackID, artist)
			}
			if durationSec == 0 && facts.DurationMs > 0 {
				durationSec = int(facts.DurationMs / 1000)
				log.Printf("Duration backfilled from gid metadata for %s: %ds", trackID, durationSec)
			}
		} else {
			log.Printf("gid metadata backfill failed for %s: %v", trackID, err)
		}
	}

	infoText := fmt.Sprintf("🎵 Found: %s - %s\n⏳ Searching for a download source...", artist, title)
	_, _ = b.Edit(statusMsg, infoText)

	// A download slot may be busy with another request: show a real queue
	// state instead of letting the stale status message hang.
	select {
	case dlSem <- struct{}{}:
	default:
		_, _ = b.Edit(statusMsg, fmt.Sprintf("🎵 Found: %s - %s\n⏳ Все конвейеры скачивания заняты — жду очереди...", artist, title))
		dlSem <- struct{}{}
	}
	defer func() { <-dlSem }()

	tmpDir, err := newTempDir()
	if err != nil {
		_, _ = b.Edit(statusMsg, fmt.Sprintf("❌ Error creating temp directory: %v", err))
		return err
	}
	defer os.RemoveAll(tmpDir)

	baseName := sanitizeFilename(fmt.Sprintf("%s - %s", artist, title))
	if baseName == "" {
		baseName = sanitizeFilename(title)
	}
	if baseName == "" {
		baseName = fmt.Sprintf("track-%s", trackID)
	}

	req := trackRequest{
		Artist:      artist,
		Title:       title,
		SpotifyID:   trackID,
		DurationSec: durationSec,
	}

	// 2. Download from the first working source: Soulseek (lossless) and
	// finally YouTube (MP3 320).
	_, _ = b.Edit(statusMsg, "⬇️ Searching for a download source...")
	audioPath, err := downloadFromChain(req, filepath.Join(tmpDir, baseName), func(text string) {
		_, _ = b.Edit(statusMsg, text)
	})
	if err != nil {
		return offerYouTubePicker(c, b, statusMsg, artist, title, durationSec, err)
	}
	// 3. Embed the Spotify artist, title and cover art into the file before
	// uploading, so the message and the saved file both carry correct tags.
	coverPath := ""
	if coverURL != "" {
		coverName := filepath.Join(tmpDir, "cover.jpg")
		if err := downloadFile(coverURL, coverName); err == nil {
			coverPath = coverName
		} else {
			log.Printf("Cover download failed: %v", err)
		}
	}
	audioPath = embedAudioMetadata(audioPath, artist, title, coverPath)
	return uploadAudio(c, b, statusMsg, audioPath, baseName+strings.ToLower(filepath.Ext(audioPath)), artist, title, coverPath)
}

// newTempDir keeps temp files off tmpfs: on Armbian /tmp is RAM-backed, and a
// FLAC download plus ffmpeg transcode would consume physical memory twice.
func newTempDir() (string, error) {
	tmpBase := strings.TrimSpace(os.Getenv("ENVEDOUR_TMPDIR"))
	if tmpBase == "" {
		tmpBase = "/var/tmp"
	}
	if err := os.MkdirAll(tmpBase, 0755); err != nil {
		return "", err
	}
	return os.MkdirTemp(tmpBase, "envedour-music-*")
}

// uploadAudio sends the finished file to Telegram with all metadata and the
// cover thumbnail, falling back to MP3 320 kbps when the upload is rejected.
func uploadAudio(c telebot.Context, b *telebot.Bot, statusMsg *telebot.Message, audioPath, fileName, artist, title, coverPath string) error {
	// Telegram cannot parse the duration of a FLAC container server-side and
	// shows "-:--" until the user saves the file, so the probed length is sent
	// explicitly.
	audioDuration, _ := probeAudioDurationSec(audioPath)

	stat, err := os.Stat(audioPath)
	if err != nil || stat.Size() == 0 {
		err := fmt.Errorf("downloaded file is empty")
		_, _ = b.Edit(statusMsg, "❌ Download failed: "+err.Error())
		return err
	}
	if maxBytes := envInt64("TELEGRAM_MAX_UPLOAD_MB", 2000) * 1024 * 1024; maxBytes > 0 && stat.Size() > maxBytes {
		err := fmt.Errorf("file is %s, limit is %s", humanSize(stat.Size()), humanSize(maxBytes))
		_, _ = b.Edit(statusMsg, "❌ File is too large to upload: "+err.Error())
		return err
	}

	_, _ = b.Edit(statusMsg, fmt.Sprintf("⬆️ Uploading %s...", humanSize(stat.Size())))

	audio := &telebot.Audio{
		File:      telebot.FromDisk(audioPath),
		Duration:  audioDuration,
		Title:     title,
		Performer: artist,
		FileName:  fileName,
		MIME:      mimeByExtension(audioPath),
	}

	if coverPath != "" {
		if thumb := makeCoverThumbnail(coverPath, filepath.Dir(audioPath)); thumb != "" {
			audio.Thumbnail = &telebot.Photo{File: telebot.FromDisk(thumb)}
		}
	}

	if err := c.Send(audio); err != nil {
		// Telegram may reject FLAC as an audio file or refuse oversized uploads.
		// In either case, try converting to MP3 320 kbps so the user still
		// receives the track. Explain the --local Bot API requirement when the
		// error is size-related.
		if envBool("FALLBACK_TO_MP3", true) {
			mp3Path := strings.TrimSuffix(audioPath, filepath.Ext(audioPath)) + ".mp3"
			_, _ = b.Edit(statusMsg, "⚠️ FLAC не принят Telegram. Конвертирую в MP3 320 kbps...")
			if convertErr := convertToMP3(audioPath, mp3Path); convertErr == nil {
				defer os.Remove(mp3Path)
				mp3Audio := &telebot.Audio{
					File:      telebot.FromDisk(mp3Path),
					Duration:  audioDuration,
					Title:     title,
					Performer: artist,
					FileName:  strings.TrimSuffix(fileName, filepath.Ext(fileName)) + ".mp3",
					MIME:      "audio/mpeg",
				}
				mp3Audio.Thumbnail = audio.Thumbnail
				if mp3Err := c.Send(mp3Audio); mp3Err == nil {
					return b.Delete(statusMsg)
				} else {
					log.Printf("MP3 fallback upload failed: %v", mp3Err)
				}
			} else {
				log.Printf("MP3 conversion failed: %v", convertErr)
			}
		}

		help := "❌ Upload failed: " + err.Error()
		if isEntityTooLarge(err) {
			help += "\n\nЗапустите локальный telegram-bot-api с флагом --local и каталогом --dir, " +
				"иначе лимит загрузки остаётся 50 МБ."
		}
		_, _ = b.Edit(statusMsg, help)
		return err
	}

	return b.Delete(statusMsg)
}

// ---- Links from other streaming services ----

var anyURLPattern = regexp.MustCompile(`https?://\S+`)

func firstURL(msg string) string {
	return strings.TrimSpace(anyURLPattern.FindString(msg))
}

func isYouTubeURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Host)
	for _, suffix := range []string{"youtube.com", "youtu.be", "youtube-nocookie.com"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

// handleOtherLink resolves a non-Spotify streaming link (Apple Music, Deezer,
// SoundCloud, Yandex Music, ...) through song.link and feeds the shared
// pipeline with the resolved metadata. When song.link fails, yt-dlp gets the
// URL directly — it supports SoundCloud, Bandcamp, Mixcloud and friends
// natively.
func handleOtherLink(c telebot.Context, b *telebot.Bot, spotifyClient *spotify.SpotifyClient, link string) error {
	statusMsg, err := b.Send(c.Chat(), "🔎 Resolving link via song.link...")
	if err != nil {
		return err
	}

	song, resolveErr := downloader.NewOdesliClient().ResolveSong(link)
	if resolveErr != nil {
		log.Printf("song.link resolution failed for %s: %v; falling back to yt-dlp", link, resolveErr)
		_ = b.Delete(statusMsg)
		return handleYouTubeLink(c, b, link)
	}
	if song.Type != "" && song.Type != "song" {
		_, _ = b.Edit(statusMsg, "ℹ️ Это не ссылка на отдельный трек — пришли, пожалуйста, ссылку на конкретную песню.")
		return nil
	}

	meta := map[string]interface{}{
		"artists":   song.Artist,
		"name":      song.Title,
		"cover_url": song.ThumbnailURL,
	}
	if song.DurationMs > 0 {
		meta["duration"] = float64(song.DurationMs)
	}
	return downloadAndSend(c, b, spotifyClient, statusMsg, meta)
}

// handleYouTubeLink downloads the exact YouTube/YouTube Music media the user
// linked — no search, no duration validation: the user picked the video.
// Tags come from the file's own metadata, the cover from the page thumbnail.
func handleYouTubeLink(c telebot.Context, b *telebot.Bot, link string) error {
	statusMsg, err := b.Send(c.Chat(), "⬇️ Downloading from YouTube...")
	if err != nil {
		return err
	}

	// Probe the page title for the output file name; errors are not fatal —
	// the tags are re-read from the file after the download.
	probeTitle, uploader, _, _ := downloader.NewYouTubeDownloaderFromEnv().ProbeTitle(link)
	return downloadYouTubeVideo(c, b, statusMsg, link, "", "",
		uploader, probeTitle)
}

// downloadYouTubeVideo fetches the exact YouTube media and uploads it. The
// artist/title arguments carry preferred metadata (Spotify for picked
// candidates, empty for direct links); the fallbacks apply when neither the
// arguments nor the file's own tags provide values.
func downloadYouTubeVideo(c telebot.Context, b *telebot.Bot, statusMsg *telebot.Message, link, artist, title, fallbackArtist, fallbackTitle string) error {
	yt := downloader.NewYouTubeDownloaderFromEnv()

	baseName := sanitizeFilename(joinNonEmpty(" - ", artist, title))
	if baseName == "" {
		baseName = sanitizeFilename(joinNonEmpty(" - ", fallbackArtist, fallbackTitle))
	}
	if baseName == "" {
		baseName = "youtube"
	}

	// Download slots are shared with the other link handlers; if both are
	// busy, wait in the queue with a visible status.
	select {
	case dlSem <- struct{}{}:
	default:
		_, _ = b.Edit(statusMsg, "⏳ Все конвейеры скачивания заняты — жду очереди...", &telebot.ReplyMarkup{})
		dlSem <- struct{}{}
	}
	defer func() { <-dlSem }()

	tmpDir, err := newTempDir()
	if err != nil {
		_, _ = b.Edit(statusMsg, fmt.Sprintf("❌ Error creating temp directory: %v", err))
		return err
	}
	defer os.RemoveAll(tmpDir)

	mp3Path, thumbPath, err := yt.DownloadURL(link, filepath.Join(tmpDir, baseName))
	if err != nil {
		_, _ = b.Edit(statusMsg, "❌ Download failed: "+err.Error())
		return err
	}

	fileArtist, fileTitle := probeAudioTags(mp3Path)
	if title != "" {
		fileTitle = title
	}
	if artist != "" {
		fileArtist = artist
	}
	if fileTitle == "" {
		fileTitle = fallbackTitle
	}
	if fileArtist == "" {
		fileArtist = fallbackArtist
	}
	if fileTitle == "" {
		fileTitle = "Unknown track"
	}
	if fileArtist == "" {
		fileArtist = "Unknown artist"
	}

	mp3Path = embedAudioMetadata(mp3Path, fileArtist, fileTitle, thumbPath)
	return uploadAudio(c, b, statusMsg, mp3Path, baseName+".mp3", fileArtist, fileTitle, thumbPath)
}

// ---- Interactive YouTube picker ----

type ytPickerState struct {
	Artist      string
	Title       string
	DurationSec int
	Candidates  []downloader.YTCandidate
	CreatedAt   time.Time
}

const ytPickerTTL = 15 * time.Minute

var (
	ytPickers   = make(map[int64]*ytPickerState)
	ytPickersMu sync.Mutex
)

func setYTPicker(chatID int64, state *ytPickerState) {
	ytPickersMu.Lock()
	defer ytPickersMu.Unlock()
	for id, s := range ytPickers {
		if time.Since(s.CreatedAt) > ytPickerTTL {
			delete(ytPickers, id)
		}
	}
	ytPickers[chatID] = state
}

func getYTPicker(chatID int64) (*ytPickerState, bool) {
	ytPickersMu.Lock()
	defer ytPickersMu.Unlock()
	state, ok := ytPickers[chatID]
	if !ok || time.Since(state.CreatedAt) > ytPickerTTL {
		return nil, false
	}
	return state, true
}

func ytPickerButtons(menu *telebot.ReplyMarkup, candidates []downloader.YTCandidate) []telebot.Row {
	var rows []telebot.Row
	limit := len(candidates)
	if limit > 6 {
		limit = 6
	}
	for i := 0; i < limit; i++ {
		cand := candidates[i]
		label := truncateRunes(cand.Title, 48)
		if cand.DurationSec > 0 {
			label = fmt.Sprintf("%s (%d:%02d)", label, cand.DurationSec/60, cand.DurationSec%60)
		}
		rows = append(rows, menu.Row(menu.Data(label, fmt.Sprintf("ytp|%d", i))))
	}
	return rows
}

// handleYouTubeSearchCallback runs the interactive YouTube search for a track
// chosen in the Spotify search flow.
func handleYouTubeSearchCallback(c telebot.Context, b *telebot.Bot, sc *spotify.SpotifyClient, trackID string) error {
	_ = c.Respond(&telebot.CallbackResponse{Text: "Searching YouTube..."})

	meta, err := sc.GetMetadata("https://open.spotify.com/track/" + trackID)
	if err != nil {
		_, _ = b.Edit(c.Message(), "❌ Error getting metadata: "+err.Error())
		return err
	}
	artist := stringFromMap(meta, "artists")
	title := stringFromMap(meta, "name")
	durationSec := 0
	if ms, ok := meta["duration"].(float64); ok && ms > 0 {
		durationSec = int(ms / 1000)
	}
	if artist == "" || durationSec == 0 {
		if facts, factsErr := sc.GetTrackFacts(trackID); factsErr == nil {
			if artist == "" {
				artist = facts.Artist
			}
			if durationSec == 0 {
				durationSec = int(facts.DurationMs / 1000)
			}
		}
	}
	if artist == "" {
		artist = "Unknown artist"
	}
	if title == "" {
		title = "Unknown track"
	}
	return showYTPicker(c, b, artist, title, durationSec)
}

// showYTPicker searches YouTube and replaces the message with candidate
// buttons.
func showYTPicker(c telebot.Context, b *telebot.Bot, artist, title string, durationSec int) error {
	cands, err := downloader.NewYouTubeDownloaderFromEnv().SearchCandidates(joinNonEmpty(" ", artist, title), 8)
	if err != nil || len(cands) == 0 {
		text := fmt.Sprintf("🎧 YouTube ничего не нашёл для %s - %s", artist, title)
		if err != nil {
			text += ": " + err.Error()
		}
		_, _ = b.Edit(c.Message(), text)
		return nil
	}

	menu := &telebot.ReplyMarkup{}
	menu.Inline(ytPickerButtons(menu, cands)...)
	setYTPicker(c.Chat().ID, &ytPickerState{
		Artist: artist, Title: title, DurationSec: durationSec, Candidates: cands, CreatedAt: time.Now(),
	})

	_, _ = b.Edit(c.Message(), fmt.Sprintf("🎧 Варианты YouTube для %s - %s:", artist, title), menu)
	return nil
}

// handleYouTubePickCallback downloads the exact candidate the user picked.
func handleYouTubePickCallback(c telebot.Context, b *telebot.Bot, indexStr string) error {
	state, ok := getYTPicker(c.Chat().ID)
	if !ok {
		return c.Respond(&telebot.CallbackResponse{Text: "Выбор устарел — запусти поиск YouTube заново."})
	}
	idx, err := strconv.Atoi(indexStr)
	if err != nil || idx < 0 || idx >= len(state.Candidates) {
		return c.Respond(&telebot.CallbackResponse{Text: "Неверный вариант."})
	}
	_ = c.Respond(&telebot.CallbackResponse{Text: "Downloading..."})

	cand := state.Candidates[idx]
	statusMsg := c.Message()
	_, _ = b.Edit(statusMsg,
		fmt.Sprintf("⬇️ Downloading from YouTube: %s...", truncateRunes(cand.Title, 60)),
		&telebot.ReplyMarkup{})

	link := "https://www.youtube.com/watch?v=" + cand.ID
	return downloadYouTubeVideo(c, b, statusMsg, link, state.Artist, state.Title, state.Artist, cand.Title)
}

// offerYouTubePicker turns a total download failure into a choice: the
// message gains YouTube candidate buttons when the search finds anything.
func offerYouTubePicker(c telebot.Context, b *telebot.Bot, statusMsg *telebot.Message, artist, title string, durationSec int, chainErr error) error {
	text := "❌ Download failed: " + chainErr.Error()

	cands, err := downloader.NewYouTubeDownloaderFromEnv().SearchCandidates(joinNonEmpty(" ", artist, title), 6)
	if err != nil || len(cands) == 0 {
		_, _ = b.Edit(statusMsg, text)
		return chainErr
	}

	menu := &telebot.ReplyMarkup{}
	menu.Inline(ytPickerButtons(menu, cands)...)
	setYTPicker(c.Chat().ID, &ytPickerState{
		Artist: artist, Title: title, DurationSec: durationSec, Candidates: cands, CreatedAt: time.Now(),
	})
	_, _ = b.Edit(statusMsg, text+"\n🎧 Или выбери вариант на YouTube:", menu)
	return chainErr
}

// joinNonEmpty concatenates the non-empty parts with sep.
func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return strings.Join(out, sep)
}

// probeAudioTags reads artist/title from the file's embedded tags.
func probeAudioTags(path string) (artist, title string) {
	out, err := exec.Command(ffprobeBin(), "-v", "error",
		"-show_entries", "format_tags=artist,title,album_artist", "-of", "json", path).Output()
	if err != nil {
		return "", ""
	}
	var parsed struct {
		Format struct {
			Tags map[string]string `json:"tags"`
		} `json:"format"`
	}
	if json.Unmarshal(out, &parsed) != nil {
		return "", ""
	}
	tags := parsed.Format.Tags
	find := func(names ...string) string {
		for _, name := range names {
			for key, value := range tags {
				if strings.EqualFold(key, name) && strings.TrimSpace(value) != "" {
					return strings.TrimSpace(value)
				}
			}
		}
		return ""
	}
	if value := find("artist", "album_artist"); value != "" {
		return value, find("title")
	}
	return "", find("title")
}

// ---- Download source chain ----

type trackRequest struct {
	Artist      string
	Title       string
	SpotifyID   string
	DurationSec int
}

type downloadSource struct {
	name     string
	download func(req trackRequest, outputBase string, status func(string)) (string, error)
}

// downloadFromChain tries every configured source in order and returns the
// path of the first file that downloads successfully and passes the duration
// check.
func downloadFromChain(req trackRequest, outputBase string, status func(string)) (string, error) {
	var failures []string
	for _, source := range downloadSources() {
		path, err := source.download(req, outputBase, status)
		if err == nil {
			if verr := validateAudioDuration(path, req.DurationSec); verr != nil {
				// Sources occasionally "succeed" with a 30-second preview, a
				// TV rip or an outright wrong track; drop the file and move on.
				log.Printf("Download source %s produced an invalid file: %v", source.name, verr)
				os.Remove(path)
				failures = append(failures, fmt.Sprintf("%s: %v", source.name, verr))
				continue
			}
			log.Printf("Downloaded via %s: %s", source.name, path)
			return path, nil
		}
		log.Printf("Download source %s failed: %v", source.name, err)
		failures = append(failures, fmt.Sprintf("%s: %v", source.name, err))
	}
	return "", fmt.Errorf("all download sources failed: %s", strings.Join(failures, " | "))
}

// downloadSources returns the ordered chain: Soulseek (lossless) and YouTube
// (availability fallback). Override with DOWNLOAD_SOURCES=soulseek,youtube or
// change the order via the same variable.
func downloadSources() []downloadSource {
	chain := []downloadSource{
		{"soulseek", downloadViaSoulseek},
		{"youtube", downloadViaYouTube},
	}

	raw := strings.TrimSpace(os.Getenv("DOWNLOAD_SOURCES"))
	if raw == "" {
		return chain
	}
	var sources []downloadSource
	for _, name := range strings.Split(raw, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		for _, source := range chain {
			if source.name == name {
				sources = append(sources, source)
				break
			}
		}
	}
	return sources
}

func downloadViaSoulseek(req trackRequest, outputBase string, status func(string)) (string, error) {
	client, err := downloader.NewSoulseekClientFromEnv()
	if err != nil {
		return "", err
	}
	status(fmt.Sprintf("🔍 Searching Soulseek: %s - %s...", req.Artist, req.Title))
	return client.DownloadTrack(downloader.SoulseekTrack{
		Artist:      req.Artist,
		Title:       req.Title,
		DurationSec: req.DurationSec,
	}, outputBase, status)
}

func downloadViaYouTube(req trackRequest, outputBase string, status func(string)) (string, error) {
	status(fmt.Sprintf("🎧 Falling back to YouTube (MP3 320): %s - %s...", req.Artist, req.Title))
	outputPath := outputBase + ".mp3"
	if err := downloader.NewYouTubeDownloaderFromEnv().Download(req.Artist, req.Title, req.DurationSec, outputPath); err != nil {
		return "", err
	}
	return outputPath, nil
}

func mimeByExtension(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".flac":
		return "audio/flac"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a", ".aac":
		return "audio/mp4"
	case ".ogg", ".opus":
		return "audio/ogg"
	default:
		return "application/octet-stream"
	}
}

func stringFromMap(data map[string]interface{}, key string) string {
	value, ok := data[key]
	if !ok || value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(fmt.Sprintf("%v", value))
}

func sanitizeFilename(name string) string {
	replacer := strings.NewReplacer(
		"/", "-", "\\", "-", ":", "-", "*", "-", "?", "-",
		"\"", "-", "<", "-", ">", "-", "|", "-",
	)
	name = replacer.Replace(name)
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, name)
	name = strings.Join(strings.Fields(name), " ")
	name = strings.Trim(name, " .")
	// Keep enough room for the extension and filesystem limits. Truncate on
	// a rune boundary so multi-byte titles never produce invalid UTF-8.
	return truncateRunes(name, 100)
}

// truncateRunes limits name to maxRunes without splitting a multi-byte rune.
func truncateRunes(name string, maxRunes int) string {
	runes := []rune(name)
	if len(runes) <= maxRunes {
		return name
	}
	return string(runes[:maxRunes])
}

func humanSize(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

func isEntityTooLarge(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "too large")
}

func convertToMP3(inputPath, outputPath string) error {
	cmd := exec.Command(ffmpegBin(), "-y", "-hide_banner", "-loglevel", "error",
		"-i", inputPath, "-vn", "-map", "0:a:0", "-c:a", "libmp3lame", "-b:a", "320k", outputPath)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(string(output)))
	}
	stat, err := os.Stat(outputPath)
	if err != nil {
		return err
	}
	if stat.Size() == 0 {
		return fmt.Errorf("ffmpeg produced an empty MP3")
	}
	return nil
}

func envInt64(name string, fallback int64) int64 {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed < 0 {
		return fallback
	}
	return parsed
}

func envBool(name string, fallback bool) bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	switch value {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func downloadFile(url, path string) error {
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cover download failed: HTTP %d", resp.StatusCode)
	}

	out, err := os.Create(path)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, io.LimitReader(resp.Body, 10<<20))
	return err
}

// ---- Downloaded-file duration validation ----

// durationToleranceSec is how far the downloaded file may deviate from the
// Spotify track length before it is considered a preview, a rip of the wrong
// edit or an entirely wrong track.
const durationToleranceSec = 15

// validateAudioDuration rejects files whose length does not match the expected
// track duration. Files with an unknown length pass: the per-source filters
// (size floors, search ranking, yt-dlp match-filter) still applied earlier.
func validateAudioDuration(path string, expectedSec int) error {
	got, err := probeAudioDurationSec(path)
	if err != nil || got <= 0 {
		return nil
	}
	return durationVerdict(got, expectedSec)
}

func durationVerdict(got, expectedSec int) error {
	if expectedSec > 0 {
		diff := got - expectedSec
		if diff < 0 {
			diff = -diff
		}
		if diff > durationToleranceSec {
			return fmt.Errorf("duration mismatch: file is %ds, expected ~%ds", got, expectedSec)
		}
		return nil
	}
	if got < 60 {
		return fmt.Errorf("file is only %ds long", got)
	}
	return nil
}

func ffprobeBin() string {
	if bin := strings.TrimSpace(os.Getenv("FFPROBE_BIN")); bin != "" {
		return bin
	}
	return "ffprobe"
}

func probeAudioDurationSec(path string) (int, error) {
	out, err := exec.Command(ffprobeBin(), "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path).Output()
	if err != nil {
		return 0, err
	}
	return parseFFprobeDuration(string(out))
}

func parseFFprobeDuration(output string) (int, error) {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(output), "\n", 2)[0])
	if line == "" || line == "N/A" {
		return 0, fmt.Errorf("no duration reported")
	}
	seconds, err := strconv.ParseFloat(line, 64)
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("invalid duration %q", line)
	}
	return int(seconds + 0.5), nil
}
