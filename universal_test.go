package main

import (
	"testing"

	"envedour-music/downloader"
	"envedour-music/spotify"
)

func TestMergeFoundTracksOrdersAndDedupes(t *testing.T) {
	spotifyRows := []spotify.SearchResult{
		{ID: "sp1", Artists: "GONE.Fludd", Name: "КОД ГИАС", Duration: "2:05"},
	}
	directRows := []downloader.YTCandidate{
		{ID: "yt1", Title: "GONE.Fludd - КОД ГИАС", DurationSec: 125, Platform: "youtube", URL: "u1"},
		{ID: "yt1dup", Title: "GONE.Fludd - КОД ГИАС", DurationSec: 125, Platform: "youtube", URL: "u1b"},
		{ID: "sc1", Title: "код гиас soundcloud версия", DurationSec: 130, Platform: "soundcloud", URL: "u2"},
	}

	merged := mergeFoundTracks(queryTokenList("код гиас"), spotifyRows, directRows)

	if len(merged) != 3 {
		t.Fatalf("expected 3 rows (duplicate dropped), got %d: %+v", len(merged), merged)
	}
	if merged[0].Kind != "spotify" || merged[0].ID != "sp1" {
		t.Fatalf("spotify row must come first at equal score: %+v", merged[0])
	}
	for _, row := range merged {
		if row.Title == "" {
			t.Fatalf("row without title: %+v", row)
		}
	}
}

func TestQueryTokenList(t *testing.T) {
	if got := len(queryTokenList("Код Гиас")); got != 2 {
		t.Fatalf("tokens = %d, want 2", got)
	}
	if got := len(queryTokenList("   ")); got != 0 {
		t.Fatalf("empty query tokens = %d", got)
	}
}
