package main

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func ffmpegBin() string {
	if bin := strings.TrimSpace(os.Getenv("FFMPEG_BIN")); bin != "" {
		return bin
	}
	return "ffmpeg"
}

// coverCapableExtensions lists containers that accept an embedded picture
// without re-encoding. For everything else only text tags are written.
var coverCapableExtensions = map[string]bool{
	".flac": true,
	".mp3":  true,
	".m4a":  true,
}

// buildTagArgs constructs the ffmpeg invocation that copies the audio stream
// unchanged into a fresh container while writing artist/title metadata and,
// for capable containers, attaching the cover as embedded art.
func buildTagArgs(inputPath, coverPath, outputPath, artist, title string) []string {
	args := []string{"-y", "-hide_banner", "-loglevel", "error", "-i", inputPath}

	ext := strings.ToLower(filepath.Ext(outputPath))
	if coverPath != "" && coverCapableExtensions[ext] {
		args = append(args,
			"-i", coverPath,
			"-map", "0:a", "-map", "1:v",
			"-c:v", "mjpeg", "-disposition:v", "attached_pic")
	} else {
		args = append(args, "-map", "0:a")
	}

	args = append(args,
		"-c:a", "copy",
		"-metadata", "artist="+artist,
		"-metadata", "title="+title)
	if ext == ".mp3" {
		args = append(args, "-id3v2_version", "3")
	}
	return append(args, outputPath)
}

// embedAudioMetadata writes the Spotify artist, title and cover into the audio
// file without re-encoding, then replaces the original. Tagging must never
// break an upload, so any failure returns the input path untouched.
func embedAudioMetadata(ctx context.Context, inputPath, artist, title, coverPath string) string {
	ext := filepath.Ext(inputPath)
	outputPath := strings.TrimSuffix(inputPath, ext) + ".tagged" + strings.ToLower(ext)

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegBin(), buildTagArgs(inputPath, coverPath, outputPath, artist, title)...)
	if output, err := cmd.CombinedOutput(); err != nil {
		log.Printf("Metadata embedding failed: %v: %s", err, strings.TrimSpace(string(output)))
		os.Remove(outputPath)
		return inputPath
	}
	stat, err := os.Stat(outputPath)
	if err != nil || stat.Size() == 0 {
		log.Printf("Metadata embedding produced no output; uploading the original")
		os.Remove(outputPath)
		return inputPath
	}
	if err := os.Rename(outputPath, inputPath); err != nil {
		// Keep only the tagged copy: the untagged original would linger.
		os.Remove(inputPath)
		return outputPath
	}
	return inputPath
}

// buildThumbnailArgs scales the cover to fit within Telegram's 320x320
// thumbnail limit.
func buildThumbnailArgs(inputPath, outputPath string) []string {
	return []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-i", inputPath,
		"-vf", "scale=320:320:force_original_aspect_ratio=decrease",
		"-frames:v", "1", "-q:v", "5", outputPath,
	}
}

// makeCoverThumbnail renders the downloaded cover as a small JPEG suitable for
// the Telegram audio thumbnail, which silently rejects larger images. It
// returns an empty string when the thumbnail cannot be produced.
func makeCoverThumbnail(coverPath, tmpDir string) string {
	thumbPath := filepath.Join(tmpDir, "cover_thumb.jpg")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegBin(), buildThumbnailArgs(coverPath, thumbPath)...)
	if output, err := cmd.CombinedOutput(); err != nil {
		log.Printf("Thumbnail generation failed: %v: %s", err, strings.TrimSpace(string(output)))
		return ""
	}
	if stat, err := os.Stat(thumbPath); err != nil || stat.Size() == 0 {
		return ""
	}
	return thumbPath
}
