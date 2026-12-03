package gui

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateFFmpegArgs_AcceptsSettings(t *testing.T) {
	ok := [][]string{
		{"-threads", "2"},
		{"-c:v", "libx264", "-crf", "20", "-preset", "slow"},
		{"-vf", "scale=iw/2:ih/2"},
		{"-map", "0:a"},
		{"-metadata", "comment=kept by hand"},
		{"-max_muxing_queue_size", "1024"},
		{"-aspect", "16:9"},
		{"-ss", "-1"},
		{"-y"},
		nil,
	}
	for _, args := range ok {
		if err := validateFFmpegArgs(args); err != nil {
			t.Errorf("validateFFmpegArgs(%v) = %v, want nil", args, err)
		}
	}
}

func TestValidateFFmpegArgs_RefusesFileAccess(t *testing.T) {
	bad := [][]string{
		// Another input: reads a file of the attacker's choosing.
		{"-i", "/config/kinopub/credentials.enc"},
		{"-i", "credentials.enc"},
		// A second output: writes a file of the attacker's choosing.
		{"/media/owned.mkv"},
		{"-c", "copy", "/media/owned.mkv"},
		{"owned.mkv"},
		// Paths and URLs in any position.
		{"-passlogfile", "/tmp/x"},
		{"-attach", "/etc/passwd"},
		{"-protocol_whitelist", "file,http"},
		{"-safe", "0"},
		{"-f", "concat", "-i", "list.txt"},
		{"-vf", "movie=/config/kinopub/gui.json"},
		{"-vf", "amovie=/etc/hostname"},
		{"-stats_period", "x=/etc/passwd"},
		{"-i", "file:/etc/passwd"},
		{"-i", "http://example.invalid/x"},
		{"-i", "pipe:0"},
		{"~/secret.mkv"},
		{"./out.mkv"},
		{"../out.mkv"},
	}
	for _, args := range bad {
		if err := validateFFmpegArgs(args); err == nil {
			t.Errorf("validateFFmpegArgs(%v) = nil, want an error", args)
		}
	}
}

// A request may not choose the program to run: ffmpegPath used to be a field of
// RunRequest and reached exec.CommandContext, so a session was enough to run
// anything. The field is gone; a body that still carries it is ignored.
func TestBuildRunConfig_IgnoresFFmpegPathInBody(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	var req RunRequest
	body := `{"url":"https://kino.pub/item/view/1","ffmpegPath":"/bin/sh","ffmpegArgs":"-threads 2"}`
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	cfg, err := buildRunConfig(req)
	if err != nil {
		t.Fatalf("buildRunConfig: %v", err)
	}
	if cfg.FFmpegPath != "ffmpeg" {
		t.Errorf("FFmpegPath = %q, want %q", cfg.FFmpegPath, "ffmpeg")
	}
}

func TestBuildRunConfig_RefusesDangerousFFmpegArgs(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	_, err := buildRunConfig(RunRequest{
		URL:        "https://kino.pub/item/view/1",
		FFmpegArgs: `-i /config/kinopub/credentials.enc`,
	})
	if err == nil {
		t.Fatal("buildRunConfig accepted an extra -i; want a refusal")
	}
	if !strings.Contains(err.Error(), "ffmpeg argument") {
		t.Errorf("error = %v, want it to name the offending argument", err)
	}
}
