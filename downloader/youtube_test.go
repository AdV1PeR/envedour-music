package downloader

import "testing"

func candidates(ids ...string) []YTCandidate {
	out := make([]YTCandidate, 0, len(ids))
	for _, id := range ids {
		out = append(out, YTCandidate{ID: id, Title: "candidate " + id, DurationSec: 0})
	}
	return out
}

func TestPickYouTubeCandidatePrefersDurationMatch(t *testing.T) {
	cands := []YTCandidate{
		{ID: "wrong", Title: "GONE.Fludd - КОД ГИАС (sped up)", DurationSec: 95},
		{ID: "short", Title: "GONE.Fludd КОД ГИАС", DurationSec: 29},
		{ID: "right", Title: "GONE.Fludd — КОД ГИАС (аудио)", DurationSec: 167},
	}

	best := pickYouTubeCandidate(cands, "GONE.Fludd", "КОД ГИАС", 165)
	if best == nil || best.ID != "right" {
		t.Fatalf("expected the duration-matching candidate, got %+v", best)
	}
}

func TestPickYouTubeCandidateRejectsShortWithoutReference(t *testing.T) {
	cands := []YTCandidate{
		{ID: "short", Title: "Track", DurationSec: 29},
	}
	if best := pickYouTubeCandidate(cands, "Artist", "Track", 0); best != nil {
		t.Fatalf("expected rejection of a 29s candidate, got %+v", best)
	}
}

func TestPickYouTubeCandidateToleratesWordForms(t *testing.T) {
	cands := []YTCandidate{
		{ID: "inflected", Title: "Artist — Код Гиаса", DurationSec: 170},
	}
	best := pickYouTubeCandidate(cands, "Artist", "КОД ГИАС", 170)
	if best == nil || best.ID != "inflected" {
		t.Fatalf("prefix matching should accept «Гиаса» for «гиас»: %+v", best)
	}
}

func TestTokenMatchesPrefix(t *testing.T) {
	if !tokenMatches("код гиаса flac", "гиас") {
		t.Fatal("«гиас» should prefix-match «гиаса»")
	}
	if tokenMatches("olive branch", "live") {
		t.Fatal("prefix matching must not match mid-word")
	}
	if !tokenMatches("композитор", "компо") {
		t.Fatal("long tokens should prefix-match")
	}
	if tokenMatches("som", "someth") {
		t.Fatal("candidate must start with the token, not the other way")
	}
}

func TestRankYouTubeCandidatesRejectsJunkAndPrefersOfficial(t *testing.T) {
	cands := []YTCandidate{
		{ID: "reaction", Title: "GONE.Fludd - КОД ГИАС РЕАКЦИЯ", DurationSec: 900},
		{ID: "slowed", Title: "GONE.Fludd - КОД ГИАС (slowed + reverb)", DurationSec: 140},
		{ID: "fan", Title: "GONE.Fludd - КОД ГИАС", DurationSec: 140},
		{ID: "topic", Title: "GONE.Fludd - Topic - КОД ГИАС (Official Audio)", DurationSec: 140},
	}

	ranked := rankYouTubeCandidates(cands, "GONE.Fludd", "КОД ГИАС", 140)
	if len(ranked) == 0 {
		t.Fatal("expected ranked candidates")
	}
	if ranked[0].ID != "topic" {
		t.Fatalf("official audio should win, got %q", ranked[0].Title)
	}
	for _, r := range ranked {
		if r.ID == "reaction" || r.ID == "slowed" {
			t.Fatalf("junk candidate survived ranking: %+v", r)
		}
	}
}

func TestRankYouTubeCandidatesKeepsJunkWordsInRequestedTitle(t *testing.T) {
	// The requested track itself is a remix — remix uploads must survive.
	cands := []YTCandidate{
		{ID: "remix", Title: "Artist - Track Remix", DurationSec: 200},
	}
	ranked := rankYouTubeCandidates(cands, "Artist", "Track Remix", 200)
	if len(ranked) != 1 || ranked[0].ID != "remix" {
		t.Fatalf("requested-phrase words must not be treated as junk: %+v", ranked)
	}
}

func TestParseFlatSearchLineMultiPlatform(t *testing.T) {
	// Title contains a pipe — it must survive the split (title is last).
	line := "abc123|140|NA|https://soundcloud.com/x/track|Artist - Track | Free DL"
	cand, ok := parseFlatSearchLine(line, "soundcloud")
	if !ok {
		t.Fatal("line must parse")
	}
	if cand.Platform != "soundcloud" || cand.DurationSec != 140 {
		t.Fatalf("wrong candidate: %+v", cand)
	}
	if cand.Title != "Artist - Track | Free DL" {
		t.Fatalf("title with pipe mangled: %q", cand.Title)
	}
	if cand.URL != "https://soundcloud.com/x/track" {
		t.Fatalf("url lost: %q", cand.URL)
	}

	// Premieres are skipped outright.
	if _, ok := parseFlatSearchLine("id9|140|is_upcoming|https://youtu.be/id9|Premiere", "youtube"); ok {
		t.Fatal("premiere must be skipped")
	}
}

func TestPlatformTag(t *testing.T) {
	if PlatformTag("youtube") != "YT" {
		t.Fatalf("PlatformTag(youtube) = %q", PlatformTag("youtube"))
	}
	if PlatformTag("soundcloud") != "SC" {
		t.Fatalf("PlatformTag(soundcloud) = %q", PlatformTag("soundcloud"))
	}
}
