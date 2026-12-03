package gui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

// What comes out of these archives is written with the executable bit set and
// then run, so a published hash is not optional.
func TestVerifyArchive(t *testing.T) {
	payload := []byte("an ffmpeg archive")
	raw := sha256.Sum256(payload)
	good := hex.EncodeToString(raw[:])

	list := good + "  ffmpeg-master-latest-linuxarm64-gpl.tar.xz\n" +
		strings.Repeat("1", 64) + "  ffmpeg-master-latest-win64-gpl.zip\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(list))
	}))
	defer srv.Close()

	ctx := context.Background()
	client := srv.Client()
	dl := depDownload{
		url:       "https://example.invalid/releases/download/latest/ffmpeg-master-latest-linuxarm64-gpl.tar.xz",
		checksums: srv.URL,
	}

	if err := verifyArchive(ctx, client, dl, good); err != nil {
		t.Errorf("verifyArchive = %v, want nil", err)
	}

	if err := verifyArchive(ctx, client, dl, strings.Repeat("a", 64)); err == nil {
		t.Error("verifyArchive accepted a hash that does not match")
	} else if !strings.Contains(err.Error(), "checksum mismatch") {
		t.Errorf("error = %v, want it to say why", err)
	}

	unlisted := dl
	unlisted.url = "https://example.invalid/releases/download/latest/ffmpeg-master-latest-linux64-gpl.tar.xz"
	if err := verifyArchive(ctx, client, unlisted, good); err == nil {
		t.Error("verifyArchive accepted a file the checksum list does not name")
	} else if !strings.Contains(err.Error(), "not listed") {
		t.Errorf("error = %v, want it to say why", err)
	}

	unreachable := dl
	unreachable.checksums = "http://127.0.0.1:1/checksums.sha256"
	if err := verifyArchive(ctx, client, unreachable, good); err == nil {
		t.Error("verifyArchive installed anyway when the checksum list could not be fetched")
	}

	// No published hash at all is the one case that passes through, and it is
	// deliberate: evermeet.cx publishes a detached GPG signature and no hash.
	none := dl
	none.checksums = ""
	if err := verifyArchive(ctx, client, none, good); err != nil {
		t.Errorf("verifyArchive = %v, want nil when the publisher offers no hash", err)
	}
}

// Both BtbN downloads must carry the checksum URL; a plan entry that quietly
// loses it would go back to installing an unverified build.
func TestFFmpegInstallPlan_BtbNDownloadsAreVerified(t *testing.T) {
	plan, ok := ffmpegInstallPlan()
	if !ok {
		t.Skipf("no automatic install plan for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	for _, dl := range plan {
		if strings.Contains(dl.url, "BtbN/FFmpeg-Builds") && dl.checksums == "" {
			t.Errorf("%s has no checksums URL", dl.url)
		}
	}
}
