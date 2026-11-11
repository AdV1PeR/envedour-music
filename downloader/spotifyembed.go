package downloader

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// SpotifyEmbedCollection is a track list scraped from a Spotify embed page.
// Embed pages are server-rendered without authentication and exist for both
// albums and playlists.
type SpotifyEmbedCollection struct {
	Type        string // "album" or "playlist"
	Name        string
	Artist      string // subtitle: album artist / playlist owner
	ReleaseDate string
	CoverURL    string
	Tracks      []SpotifyEmbedTrack
}

// SpotifyEmbedTrack is one row of an embed track list.
type SpotifyEmbedTrack struct {
	Title            string
	Artist           string
	DurationMs       int64
	URI              string
	Playable         bool
	UnplayableReason string
}

var spotifyEmbedURLRegex = regexp.MustCompile(`(?:open\.spotify\.com/(?:embed/)?(?:intl-[a-z]+/)?)(album|playlist)/([A-Za-z0-9]+)`)

// FetchSpotifyEmbedCollection scrapes the embed page of a Spotify album or
// playlist URL and returns its track list.
func FetchSpotifyEmbedCollection(spotifyURL string) (*SpotifyEmbedCollection, error) {
	match := spotifyEmbedURLRegex.FindStringSubmatch(strings.TrimSpace(spotifyURL))
	if match == nil {
		return nil, fmt.Errorf("not a spotify album/playlist URL: %s", spotifyURL)
	}
	embedURL := fmt.Sprintf("https://open.spotify.com/embed/%s/%s", match[1], match[2])

	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequest(http.MethodGet, embedURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", odesliUserAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch spotify embed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("spotify embed returned status %d", resp.StatusCode)
	}

	nextData := regexp.MustCompile(`(?is)<script id="__NEXT_DATA__" type="application/json">(.*?)</script>`).FindSubmatch(body)
	if nextData == nil {
		return nil, fmt.Errorf("spotify embed __NEXT_DATA__ not found")
	}

	var page spotifyEmbedNextData
	if err := json.Unmarshal(nextData[1], &page); err != nil {
		return nil, fmt.Errorf("failed to decode spotify embed data: %w", err)
	}
	entity := page.Props.PageProps.State.Data.Entity
	if len(entity.TrackList) == 0 {
		reason := strings.TrimSpace(entity.PlayabilityReason)
		if reason != "" {
			return nil, fmt.Errorf("spotify embed: %s", reason)
		}
		return nil, fmt.Errorf("spotify embed returned an empty track list")
	}

	collection := &SpotifyEmbedCollection{
		Type:        strings.TrimSpace(entity.Type),
		Name:        strings.TrimSpace(entity.Name),
		Artist:      strings.TrimSpace(entity.Subtitle),
		ReleaseDate: strings.TrimSpace(entity.ReleaseDate),
		CoverURL:    largestEmbedCover(entity.VisualIdentity.Image),
	}
	for _, t := range entity.TrackList {
		durationMs, _ := jsonNumberToInt64(json.RawMessage(t.Duration))
		collection.Tracks = append(collection.Tracks, SpotifyEmbedTrack{
			Title:            strings.TrimSpace(t.Title),
			Artist:           strings.TrimSpace(t.Subtitle),
			DurationMs:       durationMs,
			URI:              strings.TrimSpace(t.URI),
			Playable:         t.IsPlayable,
			UnplayableReason: strings.TrimSpace(t.PlayabilityReason),
		})
	}
	return collection, nil
}

// spotifyEmbedNextData mirrors only the fields the scraper needs; unknown
// structure is walked leniently, so minor Spotify changes stay survivable.
type spotifyEmbedNextData struct {
	Props struct {
		PageProps struct {
			State struct {
				Data struct {
					Entity struct {
						Type              string `json:"type"`
						Name              string `json:"name"`
						Subtitle          string `json:"subtitle"`
						ReleaseDate       string `json:"releaseDate"`
						PlayabilityReason string `json:"playabilityReason"`
						VisualIdentity    struct {
							Image []struct {
								URL      string `json:"url"`
								MaxWidth int    `json:"maxWidth"`
							} `json:"image"`
						} `json:"visualIdentity"`
						TrackList []struct {
							Title             string          `json:"title"`
							Subtitle          string          `json:"subtitle"`
							Duration          json.RawMessage `json:"duration"`
							URI               string          `json:"uri"`
							IsPlayable        bool            `json:"isPlayable"`
							PlayabilityReason string          `json:"playabilityReason"`
						} `json:"trackList"`
					} `json:"entity"`
				} `json:"data"`
			} `json:"state"`
		} `json:"pageProps"`
	} `json:"props"`
}

// spotifyEntityIDRegex extracts the entity type and id from a Spotify URL.
var spotifyEntityIDRegex = regexp.MustCompile(`open\.spotify\.com/(?:intl-[a-z]+/)?(album|playlist|track)/([A-Za-z0-9]+)`)

// SpotifyEntityID returns the (type, id) pair of a Spotify URL.
func SpotifyEntityID(spotifyURL string) (string, string, error) {
	match := spotifyEntityIDRegex.FindStringSubmatch(strings.TrimSpace(spotifyURL))
	if match == nil {
		return "", "", fmt.Errorf("not a spotify entity URL: %s", urlEscapeHint(spotifyURL))
	}
	return match[1], match[2], nil
}

func urlEscapeHint(s string) string {
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

// largestEmbedCover picks the biggest image from a Spotify embed
// visualIdentity list.
func largestEmbedCover(images []struct {
	URL      string `json:"url"`
	MaxWidth int    `json:"maxWidth"`
}) string {
	best, bestWidth := "", -1
	for _, img := range images {
		if img.URL == "" {
			continue
		}
		if img.MaxWidth > bestWidth {
			best, bestWidth = img.URL, img.MaxWidth
		}
	}
	return best
}
