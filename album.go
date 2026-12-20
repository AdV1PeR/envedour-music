package main

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"envedour-music/downloader"

	"gopkg.in/telebot.v3"
)

// ---- Album jobs ----

type albumTrack struct {
	Artist      string
	Title       string
	DurationSec int
}

type albumJob struct {
	AlbumArtist string
	AlbumTitle  string
	CoverURL    string
	Source      string // where the track list came from, for the confirmation card
	Callback    string // "src|id" payload embedded into the delivery buttons
	Tracks      []albumTrack
}

// maxAlbumTracks caps playlists: a full download runs track-by-track and a
// 200-row playlist would hold a pipeline slot for hours.
const maxAlbumTracks = 40

// albumJobFromTracks packs a track list into a job, capping playlists and
// reporting the cut.
func albumJobFromTracks(albumArtist, albumTitle, coverURL, source string, tracks []albumTrack) *albumJob {
	job := &albumJob{
		AlbumArtist: albumArtist,
		AlbumTitle:  albumTitle,
		CoverURL:    coverURL,
		Source:      source,
	}
	if len(tracks) > maxAlbumTracks {
		job.Tracks = tracks[:maxAlbumTracks]
	} else {
		job.Tracks = tracks
	}
	return job
}

func albumJobLabel(job *albumJob) string {
	label := joinNonEmpty(" — ", job.AlbumArtist, job.AlbumTitle)
	if label == "" {
		label = "альбом"
	}
	return label
}

// sendAlbumConfirm posts the track-list card with the delivery choice. The
// buttons carry the album source ("spa|<id>", "ap|<id>", …) so the delivery
// survives bot restarts — no server-side job state exists.
func sendAlbumConfirm(c telebot.Context, b *telebot.Bot, job *albumJob, callback string) error {
	menu := &telebot.ReplyMarkup{}
	menu.Inline(
		menu.Row(
			menu.Data("📦 Архив (без сжатия)", "albzip|"+callback),
			menu.Data("📨 По очереди", "albseq|"+callback),
		),
	)

	cut := ""
	if cutCount := len(job.Tracks); cutCount == maxAlbumTracks {
		cut = "\n⚠️ Плейлист обрезан до " + strconv.Itoa(maxAlbumTracks) + " треков."
	}
	totalSec := 0
	for _, t := range job.Tracks {
		totalSec += t.DurationSec
	}
	approx := ""
	if totalSec > 0 {
		approx = fmt.Sprintf(", ~%d мин музыки", (totalSec+59)/60)
	}

	text := fmt.Sprintf("📀 %s\n%d треков%s\nИсточник: %s.%s\n\nКак доставить?",
		albumJobLabel(job), len(job.Tracks), approx, job.Source, cut)
	if c.Callback() != nil {
		return c.Edit(text, menu)
	}
	_, _ = b.Send(c.Chat(), text, menu)
	return nil
}

// handleAlbumLink resolves an album/playlist link from Spotify, Apple Music
// or Deezer into an album job and shows the delivery choice.
func handleAlbumLink(c telebot.Context, b *telebot.Bot, link string) error {
	statusMsg, err := b.Send(c.Chat(), "📀 Собираю трек-лист...")
	if err != nil {
		return err
	}

	job, callback, jobErr := resolveAlbumJob(link)
	if jobErr != nil {
		_, _ = b.Edit(statusMsg, "❌ "+jobErr.Error())
		return jobErr
	}
	_ = b.Delete(statusMsg)
	return sendAlbumConfirm(c, b, job, callback)
}

// resolveAlbumJob builds an album job from any supported album link and
// returns the compact callback payload for the delivery buttons.
func resolveAlbumJob(link string) (*albumJob, string, error) {
	// Spotify: embed pages serve albums and playlists without authentication.
	if entityType, entityID, err := downloader.SpotifyEntityID(link); err == nil {
		if entityType == "track" {
			return nil, "", fmt.Errorf("это ссылка на трек — пришли ссылку на альбом или плейлист")
		}
		callback := "sp" + entityType[:3] + "|" + entityID // spa|<id> / spp|<id>
		collection, err := downloader.FetchSpotifyEmbedCollection("https://open.spotify.com/embed/" + entityType + "/" + entityID)
		if err != nil {
			return nil, "", fmt.Errorf("spotify: %w", err)
		}
		job := &albumJob{
			AlbumArtist: collection.Artist,
			AlbumTitle:  collection.Name,
			CoverURL:    collection.CoverURL,
			Source:      "Spotify " + collection.Type,
		}
		for _, t := range collection.Tracks {
			if !t.Playable {
				continue // region-locked or removed rows would fail anyway
			}
			track := albumTrack{Artist: t.Artist, Title: t.Title}
			if t.DurationMs > 0 {
				track.DurationSec = int(t.DurationMs / 1000)
			}
			job.Tracks = append(job.Tracks, track)
		}
		if len(job.Tracks) == 0 {
			return nil, "", fmt.Errorf("spotify: в %s нет доступных треков", collection.Type)
		}
		return job, callback, nil
	}

	// Apple Music: iTunes lookup.
	if collectionID, ok := downloader.ParseAppleAlbumID(link); ok {
		tracks, meta, err := downloader.ITunesAlbumTracks(collectionID)
		if err != nil {
			return nil, "", fmt.Errorf("apple music: %w", err)
		}
		job := &albumJob{
			AlbumArtist: meta.Artist,
			AlbumTitle:  meta.Title,
			CoverURL:    meta.CoverURL,
			Source:      "Apple Music",
		}
		for _, t := range tracks {
			job.Tracks = append(job.Tracks, albumTrack{Artist: t.Artist, Title: t.Title, DurationSec: t.DurationSec})
		}
		return job, "ap|" + strconv.FormatInt(collectionID, 10), nil
	}

	// Deezer: public album API.
	if albumID, ok := downloader.ParseDeezerAlbumID(link); ok {
		tracks, deezerMeta, err := downloader.DeezerAlbumTracks(albumID)
		if err != nil {
			return nil, "", fmt.Errorf("deezer: %w", err)
		}
		job := &albumJob{
			AlbumArtist: deezerMeta.Artist,
			AlbumTitle:  deezerMeta.Title,
			CoverURL:    deezerMeta.CoverURL,
			Source:      "Deezer",
		}
		for _, t := range tracks {
			job.Tracks = append(job.Tracks, albumTrack{Artist: t.Artist, Title: t.Title, DurationSec: t.DurationSec})
		}
		return job, "dz|" + albumID, nil
	}

	return nil, "", fmt.Errorf("не распознал ссылку на альбом — поддерживаются Spotify, Apple Music и Deezer")
}

// resolveAlbumJobForSource re-resolves a track list from the compact source
// payload embedded in the delivery buttons: "spa|<id>" (Spotify album),
// "spp|<id>" (Spotify playlist), "ap|<collectionId>" (Apple Music),
// "dz|<albumId>" (Deezer).
func resolveAlbumJobForSource(callback string) (*albumJob, error) {
	srcParts := strings.SplitN(callback, "|", 2)
	if len(srcParts) != 2 || srcParts[1] == "" {
		return nil, fmt.Errorf("некорректный источник альбома")
	}
	src, id := srcParts[0], srcParts[1]

	switch src {
	case "spa", "spp":
		embedType := "album"
		if src == "spp" {
			embedType = "playlist"
		}
		collection, err := downloader.FetchSpotifyEmbedCollection(
			"https://open.spotify.com/embed/" + embedType + "/" + id)
		if err != nil {
			return nil, fmt.Errorf("spotify: %w", err)
		}
		job := &albumJob{
			AlbumArtist: collection.Artist,
			AlbumTitle:  collection.Name,
			CoverURL:    collection.CoverURL,
			Source:      "Spotify " + collection.Type,
		}
		for _, t := range collection.Tracks {
			if !t.Playable {
				continue
			}
			track := albumTrack{Artist: t.Artist, Title: t.Title}
			if t.DurationMs > 0 {
				track.DurationSec = int(t.DurationMs / 1000)
			}
			job.Tracks = append(job.Tracks, track)
		}
		if len(job.Tracks) == 0 {
			return nil, fmt.Errorf("spotify: в %s нет доступных треков", collection.Type)
		}
		return albumJobFromTracks(job.AlbumArtist, job.AlbumTitle, job.CoverURL, job.Source, job.Tracks), nil
	case "ap":
		collectionID, parseErr := strconv.ParseInt(id, 10, 64)
		if parseErr != nil {
			return nil, fmt.Errorf("apple music: неверный id альбома")
		}
		tracks, meta, err := downloader.ITunesAlbumTracks(collectionID)
		if err != nil {
			return nil, fmt.Errorf("apple music: %w", err)
		}
		job := &albumJob{
			AlbumArtist: meta.Artist,
			AlbumTitle:  meta.Title,
			CoverURL:    meta.CoverURL,
			Source:      "Apple Music",
		}
		for _, t := range tracks {
			job.Tracks = append(job.Tracks, albumTrack{Artist: t.Artist, Title: t.Title, DurationSec: t.DurationSec})
		}
		return job, nil
	case "dz":
		tracks, deezerMeta, err := downloader.DeezerAlbumTracks(id)
		if err != nil {
			return nil, fmt.Errorf("deezer: %w", err)
		}
		job := &albumJob{
			AlbumArtist: deezerMeta.Artist,
			AlbumTitle:  deezerMeta.Title,
			CoverURL:    deezerMeta.CoverURL,
			Source:      "Deezer",
		}
		for _, t := range tracks {
			job.Tracks = append(job.Tracks, albumTrack{Artist: t.Artist, Title: t.Title, DurationSec: t.DurationSec})
		}
		return job, nil
	}
	return nil, fmt.Errorf("неизвестный источник альбома %q", src)
}

// handleAlbumSearchCommand implements /album <query> via the iTunes catalog.
func handleAlbumSearchCommand(c telebot.Context, b *telebot.Bot, query string) error {
	if query == "" {
		return c.Send("Usage: /album <запрос> — например: /album random access memories")
	}

	progress, err := b.Send(c.Chat(), fmt.Sprintf("📀 Ищу альбомы %q в iTunes и Deezer...", query))
	if err != nil {
		return err
	}

	menu := &telebot.ReplyMarkup{}
	var rows []telebot.Row

	itunesAlbums, itunesErr := downloader.ITunesSearchAlbums(query, 5)
	for _, album := range itunesAlbums {
		label := truncateRunes(joinNonEmpty(" — ", album.Artist, album.Title), 44)
		label = fmt.Sprintf("%s (%d", label, album.TrackCount)
		if album.Year != "" {
			label += ", " + album.Year
		}
		label += ") [iTunes]"
		rows = append(rows, menu.Row(menu.Data(label, fmt.Sprintf("albgo|%d", album.CollectionID))))
	}

	deezerAlbums, deezerErr := downloader.DeezerSearchAlbums(query, 5)
	for _, album := range deezerAlbums {
		label := truncateRunes(joinNonEmpty(" — ", album.Artist, album.Title), 44)
		label = fmt.Sprintf("%s (%d) [Deezer]", label, album.TrackCount)
		rows = append(rows, menu.Row(menu.Data(label, fmt.Sprintf("albgo|dz:%s", album.ID))))
	}

	if itunesErr != nil && deezerErr != nil {
		_, _ = b.Edit(progress, "❌ Ни iTunes, ни Deezer не нашли альбомы: "+itunesErr.Error()+" / "+deezerErr.Error())
		return itunesErr
	}
	if len(rows) == 0 {
		_, _ = b.Edit(progress, fmt.Sprintf("❌ Альбомы по %q не нашлись.", query))
		return nil
	}

	menu.Inline(rows...)
	_, _ = b.Edit(progress, fmt.Sprintf("📀 Альбомы по %q:", query), menu)
	return nil
}

// handleAlbumGoCallback loads the chosen album's track list and shows the
// delivery choice.
func handleAlbumGoCallback(c telebot.Context, b *telebot.Bot, idStr string) error {
	_ = c.Respond(&telebot.CallbackResponse{Text: "Загружаю трек-лист..."})

	var job *albumJob
	if strings.HasPrefix(idStr, "dz:") {
		tracks, deezerMeta, err := downloader.DeezerAlbumTracks(strings.TrimPrefix(idStr, "dz:"))
		if err != nil {
			_, _ = b.Edit(c.Message(), "❌ "+err.Error())
			return err
		}
		job = &albumJob{AlbumArtist: deezerMeta.Artist, AlbumTitle: deezerMeta.Title, CoverURL: deezerMeta.CoverURL, Source: "Deezer"}
		for _, t := range tracks {
			job.Tracks = append(job.Tracks, albumTrack{Artist: t.Artist, Title: t.Title, DurationSec: t.DurationSec})
		}
	} else {
		collectionID, parseErr := strconv.ParseInt(idStr, 10, 64)
		if parseErr != nil {
			return c.Respond(&telebot.CallbackResponse{Text: "Неверный идентификатор альбома."})
		}
		tracks, meta, loadErr := downloader.ITunesAlbumTracks(collectionID)
		if loadErr != nil {
			_, _ = b.Edit(c.Message(), "❌ "+loadErr.Error())
			return loadErr
		}
		job = &albumJob{
			AlbumArtist: meta.Artist,
			AlbumTitle:  meta.Title,
			CoverURL:    meta.CoverURL,
			Source:      "iTunes",
		}
		for _, t := range tracks {
			job.Tracks = append(job.Tracks, albumTrack{Artist: t.Artist, Title: t.Title, DurationSec: t.DurationSec})
		}
	}
	if job.AlbumTitle == "" {
		job.AlbumTitle = "Без названия"
	}
	// Delivery payload: "ap|<collectionId>" for iTunes albums, "dz|<id>" for
	// Deezer (the albgo callback uses "dz:<id>" with a colon).
	callback := "ap|" + idStr
	if strings.HasPrefix(idStr, "dz:") {
		callback = "dz|" + strings.TrimPrefix(idStr, "dz:")
	}
	return sendAlbumConfirm(c, b, job, callback)
}

// albumRunning guards against double-tapping a delivery button;
// albumPending stores a delivery queued while another album is running.
var (
	albumRunning = make(map[int64]bool)
	albumPending = make(map[int64]*albumPendingDelivery)
	albumStateMu sync.Mutex
)

type albumPendingDelivery struct {
	mode     string
	callback string
}

// enqueueAlbumPending stores a delivery to start after the current one.
func enqueueAlbumPending(chatID int64, mode, callback string) {
	albumStateMu.Lock()
	defer albumStateMu.Unlock()
	albumPending[chatID] = &albumPendingDelivery{mode: mode, callback: callback}
}

// takeAlbumPending pops a queued delivery, if any.
func takeAlbumPending(chatID int64) (mode, callback string, ok bool) {
	albumStateMu.Lock()
	defer albumStateMu.Unlock()
	pending, has := albumPending[chatID]
	if !has {
		return "", "", false
	}
	delete(albumPending, chatID)
	return pending.mode, pending.callback, true
}

// handleAlbumDeliveryCallback starts the chosen delivery mode.
func handleAlbumDeliveryCallback(c telebot.Context, b *telebot.Bot, mode, rest string) error {
	albumStateMu.Lock()
	if albumRunning[c.Chat().ID] {
		albumPending[c.Chat().ID] = &albumPendingDelivery{mode: mode, callback: rest}
		albumStateMu.Unlock()
		return c.Respond(&telebot.CallbackResponse{Text: "⏳ Поставил в очередь — начну сразу после текущего альбома."})
	}
	albumRunning[c.Chat().ID] = true
	albumStateMu.Unlock()
	defer func() {
		albumStateMu.Lock()
		delete(albumRunning, c.Chat().ID)
		pending, has := albumPending[c.Chat().ID]
		if has {
			delete(albumPending, c.Chat().ID)
		}
		albumStateMu.Unlock()
		if has {
			go func() {
				albumStateMu.Lock()
				albumRunning[c.Chat().ID] = true
				albumStateMu.Unlock()
				job, jobErr := resolveAlbumJobForSource(pending.callback)
				if jobErr != nil {
					log.Printf("queued album failed to resolve: %v", jobErr)
					return
				}
				statusMsg, sendErr := b.Send(c.Chat(), fmt.Sprintf("📀 Начинаю доставку из очереди: %s (%d треков)...",
					albumJobLabel(job), len(job.Tracks)))
				if sendErr != nil {
					log.Printf("queued album delivery: failed to send status: %v", sendErr)
					return
				}
				if runErr := runAlbumDelivery(c, b, statusMsg, job, pending.mode); runErr != nil {
					log.Printf("queued album delivery failed: %v", runErr)
				}
			}()
		}
	}()

	job, jobErr := resolveAlbumJobForSource(rest)
	if jobErr != nil {
		return c.Respond(&telebot.CallbackResponse{Text: "ℹ️ " + jobErr.Error()})
	}
	_ = c.Respond(&telebot.CallbackResponse{Text: "Starting album download..."})

	statusMsg := c.Message()
	_, _ = b.Edit(statusMsg,
		fmt.Sprintf("📀 %s: скачиваю %d треков (%s)...", albumJobLabel(job), len(job.Tracks), mode),
		&telebot.ReplyMarkup{})

	return runAlbumDelivery(c, b, statusMsg, job, mode)
}

// runAlbumDelivery downloads every track through the regular source chain and
// delivers the album either as a store-mode ZIP or one audio message at a time.
func runAlbumDelivery(c telebot.Context, b *telebot.Bot, statusMsg *telebot.Message, job *albumJob, mode string) error {
	// A slot is held per track, not for the whole album: a 40-track run would
	// otherwise starve single-track users for the better part of an hour.
	ctl := startJob(c, "album", statusMsg)
	defer ctl.finish()
	ctx := ctl.ctx

	tmpDir, err := newTempDir()
	if err != nil {
		_, _ = b.Edit(statusMsg, fmt.Sprintf("❌ Error creating temp directory: %v", err))
		return err
	}
	defer os.RemoveAll(tmpDir)

	albumTmp := filepath.Join(tmpDir, "album")
	if err := os.MkdirAll(albumTmp, 0o755); err != nil {
		return err
	}

	coverPath := ""
	if job.CoverURL != "" {
		coverName := filepath.Join(albumTmp, "cover.jpg")
		if err := downloadFile(job.CoverURL, coverName); err == nil {
			coverPath = coverName
		} else {
			log.Printf("album cover download failed: %v", err)
		}
	}

	var kept []string
	var failed []string
	sentOk := 0
	total := len(job.Tracks)

	for i, t := range job.Tracks {
		if ctx.Err() != nil {
			break
		}
		trackStatus := fmt.Sprintf("📀 %s — %d/%d: %s...",
			albumJobLabel(job), i+1, total, truncateRunes(t.Title, 50))
		artist := t.Artist
		if artist == "" {
			artist = job.AlbumArtist
		}
		_, _ = b.Edit(statusMsg, trackStatus, &telebot.ReplyMarkup{})

		base := fmt.Sprintf("%02d - %s", i+1, sanitizeFilename(joinNonEmpty(" - ", artist, t.Title)))
		if base == "" {
			base = fmt.Sprintf("%02d - track", i+1)
		}
		req := trackRequest{Artist: artist, Title: t.Title, DurationSec: t.DurationSec}

		// The slot is acquired and released inside the helper, so a failed
		// track can never leak it and wedge the queue.
		audioPath, dlErr := downloadAlbumTrack(ctx, b, statusMsg, trackStatus, req,
			filepath.Join(albumTmp, base), artist, t.Title, coverPath)
		if dlErr != nil {
			log.Printf("album track %d/%d failed: %v", i+1, total, dlErr)
			failed = append(failed, fmt.Sprintf("%02d %s", i+1, truncateRunes(t.Title, 40)))
			if ctx.Err() != nil {
				break
			}
			continue
		}

		if mode == "zip" {
			kept = append(kept, audioPath)
			continue
		}

		// Sequential mode: send each track right away; the slot was released
		// by the helper, so the upload never starves other downloads.
		fileName := filepath.Base(audioPath)
		if err := uploadAudio(ctx, c, b, statusMsg, audioPath, fileName, artist, t.Title, coverPath); err != nil {
			failed = append(failed, fmt.Sprintf("%02d %s", i+1, truncateRunes(t.Title, 40)))
		} else {
			sentOk++
		}
	}

	stopped := ctx.Err() != nil

	finalText := ""
	switch mode {
	case "zip":
		if len(kept) == 0 {
			if stopped {
				finalText = "⏹ Остановлено."
				_, _ = b.Edit(statusMsg, finalText)
				return nil
			}
			finalText = fmt.Sprintf("❌ Ни один трек альбома скачать не удалось (%d пропущено).", len(failed))
			_, _ = b.Edit(statusMsg, finalText)
			return fmt.Errorf("album zip: all tracks failed")
		}
		zipPath := filepath.Join(tmpDir, sanitizeFilename(albumJobLabel(job))+".zip")
		if err := zipStore(kept, coverPath, zipPath); err != nil {
			_, _ = b.Edit(statusMsg, "❌ Не удалось собрать архив: "+err.Error())
			return err
		}
		stat, err := os.Stat(zipPath)
		if err != nil || stat.Size() == 0 {
			_, _ = b.Edit(statusMsg, "❌ Архив получился пустым.")
			return fmt.Errorf("zip is empty")
		}
		if maxBytes := envInt64("TELEGRAM_MAX_UPLOAD_MB", 2000) * 1024 * 1024; stat.Size() > maxBytes {
			_, _ = b.Edit(statusMsg, fmt.Sprintf("❌ Архив %s больше лимита %s — качай треки по очереди.",
				humanSize(stat.Size()), humanSize(maxBytes)))
			return fmt.Errorf("zip too large")
		}
		_, _ = b.Edit(statusMsg, fmt.Sprintf("⬆️ Отправляю архив %s...", humanSize(stat.Size())))

		doc := &telebot.Document{
			File:     telebot.FromDisk(zipPath),
			FileName: filepath.Base(zipPath),
			MIME:     "application/zip",
		}
		if thumb := makeCoverThumbnail(coverPath, tmpDir); thumb != "" {
			doc.Thumbnail = &telebot.Photo{File: telebot.FromDisk(thumb)}
		}
		if err := c.Send(doc); err != nil {
			_, _ = b.Edit(statusMsg, "❌ Upload failed: "+err.Error())
			return err
		}
		finalText = fmt.Sprintf("✅ Альбом готов: %d/%d треков в архиве.", len(kept), total)
	default:
		finalText = fmt.Sprintf("✅ Готово: %d/%d треков отправлено.", sentOk, total)
	}
	if stopped {
		finalText = "⏹ Остановлено.\n" + finalText
	}
	if len(failed) > 0 {
		finalText += "\n⏭️ Пропущены (не нашлись/упали):\n" + strings.Join(failed, "\n")
	}
	_, _ = b.Edit(statusMsg, finalText)
	return nil
}

// downloadAlbumTrack downloads and tags one album track while holding a
// pipeline slot. The slot is always returned, even when the download fails.
func downloadAlbumTrack(ctx context.Context, b *telebot.Bot, statusMsg telebot.Editable, statusText string, req trackRequest, outputBase, artist, title, coverPath string) (string, error) {
	release, err := acquireDownloadSlot(ctx, b, statusMsg, statusText)
	if err != nil {
		return "", err
	}
	defer release()

	workCtx, cancel := context.WithTimeout(ctx, downloadJobTimeout())
	defer cancel()

	audioPath, err := downloadFromChain(workCtx, req, outputBase, func(string) {})
	if err != nil {
		return "", err
	}
	return embedAudioMetadata(workCtx, audioPath, artist, title, coverPath), nil
}

// zipStore packs the files into an uncompressed (store) archive: FLAC and
// MP3 are already compressed, and store mode is much cheaper on the CPU.
func zipStore(filePaths []string, coverPath, zipPath string) error {
	out, err := os.Create(zipPath)
	if err != nil {
		return err
	}
	defer out.Close()

	writer := zip.NewWriter(out)
	add := func(path, name string) error {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name = name
		header.Method = zip.Store
		entry, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = io.Copy(entry, file)
		return err
	}

	if coverPath != "" {
		if err := add(coverPath, "cover.jpg"); err != nil {
			log.Printf("zip: cover skipped: %v", err)
		}
	}
	for _, path := range filePaths {
		if err := add(path, filepath.Base(path)); err != nil {
			writer.Close()
			out.Close()
			os.Remove(zipPath)
			return err
		}
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return out.Close()
}
