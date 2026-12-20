package main

import (
	"context"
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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"envedour-music/downloader"
	"envedour-music/spotify"

	"github.com/joho/godotenv"
	"gopkg.in/telebot.v3"
)

var spotifyClient = spotify.NewSpotifyClient()

func main() {
	// Load .env file if it exists
	_ = godotenv.Load()
	initAccessLists()
	// The limiter is rebuilt here (not only at package init) so QUEUE_MAX_WAIT
	// and DOWNLOAD_JOB_TIMEOUT from .env are honoured.
	dlLimiter = newDownloadLimiter(2, downloadJobTimeout()+2*time.Minute)
	startSlotWatchdog()
	sweepOrphanTempDirs()
	sweepSlskDownloads()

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

	b.Handle("/start", guarded(func(c telebot.Context) error {
		return c.Send("Привет! Пришли ссылку на трек или альбом (Spotify, Apple Music, Deezer, YouTube, SoundCloud, Яндекс Музыка и др.) или просто напиши название — поищу везде.\n\n/help — все команды.")
	}))

	// /find <query> — explicit universal search alias.
	b.Handle("/find", guarded(func(c telebot.Context) error {
		query := strings.TrimSpace(c.Message().Payload)
		if query == "" {
			return c.Send("Usage: /find <query> — универсальный поиск: Spotify + YouTube + SoundCloud.")
		}
		return handleSearch(c, b, spotifyClient, query)
	}))

	// /album <query> — find an album and download it as a ZIP or one track
	// per message.
	b.Handle("/album", guarded(func(c telebot.Context) error {
		return handleAlbumSearchCommand(c, b, strings.TrimSpace(c.Message().Payload))
	}))

	// /help — full command reference.
	b.Handle("/help", guarded(func(c telebot.Context) error {
		return c.Send(helpText)
	}))

	// /stop — cancel the caller's own running downloads in this chat (admins
	// included). Stopping everyone's jobs is the separate /stop_all command.
	b.Handle("/stop", guarded(func(c telebot.Context) error {
		return handleStop(c, b)
	}))

	// /stop_all — admin-only: cancel every active download across all users.
	b.Handle("/stop_all", guarded(func(c telebot.Context) error {
		return handleStopAll(c, b)
	}))

	// Inline mode: @SpotiFlac_Down_Bot <query> in any chat.
	b.Handle(telebot.OnQuery, guarded(func(c telebot.Context) error {
		return handleInlineQuery(c, b)
	}))
	b.Handle(telebot.OnInlineResult, guarded(func(c telebot.Context) error {
		return handleInlineChosen(c, b)
	}))

	// /yt <query> — platform search without any Spotify track involved.
	b.Handle("/yt", guarded(func(c telebot.Context) error {
		query := strings.TrimSpace(c.Message().Payload)
		if query == "" {
			return c.Send("Usage: /yt <query> — например: /yt код гиас")
		}
		if searchOnCooldown(c) {
			return c.Send("⏳ Подожди пару секунд между поисками.")
		}
		return showYTPicker(c, b, "", "", 0, query)
	}))

	// Handle Text (Link or Search)
	b.Handle(telebot.OnText, guarded(func(c telebot.Context) error {
		msg := strings.TrimSpace(c.Text())
		if msg == "" {
			return nil
		}

		// Slash commands are handled by their own handlers; an unknown one
		// must not fall through to a search for the literal "/foo".
		if strings.HasPrefix(msg, "/") {
			return c.Send("Неизвестная команда. /help — список команд.")
		}

		// Links from streaming services go to the download flow.
		if strings.Contains(msg, "open.spotify.com/track/") {
			return handleLink(c, b, spotifyClient, msg)
		}
		if link := firstURL(msg); link != "" {
			if isAlbumLink(link) {
				return handleAlbumLink(c, b, link)
			}
			if isYouTubeURL(link) {
				return handleYouTubeLink(c, b, link)
			}
			return handleOtherLink(c, b, spotifyClient, link)
		}
		return handleSearch(c, b, spotifyClient, msg)
	}))

	// Handle Callbacks
	b.Handle(telebot.OnCallback, guarded(func(c telebot.Context) error {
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
		rest := strings.Join(parts[1:], "|") // multi-field payloads (gen|idx)

		// Spotify ids are 22 base62 chars; everything else in callback data
		// is an index the handlers bounds-check themselves.
		if (action == "sel" || action == "dl" || action == "yts") && !spotifyIDRegex.MatchString(id) {
			return c.Respond(&telebot.CallbackResponse{Text: "Некорректный идентификатор."})
		}

		switch action {
		case "sel":
			return handleSelectCallback(c, b, spotifyClient, id)
		case "dl":
			return handleDownloadCallback(c, b, spotifyClient, id)
		case "pre":
			return handlePreviewCallback(c, b, spotifyClient, id)
		case "page":
			return handlePageCallback(c, b, rest)
		case "yts":
			return handleYouTubeSearchCallback(c, b, spotifyClient, id)
		case "ytp":
			return handleYouTubePickCallback(c, b, rest)
		case "fp":
			return handleFoundPickCallback(c, b, rest)
		case "albgo":
			return handleAlbumGoCallback(c, b, id)
		case "albzip":
			return handleAlbumDeliveryCallback(c, b, "zip", rest)
		case "albseq":
			return handleAlbumDeliveryCallback(c, b, "seq", rest)
		default:
			log.Printf("Unknown callback action: %s", action)
		}
		return nil
	}))

	fmt.Println("Bot started...")
	b.Start()
}

// sweepOrphanTempDirs removes download temp dirs left behind by a crash or an
// OOM kill (the per-request defer never runs in that case).
// sweepSlskDownloads removes harvested files older than SLSKD_KEEP_DAYS
// (default 7, 0 disables) so the shared folder does not grow forever.
func sweepSlskDownloads() {
	dir := strings.TrimSpace(os.Getenv("SLSKD_DOWNLOADS_DIR"))
	if dir == "" {
		return
	}
	keepDays := 7
	if raw := strings.TrimSpace(os.Getenv("SLSKD_KEEP_DAYS")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			keepDays = parsed
		}
	}
	if keepDays <= 0 {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -keepDays)
	for _, dirToSweep := range []string{dir, filepath.Join(filepath.Dir(dir), "slskd-incomplete")} {
		filepath.WalkDir(dirToSweep, func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return nil
			}
			if info, infoErr := entry.Info(); infoErr == nil && info.ModTime().Before(cutoff) {
				if rmErr := os.Remove(path); rmErr == nil {
					log.Printf("swept old slskd file %s", filepath.Base(path))
				}
			}
			return nil
		})
	}
}

func sweepOrphanTempDirs() {
	base := strings.TrimSpace(os.Getenv("ENVEDOUR_TMPDIR"))
	if base == "" {
		base = "/var/tmp"
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "envedour-music-") {
			continue
		}
		info, err := entry.Info()
		if err == nil && time.Since(info.ModTime()) > 24*time.Hour {
			os.RemoveAll(filepath.Join(base, entry.Name()))
			log.Printf("swept orphan temp dir %s", entry.Name())
		}
	}
}

// ---- Universal search ----

// foundTrack is one row of a universal search result. Kind "spotify" rows run
// the full download chain; "direct" rows download the exact media upload.
type foundTrack struct {
	Kind        string
	Platform    string
	ID          string
	Artist      string
	Title       string
	DurationSec int
	Duration    string // pre-formatted, Spotify rows only
	URL         string
	CoverURL    string
}

const (
	foundStoreTTL  = time.Hour
	searchCacheTTL = 10 * time.Minute
	rowsPerPage    = 8
	maxFoundTracks = 14
)

type foundStoreEntry struct {
	gen     int64
	query   string
	tracks  []foundTrack
	expires time.Time
}

type searchCacheEntry struct {
	tracks  []foundTrack
	expires time.Time
}

var (
	foundStore    = make(map[int64]foundStoreEntry)
	foundStoreMu  sync.Mutex
	searchCache   = make(map[string]searchCacheEntry)
	searchCacheMu sync.Mutex
)

var foundGen int64

// setFoundTracks stores results under a new generation: buttons rendered by
// an older search embed an older generation and stop resolving once a newer
// search overwrites the store — otherwise old-row taps download whatever now
// sits at that index.
func setFoundTracks(chatID int64, query string, tracks []foundTrack) int64 {
	foundStoreMu.Lock()
	defer foundStoreMu.Unlock()
	foundGen++
	for id, e := range foundStore {
		if time.Now().After(e.expires) {
			delete(foundStore, id)
		}
	}
	foundStore[chatID] = foundStoreEntry{
		gen: foundGen, query: query, tracks: tracks, expires: time.Now().Add(foundStoreTTL),
	}
	return foundGen
}

// getFoundTracks returns the stored results with the query and generation
// that produced them.
func getFoundTracks(chatID int64) ([]foundTrack, string, int64, bool) {
	foundStoreMu.Lock()
	defer foundStoreMu.Unlock()
	entry, ok := foundStore[chatID]
	if !ok || time.Now().After(entry.expires) {
		return nil, "", 0, false
	}
	return entry.tracks, entry.query, entry.gen, true
}

// universalSearch fans the query out to every source concurrently: the
// Spotify catalog (drives the full download chain) plus YouTube and
// SoundCloud flat searches (direct downloads). Results are merged, deduped
// and ordered by relevance. Identical queries are served from cache.
func universalSearch(sc *spotify.SpotifyClient, query string) ([]foundTrack, error) {
	cacheKey := strings.ToLower(strings.TrimSpace(query))
	searchCacheMu.Lock()
	if entry, ok := searchCache[cacheKey]; ok && time.Now().Before(entry.expires) {
		searchCacheMu.Unlock()
		return entry.tracks, nil
	}
	searchCacheMu.Unlock()

	var (
		wg          sync.WaitGroup
		spotifyMu   sync.Mutex
		spotifyRows []spotify.SearchResult
		spotifyErr  error
		directRows  []downloader.YTCandidate
		directErr   error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		rows, err := sc.Search(query, 0)
		spotifyMu.Lock()
		spotifyRows, spotifyErr = rows, err
		spotifyMu.Unlock()
	}()
	go func() {
		defer wg.Done()
		rows, err := downloader.NewYouTubeDownloaderFromEnv().SearchAllPlatforms(context.Background(), query, 6)
		spotifyMu.Lock()
		directRows, directErr = rows, err
		spotifyMu.Unlock()
	}()
	wg.Wait()

	if spotifyErr != nil {
		log.Printf("universal search: spotify failed: %v", spotifyErr)
	}
	if directErr != nil {
		log.Printf("universal search: youtube/soundcloud failed: %v", directErr)
	}
	if len(spotifyRows) == 0 && len(directRows) == 0 {
		return nil, fmt.Errorf("no results on any platform: %v / %v", spotifyErr, directErr)
	}

	tracks := mergeFoundTracks(queryTokenList(query), spotifyRows, directRows)
	if len(tracks) == 0 {
		return nil, fmt.Errorf("no usable results for %q", query)
	}

	searchCacheMu.Lock()
	for key, e := range searchCache {
		if time.Now().After(e.expires) {
			delete(searchCache, key)
		}
	}
	if len(searchCache) >= 200 { // hard cap: 4KB queries x 200 is bounded RAM
		for key := range searchCache {
			delete(searchCache, key)
			break
		}
	}
	searchCache[cacheKey] = searchCacheEntry{tracks: tracks, expires: time.Now().Add(searchCacheTTL)}
	searchCacheMu.Unlock()
	return tracks, nil
}

// mergeFoundTracks combines catalog rows and direct rows: Spotify first
// (equal scores favored — they run the lossless-capable chain), then direct
// rows by relevance. Cross-platform duplicates of the same upload are not
// deduped (they are different uploads), but identical platform entries are.
func mergeFoundTracks(queryTokens []string, spotifyRows []spotify.SearchResult, directRows []downloader.YTCandidate) []foundTrack {

	type scored struct {
		track foundTrack
		score int
	}
	var scoredRows []scored
	seen := make(map[string]bool)

	for _, r := range spotifyRows {
		track := foundTrack{
			Kind: "spotify", Platform: "spotify", ID: r.ID,
			Artist: r.Artists, Title: r.Name, Duration: r.Duration,
			CoverURL: r.CoverURL,
		}
		key := "spotify|" + strings.ToLower(r.ID)
		if seen[key] {
			continue
		}
		seen[key] = true
		score := tokenOverlap(queryTokens, track.Artist+" "+track.Title) + 2
		scoredRows = append(scoredRows, scored{track: track, score: score})
	}

	for _, cand := range directRows {
		track := foundTrack{
			Kind: "direct", Platform: cand.Platform, ID: cand.ID,
			Title: cand.Title, DurationSec: cand.DurationSec, URL: cand.URL,
		}
		key := cand.Platform + "|" + strings.ToLower(normalizeSearchKey(cand.Title)) + "|" + strconv.Itoa(cand.DurationSec)
		if seen[key] {
			continue
		}
		seen[key] = true
		score := tokenOverlap(queryTokens, cand.Title)
		scoredRows = append(scoredRows, scored{track: track, score: score})
	}

	sort.SliceStable(scoredRows, func(i, j int) bool { return scoredRows[i].score > scoredRows[j].score })
	tracks := make([]foundTrack, 0, len(scoredRows))
	for _, s := range scoredRows {
		if len(tracks) >= maxFoundTracks {
			break
		}
		tracks = append(tracks, s.track)
	}
	return tracks
}

// queryTokenList splits the query into significant lowercase tokens.
func queryTokenList(query string) []string {
	return strings.Fields(strings.ToLower(query))
}

// tokenOverlap counts how many query tokens appear in the text (substring
// match, so «гиас» covers «Гиаса»).
func tokenOverlap(queryTokens []string, text string) int {
	if len(queryTokens) == 0 {
		return 0
	}
	lower := strings.ToLower(text)
	score := 0
	for _, token := range queryTokens {
		if strings.Contains(lower, token) {
			score++
		}
	}
	return score
}

func normalizeSearchKey(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

var spotifyIDRegex = regexp.MustCompile(`^[A-Za-z0-9]{22}$`)

const helpText = `/help — эта справка

Ссылкой присылай:
• трек (Spotify, Apple Music, Deezer, YouTube, SoundCloud, Яндекс Музыка…) — скачаю лучший вариант: FLAC из Soulseek, иначе MP3 320 с YouTube
• альбом или плейлист — соберу трек-лист и предложу доставку: 📦 ZIP без сжатия или 📨 треки по очереди в чат

Команды:
/find <запрос> — универсальный поиск: Spotify + YouTube + SoundCloud одним списком
Инлайн: @SpotiFlac_Down_Bot <запрос> в любом чате — поиск и скачивание прямо туда
/yt <запрос> — поиск только по YouTube и SoundCloud (для треков, удалённых из стримингов)
/album <запрос> — найти альбом и скачать его целиком
/stop — остановить свои текущие загрузки в этом чате
/stop_all — остановить все загрузки (только для администратора)

В чате:
• [SP] — официальный каталог: открывает меню скачивания
• [YT] / [SC] — конкретная загрузка на площадке: качается одним тапом
• у каждого трека проставляются исполнитель, обложка и длительность`

// dlLimiter bounds heavy download pipelines (Soulseek/YouTube + ffmpeg). Two
// run concurrently: each peaks at ~300-400 MB (yt-dlp + deno + ffmpeg), which
// fits the 4 GB SBC, while CPU stays capped by CPUQuota=30%. Extra requests
// wait in a visible queue instead of racing ffmpeg against ffmpeg.
//
// The limiter is rebuilt in main() after .env is loaded so the configured
// timeouts apply; this default keeps tests and early calls working.
var dlLimiter = newDownloadLimiter(2, downloadJobTimeout()+2*time.Minute)

// acquireDownloadSlot takes one of the pipeline slots, showing a live queue
// wait (elapsed seconds) on the status message while both slots are busy. The
// wait is bounded by QUEUE_MAX_WAIT and aborted when ctx is cancelled.
// The returned release func is idempotent and must be called when the
// pipeline finishes (prefer defer).
func acquireDownloadSlot(ctx context.Context, b *telebot.Bot, status telebot.Editable, busyText string) (release func(), err error) {
	ticket, err := dlLimiter.acquire(ctx, b, status, busyText)
	if err != nil {
		return nil, err
	}
	return ticket.Release, nil
}

// userAllowed gates handlers when an allowlist is configured.
func userAllowed(c telebot.Context) bool {
	sender := c.Sender()
	if sender == nil {
		return false
	}
	// Admins are always allowed, even when ALLOWED_USER_IDS excludes them.
	if ownerUserIDs[sender.ID] {
		return true
	}
	if len(allowedUserIDs) == 0 {
		return true
	}
	return allowedUserIDs[sender.ID]
}

// searchRateLimit is the minimum interval between two searches from the same
// user. A public bot shares one Spotify/web-token identity, so one spammy
// user would otherwise get the whole house IP rate-limited.
const searchRateLimit = 5 * time.Second

var (
	lastSearchAt   = make(map[int64]time.Time)
	lastSearchAtMu sync.Mutex
)

func searchOnCooldown(c telebot.Context) bool {
	sender := c.Sender()
	if sender == nil {
		return false
	}
	lastSearchAtMu.Lock()
	defer lastSearchAtMu.Unlock()
	if wait := searchRateLimit - time.Since(lastSearchAt[sender.ID]); wait > 0 {
		return true
	}
	lastSearchAt[sender.ID] = time.Now()
	return false
}

// guarded wraps a handler with the allowlist check. When no allowlist is
// configured, it logs the sender id so the owner can discover their own id
// and fill ALLOWED_USER_IDS.
func guarded(h telebot.HandlerFunc) telebot.HandlerFunc {
	return func(c telebot.Context) error {
		sender := c.Sender()
		if len(allowedUserIDs) == 0 && sender != nil && !loggedSender[sender.ID] {
			log.Printf("update from user id %d (@%s) — add to ALLOWED_USER_IDS to restrict the bot", sender.ID, sender.Username)
			if len(loggedSender) >= loggedSenderCap {
				loggedSender = make(map[int64]bool) // bounded: re-announce on cap
			}
			loggedSender[sender.ID] = true
		}
		if !userAllowed(c) {
			return c.Send("⛔️ Бот приватный — доступ только для владельца.")
		}
		return h(c)
	}
}

// loggedSender remembers which ids were already announced in the log. A
// public bot can see many unique senders, so the map is capped.
var loggedSender = make(map[int64]bool)

const loggedSenderCap = 512

func handleSearch(c telebot.Context, b *telebot.Bot, sc *spotify.SpotifyClient, query string) error {
	if searchOnCooldown(c) {
		return c.Send("⏳ Подожди пару секунд между поисками — не хочу ловить бан по IP.")
	}
	return showUniversalResults(c, b, sc, query)
}

// showUniversalResults runs the universal search and renders one merged list:
// [SP] rows open the per-track menu, [YT]/[SC] rows download the exact upload
// with a single tap.
func showUniversalResults(c telebot.Context, b *telebot.Bot, sc *spotify.SpotifyClient, query string) error {
	progress, err := b.Send(c.Chat(), fmt.Sprintf("🔎 Ищу %q везде: Spotify, YouTube, SoundCloud...", query))
	if err != nil {
		return err
	}

	tracks, searchErr := universalSearch(sc, query)
	if searchErr != nil {
		_, _ = b.Edit(progress, fmt.Sprintf("❌ Ничего не нашлось по %q — ни на Spotify, ни на YouTube, ни на SoundCloud.", query))
		return searchErr
	}

	gen := setFoundTracks(c.Chat().ID, query, tracks)
	return renderFoundTracks(c, b, progress, query, gen, tracks, 0)
}

// renderFoundTracks draws one page of the stored results.
func renderFoundTracks(c telebot.Context, b *telebot.Bot, msg *telebot.Message, query string, gen int64, tracks []foundTrack, page int) error {
	menu := &telebot.ReplyMarkup{}
	var rows []telebot.Row

	start := page * rowsPerPage
	end := start + rowsPerPage
	if end > len(tracks) {
		end = len(tracks)
	}
	for i := start; i < end; i++ {
		track := tracks[i]
		label := fmt.Sprintf("[%s] %s", downloader.PlatformTag(track.Platform), truncateRunes(track.Title, 44))
		switch track.Kind {
		case "spotify":
			if track.Artist != "" {
				label = fmt.Sprintf("[SP] %s - %s", truncateRunes(track.Artist, 30), truncateRunes(track.Title, 30))
			}
			if track.Duration != "" && track.Duration != "0:00" {
				label += fmt.Sprintf(" (%s)", track.Duration)
			}
			rows = append(rows, menu.Row(menu.Data(label, "sel|"+track.ID)))
		default:
			if track.DurationSec > 0 {
				label += fmt.Sprintf(" (%d:%02d)", track.DurationSec/60, track.DurationSec%60)
			}
			rows = append(rows, menu.Row(menu.Data(label, fmt.Sprintf("fp|%d|%d", gen, i))))
		}
	}

	var navBtns []telebot.Btn
	if page > 0 {
		navBtns = append(navBtns, menu.Data("⬅️", fmt.Sprintf("page|%d|%d", gen, page-1)))
	}
	if end < len(tracks) {
		navBtns = append(navBtns, menu.Data("➡️", fmt.Sprintf("page|%d|%d", gen, page+1)))
	}
	if len(navBtns) > 0 {
		rows = append(rows, menu.Row(navBtns...))
	}
	menu.Inline(rows...)

	msgText := fmt.Sprintf("🔎 Результаты: %q (%d, стр. %d/%d)", query, len(tracks), page+1, (len(tracks)+rowsPerPage-1)/rowsPerPage)

	// Callbacks (pagination) edit the message they sit on; fresh searches edit
	// the progress message sent earlier.
	if c.Callback() != nil {
		return c.Edit(msgText, menu)
	}
	_, _ = b.Edit(msg, msgText, menu)
	return nil
}

func handlePageCallback(c telebot.Context, b *telebot.Bot, rest string) error {
	restParts := strings.SplitN(rest, "|", 2)
	if len(restParts) != 2 {
		return c.Respond(&telebot.CallbackResponse{Text: "Некорректные данные кнопки."})
	}
	gen, genErr := strconv.ParseInt(restParts[0], 10, 64)
	page, pageErr := strconv.Atoi(restParts[1])
	if genErr != nil || pageErr != nil || page < 0 {
		return c.Respond(&telebot.CallbackResponse{Text: "Некорректные данные кнопки."})
	}
	_ = c.Respond(&telebot.CallbackResponse{Text: "Страница…"})

	tracks, query, currentGen, ok := getFoundTracks(c.Chat().ID)
	if !ok {
		return c.Respond(&telebot.CallbackResponse{Text: "Результаты устарели — поищи заново."})
	}
	if gen != currentGen {
		return c.Respond(&telebot.CallbackResponse{Text: "ℹ️ Это список прошлого поиска — листай свежий список выше."})
	}
	return renderFoundTracks(c, b, c.Message(), query, gen, tracks, page)
}

func handleSelectCallback(c telebot.Context, b *telebot.Bot, sc *spotify.SpotifyClient, trackID string) error {
	log.Printf("Handling selection for: %s", trackID)
	menu := &telebot.ReplyMarkup{}
	btnDl := menu.Data("⬇️ Download", "dl|"+trackID)
	btnPre := menu.Data("▶️ Preview", "pre|"+trackID)
	btnYt := menu.Data("🔎 Найти версии", "yts|"+trackID)

	menu.Inline(menu.Row(btnDl, btnPre), menu.Row(btnYt))

	// Send a separate message: the universal results list above must stay
	// intact for other picks.
	_, _ = b.Send(c.Chat(), "Select an action:", menu)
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
	job := startJob(c, "track", statusMsg)
	defer job.finish()
	ctx := job.ctx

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

	tmpDir, err := newTempDir()
	if err != nil {
		_, _ = b.Edit(statusMsg, fmt.Sprintf("❌ Error creating temp directory: %v", err))
		return err
	}
	defer os.RemoveAll(tmpDir)

	req := trackRequest{
		Artist:      artist,
		Title:       title,
		SpotifyID:   trackID,
		DurationSec: durationSec,
	}

	// 2. Download phase: holds a pipeline slot. The slot is released before
	// the upload below — uploads take minutes on a tethered uplink and must
	// not starve other downloads.
	audioPath, coverPath, err := downloadTrackPhase(ctx, c, b, statusMsg, req, tmpDir, artist, title, coverURL)
	if err != nil {
		if isAbortError(err) {
			_, _ = b.Edit(statusMsg, downloadErrorText(err))
			return err
		}
		return offerYouTubePicker(c, b, statusMsg, artist, title, durationSec, err)
	}
	// 3. Upload — outside the semaphore.
	baseName := sanitizeFilename(fmt.Sprintf("%s - %s", artist, title))
	if baseName == "" {
		baseName = sanitizeFilename(title)
	}
	if baseName == "" {
		baseName = fmt.Sprintf("track-%s", trackID)
	}
	if err := uploadAudio(ctx, c, b, statusMsg, audioPath, baseName+strings.ToLower(filepath.Ext(audioPath)), artist, title, coverPath); err != nil {
		return err
	}
	return b.Delete(statusMsg)
}

// downloadTrackPhase runs the source chain and tags the result while holding
// a pipeline slot.
func downloadTrackPhase(ctx context.Context, c telebot.Context, b *telebot.Bot, status telebot.Editable, req trackRequest, tmpDir, artist, title, coverURL string) (audioPath, coverPath string, err error) {
	busyText := fmt.Sprintf("🎵 Found: %s - %s", artist, title)
	release, err := acquireDownloadSlot(ctx, b, status, busyText)
	if err != nil {
		return "", "", err
	}
	defer release()

	// The per-job timeout starts only after the slot is acquired, so queue
	// wait and work time are bounded independently.
	workCtx, cancel := context.WithTimeout(ctx, downloadJobTimeout())
	defer cancel()

	baseName := sanitizeFilename(fmt.Sprintf("%s - %s", artist, title))
	if baseName == "" {
		baseName = sanitizeFilename(title)
	}
	if baseName == "" {
		baseName = fmt.Sprintf("track-%s", req.SpotifyID)
	}

	// Sources, in order: Soulseek (lossless), then YouTube (MP3 320).
	_, _ = b.Edit(status, "⬇️ Searching for a download source...")
	audioPath, err = downloadFromChain(workCtx, req, filepath.Join(tmpDir, baseName), func(text string) {
		_, _ = b.Edit(status, text)
	})
	if err != nil {
		return "", "", err
	}
	// Embed the artist, title and cover art so the message and the saved file
	// both carry correct tags.
	if coverURL != "" {
		coverName := filepath.Join(tmpDir, "cover.jpg")
		if err := downloadFile(coverURL, coverName); err == nil {
			coverPath = coverName
		} else {
			log.Printf("Cover download failed: %v", err)
		}
	}
	audioPath = embedAudioMetadata(workCtx, audioPath, artist, title, coverPath)
	return audioPath, coverPath, nil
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

// ---- Telegram file_id cache: lets inline queries deliver instantly ----

type audioCacheEntry struct {
	FileID      string `json:"file_id"`
	Title       string `json:"title"`
	Performer   string `json:"performer"`
	DurationSec int    `json:"duration_sec"`
}

var (
	audioCache    = make(map[string]audioCacheEntry)
	audioCacheMu  sync.Mutex
	audioCacheErr = ""
)

func audioCachePath() string {
	base := strings.TrimSpace(os.Getenv("ENVEDOUR_TMPDIR"))
	if base == "" {
		base = "/var/tmp"
	}
	return filepath.Join(base, "envedour-music-audio-cache.json")
}

func audioCacheKey(artist, title string) string {
	return strings.ToLower(normalizeSearchKey(artist)) + "|" + strings.ToLower(normalizeSearchKey(title))
}

func loadAudioCache() {
	data, err := os.ReadFile(audioCachePath())
	if err != nil {
		return
	}
	var entries map[string]audioCacheEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		log.Printf("audio cache load failed: %v", err)
		return
	}
	audioCacheMu.Lock()
	audioCache = entries
	audioCacheMu.Unlock()
	log.Printf("audio cache loaded: %d tracks", len(entries))
}

func saveAudioCache() {
	data, err := json.MarshalIndent(audioCache, "", " ")
	if err != nil {
		return
	}
	if err := os.WriteFile(audioCachePath(), data, 0o644); err != nil {
		log.Printf("audio cache save failed: %v", err)
	}
}

func cachedAudioFileID(artist, title string) (audioCacheEntry, bool) {
	audioCacheMu.Lock()
	defer audioCacheMu.Unlock()
	entry, ok := audioCache[audioCacheKey(artist, title)]
	return entry, ok
}

func cacheAudioFileID(artist, title, fileID string, durationSec int) {
	if fileID == "" {
		return
	}
	audioCacheMu.Lock()
	audioCache[audioCacheKey(artist, title)] = audioCacheEntry{
		FileID: fileID, Title: title, Performer: artist, DurationSec: durationSec,
	}
	audioCacheMu.Unlock()
	saveAudioCache()
}

// uploadAudio sends the finished file to Telegram with all metadata and the
// cover thumbnail, falling back to MP3 320 kbps when the upload is rejected.
func uploadAudio(ctx context.Context, c telebot.Context, b *telebot.Bot, statusMsg *telebot.Message, audioPath, fileName, artist, title, coverPath string) error {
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

	// Bot.Send (not Context.Send) so we can read the delivered audio's
	// file_id and cache it for instant inline delivery later.
	sent, sendErr := b.Send(c.Chat(), audio)
	if sendErr != nil {
		// Telegram may reject FLAC as an audio file or refuse oversized uploads.
		// In either case, try converting to MP3 320 kbps so the user still
		// receives the track. Explain the --local Bot API requirement when the
		// error is size-related.
		if envBool("FALLBACK_TO_MP3", true) {
			mp3Path := strings.TrimSuffix(audioPath, filepath.Ext(audioPath)) + ".mp3"
			_, _ = b.Edit(statusMsg, "⚠️ FLAC не принят Telegram. Конвертирую в MP3 320 kbps...")
			if convertErr := convertToMP3(ctx, audioPath, mp3Path); convertErr == nil {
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
				mp3SentMsg, mp3SentErr := b.Send(c.Chat(), mp3Audio)
				if mp3SentErr != nil {
					log.Printf("MP3 fallback upload failed: %v", mp3SentErr)
				} else {
					if mp3SentMsg != nil && mp3SentMsg.Audio != nil && mp3SentMsg.Audio.File.FileID != "" {
						cacheAudioFileID(artist, title, mp3SentMsg.Audio.File.FileID, audioDuration)
					}
					return b.Delete(statusMsg)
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

	// Cache the delivered audio's file_id: inline queries can then deliver
	// this track instantly into any chat.
	if sent != nil && sent.Audio != nil && sent.Audio.File.FileID != "" {
		cacheAudioFileID(artist, title, sent.Audio.File.FileID, audioDuration)
	}
	return b.Delete(statusMsg)
}

// ---- Links from other streaming services ----

var anyURLPattern = regexp.MustCompile(`https?://\S+`)

func firstURL(msg string) string {
	return strings.TrimSpace(anyURLPattern.FindString(msg))
}

// isAlbumLink reports whether the link points at an album or playlist on a
// supported catalog (Spotify, Apple Music, Deezer).
func isAlbumLink(link string) bool {
	if entityType, _, err := downloader.SpotifyEntityID(link); err == nil {
		return entityType == "album" || entityType == "playlist"
	}
	if _, ok := downloader.ParseAppleAlbumID(link); ok {
		return true
	}
	if _, ok := downloader.ParseDeezerAlbumID(link); ok {
		return true
	}
	return false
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
	// Tags are read from the downloaded file itself; a separate title probe
	// would cost a full second yt-dlp extraction.
	return downloadYouTubeVideo(c, b, statusMsg, link, "", "", "", "")
}

// downloadYouTubeVideo fetches the exact YouTube media and uploads it. The
// artist/title arguments carry preferred metadata (Spotify for picked
// candidates, empty for direct links); the fallbacks apply when neither the
// arguments nor the file's own tags provide values.
func downloadYouTubeVideo(c telebot.Context, b *telebot.Bot, statusMsg *telebot.Message, link, artist, title, fallbackArtist, fallbackTitle string) error {
	job := startJob(c, "youtube", statusMsg)
	defer job.finish()
	ctx := job.ctx

	mp3Path, thumbPath, fileArtist, fileTitle, fileName, tmpDir, err := downloadYouTubePhase(ctx, b, statusMsg, link, artist, title, fallbackArtist, fallbackTitle)
	if err != nil {
		_, _ = b.Edit(statusMsg, downloadErrorText(err))
		return err
	}
	defer os.RemoveAll(tmpDir)
	if err := uploadAudio(ctx, c, b, statusMsg, mp3Path, fileName, fileArtist, fileTitle, thumbPath); err != nil {
		return err
	}
	return b.Delete(statusMsg)
}

// downloadYouTubePhase holds the pipeline slot for the extraction and tagging.
func downloadYouTubePhase(ctx context.Context, b *telebot.Bot, status telebot.Editable, link, artist, title, fallbackArtist, fallbackTitle string) (mp3Path, thumbPath, fileArtist, fileTitle, fileName, tmpDir string, err error) {
	yt := downloader.NewYouTubeDownloaderFromEnv()

	release, err := acquireDownloadSlot(ctx, b, status, "⬇️ Downloading from YouTube...")
	if err != nil {
		return "", "", "", "", "", "", err
	}
	defer release()

	workCtx, cancel := context.WithTimeout(ctx, downloadJobTimeout())
	defer cancel()

	tmpDir, err = newTempDir()
	if err != nil {
		return "", "", "", "", "", "", err
	}
	// NOTE: no RemoveAll here — the caller uploads the returned file and
	// cleans the directory up afterwards.

	mp3Path, thumbPath, err = yt.DownloadURL(workCtx, link, filepath.Join(tmpDir, "yt-audio"))
	if err != nil {
		return "", "", "", "", "", "", err
	}

	fileArtist, fileTitle = probeAudioTags(mp3Path)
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

	mp3Path = embedAudioMetadata(workCtx, mp3Path, fileArtist, fileTitle, thumbPath)
	fileName = sanitizeFilename(joinNonEmpty(" - ", fileArtist, fileTitle)) + ".mp3"
	if fileName == ".mp3" {
		fileName = "youtube.mp3"
	}
	return mp3Path, thumbPath, fileArtist, fileTitle, fileName, tmpDir, nil
}

// ---- Interactive YouTube picker ----

type ytPickerState struct {
	Gen         int64
	Artist      string
	Title       string
	DurationSec int
	Query       string // raw search text for query-based picks (/yt, empty Spotify search)
	Candidates  []downloader.YTCandidate
	CreatedAt   time.Time
}

const ytPickerTTL = 15 * time.Minute

var (
	ytPickers   = make(map[int64]*ytPickerState)
	ytPickersMu sync.Mutex
)

func setYTPicker(chatID int64, state *ytPickerState) int64 {
	ytPickersMu.Lock()
	defer ytPickersMu.Unlock()
	foundGen++
	state.Gen = foundGen
	for id, s := range ytPickers {
		if time.Since(s.CreatedAt) > ytPickerTTL {
			delete(ytPickers, id)
		}
	}
	ytPickers[chatID] = state
	return state.Gen
}

// getYTPicker returns the stored picker only when the generation matches —
// stale lists must not download whatever now sits at that index.
func getYTPicker(chatID int64, gen int64) (*ytPickerState, bool) {
	ytPickersMu.Lock()
	defer ytPickersMu.Unlock()
	state, ok := ytPickers[chatID]
	if !ok || time.Since(state.CreatedAt) > ytPickerTTL || state.Gen != gen {
		return nil, false
	}
	return state, true
}

func ytPickerButtons(menu *telebot.ReplyMarkup, gen int64, candidates []downloader.YTCandidate) []telebot.Row {
	var rows []telebot.Row
	limit := len(candidates)
	if limit > 6 {
		limit = 6
	}
	for i := 0; i < limit; i++ {
		cand := candidates[i]
		label := truncateRunes(cand.Title, 44)
		if cand.DurationSec > 0 {
			label = fmt.Sprintf("%s (%d:%02d)", label, cand.DurationSec/60, cand.DurationSec%60)
		}
		label = fmt.Sprintf("[%s] %s", downloader.PlatformTag(cand.Platform), label)
		rows = append(rows, menu.Row(menu.Data(label, fmt.Sprintf("ytp|%d|%d", gen, i))))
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
	return showYTPicker(c, b, artist, title, durationSec, "")
}

// showYTPicker searches YouTube and SoundCloud and replaces the message with
// candidate buttons. artist/title may be empty for raw-query searches (/yt).
func showYTPicker(c telebot.Context, b *telebot.Bot, artist, title string, durationSec int, query string) error {
	if query == "" {
		query = joinNonEmpty(" ", artist, title)
	}
	cands, err := downloader.NewYouTubeDownloaderFromEnv().SearchAllPlatforms(context.Background(), query, 8)
	if err != nil || len(cands) == 0 {
		text := fmt.Sprintf("🔎 Ничего не нашлось для %q", query)
		if err != nil {
			text += ": " + err.Error()
		}
		_, _ = b.Edit(c.Message(), text)
		return nil
	}

	menu := &telebot.ReplyMarkup{}
	gen := setYTPicker(c.Chat().ID, &ytPickerState{
		Artist: artist, Title: title, DurationSec: durationSec, Query: query, Candidates: cands, CreatedAt: time.Now(),
	})
	menu.Inline(ytPickerButtons(menu, gen, cands)...)

	_, _ = b.Edit(c.Message(), fmt.Sprintf("🔎 Варианты для %q (YouTube / SoundCloud):", query), menu)
	return nil
}

// handleYouTubePickCallback downloads the exact candidate the user picked.
func handleYouTubePickCallback(c telebot.Context, b *telebot.Bot, rest string) error {
	restParts := strings.SplitN(rest, "|", 2)
	if len(restParts) != 2 {
		return c.Respond(&telebot.CallbackResponse{Text: "Некорректные данные кнопки."})
	}
	gen, genErr := strconv.ParseInt(restParts[0], 10, 64)
	idxNum, idxErr := strconv.Atoi(restParts[1])
	if genErr != nil || idxErr != nil {
		return c.Respond(&telebot.CallbackResponse{Text: "Некорректные данные кнопки."})
	}
	state, ok := getYTPicker(c.Chat().ID, gen)
	if !ok {
		return c.Respond(&telebot.CallbackResponse{Text: "Выбор устарел — запусти поиск YouTube заново."})
	}
	if idxNum < 0 || idxNum >= len(state.Candidates) {
		return c.Respond(&telebot.CallbackResponse{Text: "Неверный вариант."})
	}
	_ = c.Respond(&telebot.CallbackResponse{Text: "Downloading..."})

	cand := state.Candidates[idxNum]
	statusMsg := c.Message()
	_, _ = b.Edit(statusMsg,
		fmt.Sprintf("⬇️ Downloading from YouTube: %s...", truncateRunes(cand.Title, 60)),
		&telebot.ReplyMarkup{})

	link := cand.URL
	if !strings.HasPrefix(link, "http://") && !strings.HasPrefix(link, "https://") {
		link = "https://www.youtube.com/watch?v=" + cand.ID
	}
	return downloadYouTubeVideo(c, b, statusMsg, link, state.Artist, state.Title, state.Artist, cand.Title)
}

// handleFoundPickCallback downloads a direct ([YT]/[SC]) row picked from a
// universal search. Spotify rows never land here — they go through sel|.
func handleFoundPickCallback(c telebot.Context, b *telebot.Bot, rest string) error {
	restParts := strings.SplitN(rest, "|", 2)
	if len(restParts) != 2 {
		return c.Respond(&telebot.CallbackResponse{Text: "Некорректные данные кнопки."})
	}
	gen, genErr := strconv.ParseInt(restParts[0], 10, 64)
	idx, idxErr := strconv.Atoi(restParts[1])
	if genErr != nil || idxErr != nil {
		return c.Respond(&telebot.CallbackResponse{Text: "Некорректные данные кнопки."})
	}

	tracks, _, currentGen, ok := getFoundTracks(c.Chat().ID)
	if !ok {
		return c.Respond(&telebot.CallbackResponse{Text: "Результаты устарели — поищи заново."})
	}
	if gen != currentGen {
		return c.Respond(&telebot.CallbackResponse{Text: "ℹ️ Это список прошлого поиска — тапни строку в свежем списке выше."})
	}
	if idx < 0 || idx >= len(tracks) {
		return c.Respond(&telebot.CallbackResponse{Text: "Неверный вариант."})
	}
	track := tracks[idx]
	if track.Kind != "direct" {
		return c.Respond(&telebot.CallbackResponse{Text: "Эта строка открывается своим меню."})
	}
	_ = c.Respond(&telebot.CallbackResponse{Text: "Downloading..."})

	statusMsg, err := b.Send(c.Chat(), fmt.Sprintf("⬇️ Downloading from %s: %s...",
		track.Platform, truncateRunes(track.Title, 60)))
	if err != nil {
		return err
	}
	link := track.URL
	if !strings.HasPrefix(link, "http://") && !strings.HasPrefix(link, "https://") {
		link = "https://www.youtube.com/watch?v=" + track.ID
	}
	return downloadYouTubeVideo(c, b, statusMsg, link, "", "", "", track.Title)
}

// offerYouTubePicker turns a total download failure into a choice: the
// message gains YouTube candidate buttons when the search finds anything.
func offerYouTubePicker(c telebot.Context, b *telebot.Bot, statusMsg *telebot.Message, artist, title string, durationSec int, chainErr error) error {
	text := "❌ Download failed: " + chainErr.Error()

	query := joinNonEmpty(" ", artist, title)
	if query == "" {
		query = title
	}
	cands, err := downloader.NewYouTubeDownloaderFromEnv().SearchAllPlatforms(context.Background(), query, 6)
	if err != nil || len(cands) == 0 {
		_, _ = b.Edit(statusMsg, text)
		return chainErr
	}

	menu := &telebot.ReplyMarkup{}
	gen := setYTPicker(c.Chat().ID, &ytPickerState{
		Artist: artist, Title: title, DurationSec: durationSec, Query: query, Candidates: cands, CreatedAt: time.Now(),
	})
	menu.Inline(ytPickerButtons(menu, gen, cands)...)
	_, _ = b.Edit(statusMsg, text+"\n🎧 Или выбери вариант на YouTube:", menu)
	return chainErr
}

// offerQuerySearch gives the user platform search buttons when Spotify has
// no results — the track may still exist on YouTube or SoundCloud.
func offerQuerySearch(c telebot.Context, b *telebot.Bot, query string) error {
	cands, err := downloader.NewYouTubeDownloaderFromEnv().SearchAllPlatforms(context.Background(), query, 6)
	if err != nil || len(cands) == 0 {
		text := fmt.Sprintf("No results found. 🔎 На YouTube/SoundCloud тоже ничего нет по %q.", query)
		return c.Send(text)
	}

	menu := &telebot.ReplyMarkup{}
	gen := setYTPicker(c.Chat().ID, &ytPickerState{
		Query: query, Candidates: cands, CreatedAt: time.Now(),
	})
	menu.Inline(ytPickerButtons(menu, gen, cands)...)
	_ = c.Send(fmt.Sprintf("🔎 Spotify не знает %q — вот что есть на YouTube/SoundCloud:", query), menu)
	return nil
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ffprobeBin(), "-v", "error",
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
	download func(ctx context.Context, req trackRequest, outputBase string, status func(string)) (string, error)
}

// downloadFromChain tries every configured source in order and returns the
// path of the first file that downloads successfully and passes the duration
// check.
func downloadFromChain(ctx context.Context, req trackRequest, outputBase string, status func(string)) (string, error) {
	var failures []string
	for _, source := range downloadSources() {
		if err := ctx.Err(); err != nil {
			os.Remove(outputBase)
			return "", err
		}
		path, err := source.download(ctx, req, outputBase, status)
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
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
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

func downloadViaSoulseek(ctx context.Context, req trackRequest, outputBase string, status func(string)) (string, error) {
	client, err := downloader.NewSoulseekClientFromEnv()
	if err != nil {
		return "", err
	}
	status(fmt.Sprintf("🔍 Searching Soulseek: %s - %s...", req.Artist, req.Title))
	return client.DownloadTrack(ctx, downloader.SoulseekTrack{
		Artist:      req.Artist,
		Title:       req.Title,
		DurationSec: req.DurationSec,
	}, outputBase, status)
}

func downloadViaYouTube(ctx context.Context, req trackRequest, outputBase string, status func(string)) (string, error) {
	status(fmt.Sprintf("🎧 Falling back to YouTube (MP3 320): %s - %s...", req.Artist, req.Title))
	outputPath := outputBase + ".mp3"
	if err := downloader.NewYouTubeDownloaderFromEnv().Download(ctx, req.Artist, req.Title, req.DurationSec, outputPath); err != nil {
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

func convertToMP3(ctx context.Context, inputPath, outputPath string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegBin(), "-y", "-hide_banner", "-loglevel", "error",
		"-i", inputPath, "-vn", "-map", "0:a:0", "-c:a", "libmp3lame", "-b:a", "320k", outputPath)
	if output, err := cmd.CombinedOutput(); err != nil {
		os.Remove(outputPath) // never leave a partial MP3 behind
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

// probeCache deduplicates ffprobe runs: the duration validator and the
// upload both probe the same file seconds apart.
var (
	probeCache   = make(map[string]probeCacheEntry)
	probeCacheMu sync.Mutex
)

type probeCacheEntry struct {
	seconds int
	expires time.Time
}

const probeCacheCap = 256

func probeAudioDurationSec(path string) (int, error) {
	probeCacheMu.Lock()
	if entry, ok := probeCache[path]; ok && time.Now().Before(entry.expires) {
		probeCacheMu.Unlock()
		return entry.seconds, nil
	}
	if len(probeCache) >= probeCacheCap {
		for key := range probeCache {
			delete(probeCache, key)
			break
		}
	}
	probeCacheMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ffprobeBin(), "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path).Output()
	if err != nil {
		return 0, err
	}
	seconds, err := parseFFprobeDuration(string(out))
	if err != nil {
		return 0, err
	}
	probeCacheMu.Lock()
	probeCache[path] = probeCacheEntry{seconds: seconds, expires: time.Now().Add(time.Hour)}
	probeCacheMu.Unlock()
	return seconds, nil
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
