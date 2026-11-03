package main

import (
	"strings"
	"testing"
)

func argsContain(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func TestBuildTagArgsEmbedsCoverForFLAC(t *testing.T) {
	args := buildTagArgs("/tmp/a - b.flac", "/tmp/cover.jpg", "/tmp/out.flac", "Kenshi Yonezu", "KICK BACK")

	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "artist=Kenshi Yonezu") || !strings.Contains(joined, "title=KICK BACK") {
		t.Fatalf("metadata flags missing: %s", joined)
	}
	if !argsContain(args, "attached_pic") || !argsContain(args, "mjpeg") {
		t.Fatalf("cover attachment flags missing: %s", joined)
	}
	if argsContain(args, "-id3v2_version") {
		t.Fatalf("id3v2 flag must not appear for FLAC: %s", joined)
	}
	if !argsContain(args, "-c:a") || !argsContain(args, "copy") {
		t.Fatalf("audio stream must be copied, not re-encoded: %s", joined)
	}
}

func TestBuildTagArgsUsesID3v2ForMP3(t *testing.T) {
	args := buildTagArgs("/tmp/a.mp3", "/tmp/cover.jpg", "/tmp/out.mp3", "Artist", "Title")
	if !argsContain(args, "-id3v2_version") || !argsContain(args, "3") {
		t.Fatalf("id3v2_version 3 missing: %s", strings.Join(args, " "))
	}
}

func TestBuildTagArgsSkipsCoverForIncapableContainers(t *testing.T) {
	args := buildTagArgs("/tmp/a.wav", "/tmp/cover.jpg", "/tmp/out.wav", "Artist", "Title")
	if argsContain(args, "attached_pic") || argsContain(args, "mjpeg") {
		t.Fatalf("WAV must not receive an attached picture: %s", strings.Join(args, " "))
	}
	if !argsContain(args, "-metadata") {
		t.Fatalf("text tags still expected: %s", strings.Join(args, " "))
	}
}

func TestBuildTagArgsWithoutCover(t *testing.T) {
	args := buildTagArgs("/tmp/a.flac", "", "/tmp/out.flac", "Artist", "Title")
	if argsContain(args, "attached_pic") || argsContain(args, "mjpeg") {
		t.Fatalf("no cover supplied, picture flags unexpected: %s", strings.Join(args, " "))
	}
}

func TestBuildThumbnailArgsFitsTelegramLimit(t *testing.T) {
	args := buildThumbnailArgs("/tmp/cover.jpg", "/tmp/thumb.jpg")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "scale=320:320:force_original_aspect_ratio=decrease") {
		t.Fatalf("thumbnail scale filter missing: %s", joined)
	}
	if !argsContain(args, "-frames:v") || !argsContain(args, "1") {
		t.Fatalf("single frame expected: %s", joined)
	}
}
