package spotify

import (
	"os"
	"testing"
)

// TestGetMetadataLive exercises the real Spotify endpoints. Set
// SPOTIFY_TRACK_ID to run it, e.g.:
//
//	SPOTIFY_TRACK_ID=3khEEPRyBeOUabbmOPJzAG go test -run Live -v ./spotify/
func TestGetMetadataLive(t *testing.T) {
	id := os.Getenv("SPOTIFY_TRACK_ID")
	if id == "" {
		t.Skip("SPOTIFY_TRACK_ID not set; skipping live metadata test")
	}

	client := NewSpotifyClient()
	meta, err := client.GetMetadata("https://open.spotify.com/track/" + id)
	if err != nil {
		t.Fatalf("GetMetadata: %v", err)
	}
	t.Logf("graphql: artist=%q title=%q duration=%v isrc=%q",
		meta["artists"], meta["name"], meta["duration"], meta["isrc"])

	// Mirror the bot's backfill: the GraphQL artist is sometimes empty and
	// the gid endpoint must fill it in.
	artist, _ := meta["artists"].(string)
	if artist == "" {
		facts, err := client.GetTrackFacts(id)
		if err != nil {
			t.Fatalf("GetTrackFacts backfill: %v", err)
		}
		t.Logf("gid backfill: artist=%q durationMs=%d isrc=%q", facts.Artist, facts.DurationMs, facts.ISRC)
		artist = facts.Artist
	}

	if artist == "" {
		t.Error("no artist after gid backfill")
	}
}
