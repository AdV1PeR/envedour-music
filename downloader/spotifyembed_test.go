package downloader

import "testing"

func TestSpotifyEmbedURLRegexAcceptsPlainAndEmbed(t *testing.T) {
	cases := []struct {
		url     string
		typ     string
		id      string
		matches bool
	}{
		{"https://open.spotify.com/album/2wDFDUxHnXAhCY682osJh6?si=x", "album", "2wDFDUxHnXAhCY682osJh6", true},
		{"https://open.spotify.com/embed/album/2wDFDUxHnXAhCY682osJh6", "album", "2wDFDUxHnXAhCY682osJh6", true},
		{"https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M", "playlist", "37i9dQZF1DXcBWIGoYBM5M", true},
		{"https://open.spotify.com/intl-ru/album/2wDFDUxHnXAhCY682osJh6", "album", "2wDFDUxHnXAhCY682osJh6", true},
		{"https://open.spotify.com/track/3khEEPRyBeOUabbmOPJzAG", "", "", false},
		{"https://example.com/album/123", "", "", false},
	}
	for _, tc := range cases {
		m := spotifyEmbedURLRegex.FindStringSubmatch(tc.url)
		if tc.matches {
			if m == nil || m[1] != tc.typ || m[2] != tc.id {
				t.Fatalf("%q: match = %v %v, want %s/%s", tc.url, m != nil, m, tc.typ, tc.id)
			}
		} else if m != nil {
			t.Fatalf("%q: unexpected match %v", tc.url, m)
		}
	}
}
