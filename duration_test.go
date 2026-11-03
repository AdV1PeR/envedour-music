package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestParseFFprobeDuration(t *testing.T) {
	cases := []struct {
		input   string
		want    int
		wantErr bool
	}{
		{"193.495\n", 193, false},
		{"29.12", 29, false},
		{"59.9\n100.0\n", 60, false}, // only the first line counts
		{"N/A", 0, true},
		{"", 0, true},
		{"banana", 0, true},
		{"-5.0", 0, true},
	}
	for _, tc := range cases {
		got, err := parseFFprobeDuration(tc.input)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("parseFFprobeDuration(%q) expected error, got %d", tc.input, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("parseFFprobeDuration(%q) = %d, %v; want %d", tc.input, got, err, tc.want)
		}
	}
}

func TestDurationVerdict(t *testing.T) {
	// KICK BACK is 3:13; a 29-second Tidal preview must be rejected.
	if err := durationVerdict(29, 193); err == nil {
		t.Fatal("29s file must be rejected against a 193s expectation")
	}
	if err := durationVerdict(193, 193); err != nil {
		t.Fatalf("exact match rejected: %v", err)
	}
	if err := durationVerdict(205, 193); err != nil {
		t.Fatalf("within tolerance rejected: %v", err)
	}
	if err := durationVerdict(209, 193); err == nil {
		t.Fatal("16s deviation must be rejected")
	}
	// Unknown reference duration: anything under a minute is a rip.
	if err := durationVerdict(29, 0); err == nil {
		t.Fatal("29s file must be rejected when duration is unknown")
	}
	if err := durationVerdict(120, 0); err != nil {
		t.Fatalf("120s file rejected without expectation: %v", err)
	}
}

// TestValidateAudioDurationWithFFprobe runs the real ffprobe against generated
// audio when the tool is available.
func TestValidateAudioDurationWithFFprobe(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}

	dir := t.TempDir()
	short := filepath.Join(dir, "short.flac")
	full := filepath.Join(dir, "full.flac")

	generate := func(path, duration string) {
		out, err := exec.Command("ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "sine=frequency=440:duration="+duration, "-c:a", "flac", path).CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg: %v: %s", err, out)
		}
	}
	generate(short, "30")
	generate(full, "195")

	if err := validateAudioDuration(short, 193); err == nil {
		t.Fatal("30s file must be rejected against 193s")
	}
	if err := validateAudioDuration(full, 193); err != nil {
		t.Fatalf("195s file rejected: %v", err)
	}

	os.Remove(short)
	os.Remove(full)
}
