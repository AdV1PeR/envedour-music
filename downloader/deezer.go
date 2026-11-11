package downloader

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DeezerAlbumTrack is one song of a Deezer album.
type DeezerAlbumTrack struct {
	Title       string
	Artist      string
	DurationSec int
}

// DeezerAlbumMeta carries the album-level fields.
type DeezerAlbumMeta struct {
	Title    string
	Artist   string
	CoverURL string
}

// DeezerAlbumTracks fetches the track list of a Deezer album through the
// public (keyless) API.
func DeezerAlbumTracks(albumID string) ([]DeezerAlbumTrack, DeezerAlbumMeta, error) {
	albumID = strings.TrimSpace(albumID)
	if _, err := strconv.ParseInt(albumID, 10, 64); err != nil || albumID == "" {
		return nil, DeezerAlbumMeta{}, fmt.Errorf("not a deezer album id: %q", albumID)
	}

	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Get("https://api.deezer.com/album/" + albumID)
	if err != nil {
		return nil, DeezerAlbumMeta{}, fmt.Errorf("deezer request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, DeezerAlbumMeta{}, fmt.Errorf("deezer returned status %d", resp.StatusCode)
	}

	var payload struct {
		Title    string `json:"title"`
		CoverBig string `json:"cover_big"`
		Artist   struct {
			Name string `json:"name"`
		} `json:"artist"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Tracks struct {
			Data []struct {
				Title    string `json:"title"`
				Duration int    `json:"duration"`
				Artist   struct {
					Name string `json:"name"`
				} `json:"artist"`
			} `json:"data"`
		} `json:"tracks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, DeezerAlbumMeta{}, err
	}
	if payload.Error != nil && payload.Error.Message != "" {
		return nil, DeezerAlbumMeta{}, fmt.Errorf("deezer: %s", payload.Error.Message)
	}

	artist := strings.TrimSpace(payload.Artist.Name)
	tracks := make([]DeezerAlbumTrack, 0, len(payload.Tracks.Data))
	for _, t := range payload.Tracks.Data {
		trackArtist := strings.TrimSpace(t.Artist.Name)
		if trackArtist == "" {
			trackArtist = artist
		}
		tracks = append(tracks, DeezerAlbumTrack{
			Title:       strings.TrimSpace(t.Title),
			Artist:      trackArtist,
			DurationSec: t.Duration,
		})
	}
	if len(tracks) == 0 {
		return nil, DeezerAlbumMeta{}, fmt.Errorf("deezer album %s has no tracks", albumID)
	}
	meta := DeezerAlbumMeta{
		Title:    strings.TrimSpace(payload.Title),
		Artist:   artist,
		CoverURL: strings.TrimSpace(payload.CoverBig),
	}
	return tracks, meta, nil
}

// ParseDeezerAlbumID extracts the album id from a deezer.com link.
func ParseDeezerAlbumID(link string) (string, bool) {
	link = strings.TrimSpace(link)
	if !strings.Contains(strings.ToLower(link), "deezer.com") {
		return "", false
	}
	idx := strings.Index(link, "/album/")
	if idx < 0 {
		return "", false
	}
	rest := link[idx+len("/album/"):]
	for end := 0; end < len(rest); end++ {
		ch := rest[end]
		if ch < '0' || ch > '9' {
			id := rest[:end]
			return id, id != ""
		}
	}
	return rest, rest != ""
}
