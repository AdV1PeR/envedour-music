package downloader

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// OdesliClient resolves links from streaming services (Apple Music, Deezer,
// SoundCloud, Yandex Music, Amazon, YouTube, ...) into track metadata by
// scraping the song.link page, which mirrors the odesli catalogue without
// requiring an API key.
type OdesliClient struct {
	client *http.Client
	// baseURL is overridable in tests.
	baseURL string
}

// OdesliSong is a track resolved from a streaming-service link.
type OdesliSong struct {
	Title        string
	Artist       string
	ThumbnailURL string
	DurationMs   int64
	Type         string // "song" or "album"
	SpotifyURL   string // canonical spotify link, when the catalog has it
}

const odesliUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36"

var odesliNextDataRegex = regexp.MustCompile(`(?is)<script id="__NEXT_DATA__" type="application/json">(.*?)</script>`)

func NewOdesliClient() *OdesliClient {
	return &OdesliClient{
		client:  &http.Client{Timeout: 30 * time.Second},
		baseURL: "https://song.link/",
	}
}

// ResolveSong fetches https://song.link/<rawURL> (the service accepts any
// supported streaming URL as its path and redirects to the canonical page) and
// extracts the track metadata.
func (c *OdesliClient) ResolveSong(rawURL string) (*OdesliSong, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, fmt.Errorf("empty url")
	}

	body, err := c.fetch(c.baseURL + rawURL)
	if err != nil {
		return nil, err
	}

	match := odesliNextDataRegex.FindSubmatch(body)
	if len(match) < 2 {
		return nil, fmt.Errorf("song.link __NEXT_DATA__ not found")
	}

	var parsed odesliNextData
	if err := json.Unmarshal(match[1], &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode song.link __NEXT_DATA__: %w", err)
	}
	if parsed.Props.PageProps.Error.StatusCode != 0 {
		return nil, fmt.Errorf("song.link page error %d", parsed.Props.PageProps.Error.StatusCode)
	}

	entity := parsed.Props.PageProps.PageData.EntityData
	if strings.TrimSpace(entity.Title) == "" {
		return nil, fmt.Errorf("song.link returned no track metadata")
	}

	durationMs, _ := jsonNumberToInt64(json.RawMessage(entity.Duration))

	spotifyURL := ""
	for _, section := range parsed.Props.PageProps.PageData.Sections {
		for _, link := range section.Links {
			if link.Platform == "spotify" && strings.TrimSpace(link.URL) != "" {
				spotifyURL = strings.TrimSpace(link.URL)
				break
			}
		}
		if spotifyURL != "" {
			break
		}
	}

	return &OdesliSong{
		Title:        strings.TrimSpace(entity.Title),
		Artist:       strings.TrimSpace(entity.ArtistName),
		ThumbnailURL: strings.TrimSpace(entity.ThumbnailURL),
		DurationMs:   durationMs,
		Type:         strings.TrimSpace(entity.Type),
		SpotifyURL:   spotifyURL,
	}, nil
}

func (c *OdesliClient) fetch(pageURL string) ([]byte, error) {
	parsed, err := url.Parse(pageURL)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		req, err := http.NewRequest(http.MethodGet, parsed.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", odesliUserAgent)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Accept-Language", "en-US,en;q=0.9")

		resp, err := c.client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("failed to call song.link: %w", err)
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("failed to read song.link response: %w", readErr)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("song.link returned status %d", resp.StatusCode)
			continue
		}
		return data, nil
	}
	return nil, lastErr
}

type odesliNextData struct {
	Props struct {
		PageProps struct {
			Error struct {
				StatusCode int `json:"statusCode"`
			} `json:"error"`
			PageData struct {
				EntityData struct {
					Title        string          `json:"title"`
					ArtistName   string          `json:"artistName"`
					ThumbnailURL string          `json:"thumbnailUrl"`
					Duration     json.RawMessage `json:"duration"`
					Type         string          `json:"type"`
				} `json:"entityData"`
				Sections []struct {
					Links []struct {
						Platform string `json:"platform"`
						URL      string `json:"url"`
					} `json:"links"`
				} `json:"sections"`
			} `json:"pageData"`
		} `json:"pageProps"`
	} `json:"props"`
}
