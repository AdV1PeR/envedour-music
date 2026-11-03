package spotify

import (
	"context"
	"fmt"
	"net/url"
	"testing"
)

func TestFilterTrackReadsStandardShape(t *testing.T) {
	track := map[string]interface{}{
		"id":   "3khEEPRyBeOUabbmOPJzAG",
		"name": "KICK BACK",
		"artists": map[string]interface{}{
			"items": []interface{}{
				map[string]interface{}{
					"profile": map[string]interface{}{"name": "Kenshi Yonezu"},
				},
			},
		},
		"duration": map[string]interface{}{"totalMilliseconds": float64(161146)},
	}
	filtered := FilterTrack(map[string]interface{}{"data": map[string]interface{}{"trackUnion": track}})

	if filtered["artists"] != "Kenshi Yonezu" {
		t.Fatalf("artists = %v", filtered["artists"])
	}
	if ms, ok := filtered["duration"].(float64); !ok || ms != 161146 {
		t.Fatalf("duration = %v", filtered["duration"])
	}
}

func TestFilterTrackFallsBackToAlternateShapes(t *testing.T) {
	// items[].name instead of items[].profile.name, plain duration number.
	track := map[string]interface{}{
		"id":       "abc",
		"name":     "Track",
		"artists":  map[string]interface{}{"items": []interface{}{map[string]interface{}{"name": "Artist One"}}},
		"duration": float64(241000),
	}
	filtered := FilterTrack(map[string]interface{}{"data": map[string]interface{}{"trackUnion": track}})

	if filtered["artists"] != "Artist One" {
		t.Fatalf("artists = %v", filtered["artists"])
	}
	if ms, ok := filtered["duration"].(float64); !ok || ms != 241000 {
		t.Fatalf("duration = %v", filtered["duration"])
	}
}

func TestTrackDurationMsHandlesMissing(t *testing.T) {
	if got := trackDurationMs(map[string]interface{}{}); got != 0 {
		t.Fatalf("trackDurationMs = %v, want 0", got)
	}
}

func TestIsAuthError(t *testing.T) {
	if !isAuthError(fmt.Errorf("%w: API query failed: HTTP 401 | {}", SpotifyError)) {
		t.Fatal("401 must be recognized as an auth error")
	}
	if !isAuthError(fmt.Errorf("%w: API query failed: HTTP 403 | {}", SpotifyError)) {
		t.Fatal("403 must be recognized as an auth error")
	}
	if isAuthError(fmt.Errorf("%w: API query failed: HTTP 500 | {}", SpotifyError)) {
		t.Fatal("500 must not be treated as an auth error")
	}
}

func TestIsTransientError(t *testing.T) {
	timeoutErr := &url.Error{Op: "Post", URL: "https://api-partner.spotify.com/x", Err: context.DeadlineExceeded}
	if !isTransientError(timeoutErr) {
		t.Fatal("client timeout must be transient")
	}
	if isTransientError(&url.Error{Op: "Post", URL: "https://x", Err: context.Canceled}) {
		t.Fatal("canceled context must not be retried")
	}
	if !isTransientError(fmt.Errorf("%w: API query failed: HTTP 502 | {}", SpotifyError)) {
		t.Fatal("502 must be transient")
	}
	if isTransientError(fmt.Errorf("%w: API query failed: HTTP 401 | {}", SpotifyError)) {
		t.Fatal("401 is an auth error, not transient")
	}
}
