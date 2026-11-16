package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"envedour-music/downloader"

	"gopkg.in/telebot.v3"
)

// ---- Inline mode: @bot <query> in any chat ----

const (
	inlineResultsTTL = 15 * time.Minute
	inlineMinQuery   = 3           // shorter queries get a hint, not a search
	inlineDebounce   = time.Second // absorb per-keystroke queries
	inlineRowLimit   = 12
)

type inlineStoreEntry struct {
	tracks  []foundTrack
	expires time.Time
}

var (
	inlineResults   = make(map[string]inlineStoreEntry)
	inlineResultsMu sync.Mutex
	lastInlineAt    = make(map[int64]time.Time)
)

func setInlineResults(query string, tracks []foundTrack) {
	inlineResultsMu.Lock()
	defer inlineResultsMu.Unlock()
	now := time.Now()
	for key, entry := range inlineResults {
		if now.After(entry.expires) {
			delete(inlineResults, key)
		}
	}
	inlineResults[strings.ToLower(query)] = inlineStoreEntry{tracks: tracks, expires: now.Add(inlineResultsTTL)}
}

func getInlineResults(query string) ([]foundTrack, bool) {
	inlineResultsMu.Lock()
	defer inlineResultsMu.Unlock()
	entry, ok := inlineResults[strings.ToLower(query)]
	if !ok || time.Now().After(entry.expires) {
		return nil, false
	}
	return entry.tracks, true
}

// inlineDebounced reports that this user sent an inline query too recently —
// every keystroke is a separate query, so close-in-time duplicates get a
// cheap placeholder answer instead of a full fan-out search.
func inlineDebounced(userID int64) bool {
	inlineResultsMu.Lock()
	defer inlineResultsMu.Unlock()
	if time.Since(lastInlineAt[userID]) < inlineDebounce {
		return true
	}
	lastInlineAt[userID] = time.Now()
	if len(lastInlineAt) >= 512 {
		lastInlineAt = make(map[int64]time.Time) // bounded: re-announce on cap
	}
	return false
}

// handleInlineQuery answers @bot <query> typed in any chat.
func handleInlineQuery(c telebot.Context, b *telebot.Bot) error {
	iq := c.Query()
	query := strings.TrimSpace(iq.Text)

	hint := func(text string) error {
		return c.Answer(&telebot.QueryResponse{
			Results:    telebot.Results{inlineHintArticle(query, text)},
			CacheTime:  5,
			IsPersonal: true,
		})
	}

	if len([]rune(query)) < inlineMinQuery {
		return hint("Продолжай печатать название трека…")
	}
	if inlineDebounced(iq.Sender.ID) {
		if _, cached := getInlineResults(query); !cached {
			return hint("Ищу…")
		}
	}

	log.Printf("inline query %q from %d", query, iq.Sender.ID)

	tracks, searchErr := universalSearch(spotifyClient, query)
	if searchErr != nil || len(tracks) == 0 {
		log.Printf("inline: no results (%v)", searchErr)
		return hint("🎧 Ничего не нашлось по «" + query + "» — попробуй /yt <запрос> в чате с ботом.")
	}
	setInlineResults(query, tracks)

	var results telebot.Results
	limit := len(tracks)
	if limit > inlineRowLimit {
		limit = inlineRowLimit
	}
	for i := 0; i < limit; i++ {
		results = append(results, buildInlineArticle(i, tracks[i]))
	}

	answerErr := c.Answer(&telebot.QueryResponse{
		Results:    results,
		CacheTime:  300,
		IsPersonal: true,
	})
	if answerErr != nil {
		log.Printf("inline answer failed: %v", answerErr)
	} else {
		log.Printf("inline: answered with %d results", limit)
	}
	return answerErr
}

// buildInlineArticle renders one foundTrack as an inline article whose text
// is the download placeholder that the chosen-result handler later replaces
// with the audio itself — in the chat where the user typed the query.
func buildInlineArticle(index int, track foundTrack) telebot.Result {
	label := truncateRunes(track.Title, 48)
	if track.Artist != "" {
		label = truncateRunes(track.Artist+" — "+track.Title, 56)
	}
	meta := downloader.PlatformTag(track.Platform)
	if track.DurationSec > 0 {
		meta = fmt.Sprintf("%s · %d:%02d", meta, track.DurationSec/60, track.DurationSec%60)
	}

	article := &telebot.ArticleResult{
		Title:       label,
		Description: meta,
		Text: fmt.Sprintf("⏳ Загружаю: %s — %s\nИщу в Soulseek и на YouTube, это займёт до пары минут…",
			track.Artist, track.Title),
		ThumbURL: track.CoverURL,
	}
	article.ID = strconv.Itoa(index)
	return article
}

func inlineHintArticle(query, text string) telebot.Result {
	_ = query
	article := &telebot.ArticleResult{
		Title: text,
		Text:  text,
	}
	article.ID = "hint-" + strconv.Itoa(len(query))
	return article
}

// handleInlineChosen downloads the picked track and replaces the placeholder
// message with the actual audio — in the chat where the query was typed.
func handleInlineChosen(c telebot.Context, b *telebot.Bot) error {
	ir := c.InlineResult()
	sender := ir.Sender
	if len(allowedUserIDs) != 0 && (sender == nil || !allowedUserIDs[sender.ID]) {
		return nil // silent: the placeholder stays a hint
	}

	tracks, ok := getInlineResults(ir.Query)
	if !ok {
		return nil // old query: the placeholder text is already informative
	}
	idx, err := strconv.Atoi(ir.ResultID)
	if err != nil || idx < 0 || idx >= len(tracks) {
		return nil
	}
	track := tracks[idx]
	log.Printf("inline chosen: idx %d of %q by %d", idx, ir.Query, ir.Sender.ID)

	inlineID := ir // implements telebot.Editable via inline_message_id
	setInlineStatus := func(text string) {
		_, _ = b.Edit(inlineID, text)
	}

	go func() {
		statusBase := fmt.Sprintf("⏳ Скачиваю: %s", truncateRunes(track.Title, 50))
		start := time.Now()
		ticker := time.NewTicker(5 * time.Second)
		tickerDone := make(chan struct{})
		go func() {
			for {
				select {
				case <-tickerDone:
					return
				case <-ticker.C:
					setInlineStatus(fmt.Sprintf("%s (%s)...", statusBase, time.Since(start).Round(time.Second)))
				}
			}
		}()
		defer close(tickerDone)

		release := acquireDownloadSlot(b, inlineID, statusBase)
		defer release()

		tmpDir, tmpErr := newTempDir()
		if tmpErr != nil {
			setInlineStatus("❌ Не удалось создать временную папку.")
			return
		}
		// The delivered audio file lives in tmpDir until the inline message is
		// replaced; cleanup happens only after the edit below.

		var mp3Path string
		switch track.Kind {
		case "spotify":
			req := trackRequest{Artist: track.Artist, Title: track.Title, SpotifyID: track.ID, DurationSec: track.DurationSec}
			audioPath, _, phaseErr := downloadTrackPhase(c, b, inlineID, req, tmpDir, track.Artist, track.Title, "")
			if phaseErr != nil {
				setInlineStatus("❌ Не нашлось: попробуй /yt «" + track.Title + "» в чате с ботом.")
				return
			}
			mp3Path = audioPath
		default:
			link := track.URL
			if !strings.HasPrefix(link, "http://") && !strings.HasPrefix(link, "https://") {
				link = "https://www.youtube.com/watch?v=" + track.ID
			}
			phaseMp3, _, fileArtist, fileTitle, _, phaseTmp, phaseErr := downloadYouTubePhase(b, inlineID, link, track.Artist, track.Title, "", track.Title)
			if phaseErr != nil {
				setInlineStatus("❌ Не скачалось с " + track.Platform + ": попробуй другую версию.")
				return
			}
			mp3Path = phaseMp3
			defer os.RemoveAll(phaseTmp)
			_ = fileArtist
			_ = fileTitle
		}

		duration, _ := probeAudioDurationSec(mp3Path)
		audio := &telebot.Audio{
			File:      telebot.FromDisk(mp3Path),
			Title:     truncateRunes(track.Title, 60),
			Performer: track.Artist,
			FileName:  filepath.Base(mp3Path),
			Duration:  duration,
		}

		// Replace the placeholder with the actual audio, right in this chat.
		defer os.RemoveAll(tmpDir)
		if _, editErr := b.Edit(inlineID, audio); editErr != nil {
			log.Printf("inline audio edit failed: %v; sending to PM instead", editErr)
			setInlineStatus("⚠️ Не смог вставить сюда — отправил в личку.")
			if _, pmErr := b.Send(telebot.ChatID(ir.Sender.ID), audio); pmErr != nil {
				log.Printf("inline PM fallback failed: %v", pmErr)
			}
		}
	}()

	return nil
}
