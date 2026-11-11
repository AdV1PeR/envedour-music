package downloader

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ITunesAlbum is one album from the public iTunes Search API (keyless).
type ITunesAlbum struct {
	CollectionID int64
	Artist       string
	Title        string
	TrackCount   int
	Year         string
	Genre        string
	CoverURL     string
}

// ITunesAlbumTrack is one song of an iTunes album lookup.
type ITunesAlbumTrack struct {
	Title       string
	Artist      string
	DurationSec int
	Number      int
}

func itunesGet(endpoint string, out interface{}) error {
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Get(endpoint)
	if err != nil {
		return fmt.Errorf("itunes request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("itunes returned status %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ITunesSearchAlbums searches the iTunes catalog for albums. The iTunes
// storefront is country-scoped and defaults to the US one, which hides most
// Russian releases — the ru storefront is queried first, US is the fallback.
func ITunesSearchAlbums(query string, limit int) ([]ITunesAlbum, error) {
	// "Artist - Album" queries work better without the separator.
	query = strings.Join(strings.Fields(strings.ReplaceAll(query, " - ", " ")), " ")
	if query == "" {
		return nil, fmt.Errorf("empty album query")
	}

	for _, country := range []string{"ru", "us"} {
		albums, err := itunesSearchAlbumsCountry(query, limit, country)
		if err != nil {
			return nil, err
		}
		if len(albums) > 0 {
			return albums, nil
		}
	}
	return nil, fmt.Errorf("itunes found no albums for %q (ru и us сторы)", query)
}

func itunesSearchAlbumsCountry(query string, limit int, country string) ([]ITunesAlbum, error) {
	endpoint := fmt.Sprintf("https://itunes.apple.com/search?term=%s&entity=album&limit=%d&country=%s",
		url.QueryEscape(query), limit, country)
	var payload struct {
		ResultCount int `json:"resultCount"`
		Results     []struct {
			CollectionID   int64  `json:"collectionId"`
			ArtistName     string `json:"artistName"`
			CollectionName string `json:"collectionName"`
			TrackCount     int    `json:"trackCount"`
			ReleaseDate    string `json:"releaseDate"`
			PrimaryGenre   string `json:"primaryGenreName"`
			ArtworkURL     string `json:"artworkUrl100"`
		} `json:"results"`
	}
	if err := itunesGet(endpoint, &payload); err != nil {
		return nil, err
	}

	albums := make([]ITunesAlbum, 0, payload.ResultCount)
	for _, r := range payload.Results {
		if r.CollectionID == 0 {
			continue
		}
		year := ""
		if len(r.ReleaseDate) >= 4 {
			year = r.ReleaseDate[:4]
		}
		albums = append(albums, ITunesAlbum{
			CollectionID: r.CollectionID,
			Artist:       strings.TrimSpace(r.ArtistName),
			Title:        strings.TrimSpace(r.CollectionName),
			TrackCount:   r.TrackCount,
			Year:         year,
			Genre:        r.PrimaryGenre,
			CoverURL:     r.ArtworkURL,
		})
	}
	return albums, nil
}

// ITunesAlbumMeta carries the album-level fields of a lookup.
type ITunesAlbumMeta struct {
	Artist   string
	Title    string
	CoverURL string
}

// ITunesAlbumTracks fetches the full track list of an album. The first
// returned result of a lookup is the album itself, the rest are its songs.
func ITunesAlbumTracks(collectionID int64) ([]ITunesAlbumTrack, ITunesAlbumMeta, error) {
	endpoint := fmt.Sprintf("https://itunes.apple.com/lookup?id=%d&entity=song&limit=200", collectionID)
	var payload struct {
		ResultCount int `json:"resultCount"`
		Results     []struct {
			WrapperType     string `json:"wrapperType"`
			TrackName       string `json:"trackName"`
			ArtistName      string `json:"artistName"`
			TrackTimeMillis int64  `json:"trackTimeMillis"`
			TrackNumber     int    `json:"trackNumber"`
			ArtworkURL      string `json:"artworkUrl100"`
		} `json:"results"`
	}
	if err := itunesGet(endpoint, &payload); err != nil {
		return nil, ITunesAlbumMeta{}, err
	}

	var meta ITunesAlbumMeta
	var tracks []ITunesAlbumTrack
	for i, r := range payload.Results {
		if i == 0 {
			meta.Artist = strings.TrimSpace(r.ArtistName)
			meta.Title = strings.TrimSpace(r.TrackName)
			// Upgrade the 100x100 artwork the API returns by default.
			meta.CoverURL = strings.ReplaceAll(strings.TrimSpace(r.ArtworkURL), "100x100", "1000x1000")
		}
		if r.WrapperType != "song" || strings.TrimSpace(r.TrackName) == "" {
			continue
		}
		track := ITunesAlbumTrack{
			Title:  strings.TrimSpace(r.TrackName),
			Artist: strings.TrimSpace(r.ArtistName),
			Number: r.TrackNumber,
		}
		if r.TrackTimeMillis > 0 {
			track.DurationSec = int(r.TrackTimeMillis / 1000)
		}
		tracks = append(tracks, track)
	}
	if len(tracks) == 0 {
		return nil, meta, fmt.Errorf("itunes lookup returned no songs for collection %d", collectionID)
	}
	return tracks, meta, nil
}

// ParseAppleAlbumID extracts the collection id from an Apple Music album URL.
func ParseAppleAlbumID(link string) (int64, bool) {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return 0, false
	}
	if !strings.HasSuffix(strings.ToLower(parsed.Host), "apple.com") {
		return 0, false
	}
	// Patterns: /album/<slug>/<id> and /album/<id> (query i= is a track).
	m := appleAlbumIDRegex.FindStringSubmatch(parsed.Path)
	if m == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

var appleAlbumIDRegex = regexp.MustCompile(`/album/(?:[^/]+/)?(\d{6,})`)

// DeezerSearchAlbums searches the Deezer catalog for albums (keyless).
type DeezerAlbum struct {
	ID         string
	Artist     string
	Title      string
	TrackCount int
	CoverURL   string
}

func DeezerSearchAlbums(query string, limit int) ([]DeezerAlbum, error) {
	client := &http.Client{Timeout: 20 * time.Second}
	endpoint := fmt.Sprintf("https://api.deezer.com/search/album?q=%s&limit=%d", url.QueryEscape(query), limit)
	resp, err := client.Get(endpoint)
	if err != nil {
		return nil, fmt.Errorf("deezer request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("deezer returned status %d", resp.StatusCode)
	}

	var payload struct {
		Data []struct {
			ID       int64  `json:"id"`
			Title    string `json:"title"`
			NbTracks int    `json:"nb_tracks"`
			CoverXL  string `json:"cover_xl"`
			Artist   struct {
				Name string `json:"name"`
			} `json:"artist"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}

	albums := make([]DeezerAlbum, 0, len(payload.Data))
	for _, r := range payload.Data {
		if r.ID == 0 || r.NbTracks == 0 {
			continue
		}
		albums = append(albums, DeezerAlbum{
			ID:         strconv.FormatInt(r.ID, 10),
			Artist:     strings.TrimSpace(r.Artist.Name),
			Title:      strings.TrimSpace(r.Title),
			TrackCount: r.NbTracks,
			CoverURL:   r.CoverXL,
		})
	}
	return albums, nil
}
