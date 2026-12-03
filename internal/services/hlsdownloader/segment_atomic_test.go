package hlsdownloader

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ZioSHik/kinopub-gui/internal/domain"
)

// A segment file appears only when the whole body has arrived: the download
// writes a ".part" file and renames it. The resume scan trusts a segment's mere
// presence, so a truncated file under the final name would be spliced into the
// finished video and never noticed.
func TestFetchSegment_RenamesOnlyWhenComplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("12345678"))
	}))
	defer srv.Close()

	d := newTestDownloader(t, srv.Client())
	out := filepath.Join(t.TempDir(), "seg_00000.ts")

	n, err := d.fetchSegment(context.Background(), srv.URL, out)
	if err != nil {
		t.Fatalf("fetchSegment: %v", err)
	}
	if n != 8 {
		t.Errorf("n = %d, want 8", n)
	}
	if _, err := os.Stat(out); err != nil {
		t.Errorf("segment missing after a complete fetch: %v", err)
	}
	if _, err := os.Stat(out + partSuffix); !os.IsNotExist(err) {
		t.Errorf(".part file left behind: %v", err)
	}
}

// A body shorter than the announced Content-Length is a truncated segment. It
// must leave nothing under the final name — otherwise resume would skip it.
func TestFetchSegment_ShortBodyLeavesNoSegment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("only ten!!"))
		// Closing with the promised bytes unsent is what a cut-off CDN response
		// looks like.
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer srv.Close()

	d := newTestDownloader(t, srv.Client())
	out := filepath.Join(t.TempDir(), "seg_00000.ts")

	if _, err := d.fetchSegment(context.Background(), srv.URL, out); err == nil {
		t.Fatal("fetchSegment accepted a short body; want an error")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("a truncated segment was left under the final name: %v", err)
	}
	if _, err := os.Stat(out + partSuffix); !os.IsNotExist(err) {
		t.Errorf(".part file left behind: %v", err)
	}
}

func TestFetchSegment_EmptyBodyIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := newTestDownloader(t, srv.Client())
	out := filepath.Join(t.TempDir(), "seg_00000.ts")

	_, err := d.fetchSegment(context.Background(), srv.URL, out)
	if err == nil {
		t.Fatal("fetchSegment accepted an empty body; want an error")
	}
	if !strings.Contains(err.Error(), "empty segment") {
		t.Errorf("error = %v, want it to say the segment was empty", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("an empty segment was written: %v", err)
	}
}

// A ".part" file is what a run cut short leaves behind. The next attempt sweeps
// it up instead of counting it as downloaded.
func TestDownloadEpisode_ResumeRemovesPartFiles(t *testing.T) {
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=1280x720\nmedia.m3u8\n"
	media := "#EXTM3U\n#EXT-X-TARGETDURATION=4\n#EXTINF:4.0,\nseg0.ts\n#EXTINF:4.0,\nseg1.ts\n#EXT-X-ENDLIST\n"
	srv := hlsTestServer(t, map[string]string{
		"/master.m3u8": master,
		"/media.m3u8":  media,
		"/seg0.ts":     "aaaa",
		"/seg1.ts":     "bbbb",
	})

	dir := t.TempDir()
	outPath := filepath.Join(dir, "ep.ts")
	videoDir := filepath.Join(outPath+".hls-tmp", "video")
	if err := os.MkdirAll(videoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(videoDir, "seg_00000.ts"+partSuffix)
	if err := os.WriteFile(stale, []byte("tr"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := newTestDownloader(t, srv.Client())
	res, err := d.DownloadEpisode(context.Background(), srv.URL+"/master.m3u8",
		"720p", outPath, domain.EpisodeKey{Season: 1, Episode: 1}, nil)
	if err != nil {
		t.Fatalf("DownloadEpisode: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale .part file survived the run: %v", err)
	}
	got, err := os.ReadFile(res.VideoPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "aaaabbbb" {
		t.Errorf("video = %q, want both segments re-downloaded in full", got)
	}
}
