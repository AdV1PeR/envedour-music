package main

import "testing"

func TestFirstURLExtractsLink(t *testing.T) {
	if got := firstURL("лови https://music.apple.com/us/album/kick-back/1652781546?i=1652781547 спасибо"); got != "https://music.apple.com/us/album/kick-back/1652781546?i=1652781547" {
		t.Fatalf("firstURL = %q", got)
	}
	if got := firstURL("no links here"); got != "" {
		t.Fatalf("firstURL = %q, want empty", got)
	}
}

func TestIsYouTubeURL(t *testing.T) {
	yes := []string{
		"https://www.youtube.com/watch?v=abc",
		"https://youtu.be/abc?t=10",
		"https://music.youtube.com/watch?v=abc",
		"https://youtube-nocookie.com/embed/abc",
	}
	no := []string{
		"https://notyoutube.com/watch?v=abc",
		"https://fake.youtube.com.evil.ru/watch?v=abc",
		"https://music.apple.com/us/album/x/1?i=2",
		"not a url",
	}
	for _, u := range yes {
		if !isYouTubeURL(u) {
			t.Fatalf("isYouTubeURL(%q) = false, want true", u)
		}
	}
	for _, u := range no {
		if isYouTubeURL(u) {
			t.Fatalf("isYouTubeURL(%q) = true, want false", u)
		}
	}
}
