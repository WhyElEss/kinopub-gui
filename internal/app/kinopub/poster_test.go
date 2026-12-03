package kinopub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The poster URL comes from a scraped page and the file lands in the media
// library, so the body is bounded. io.Copy with no limit meant whatever the
// other end chose to send was written to the NAS disk.
func TestDownloadPoster_RefusesAnOversizePoster(t *testing.T) {
	chunk := make([]byte, 1<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		for i := 0; i < (maxPosterBytes>>20)+2; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	e, _, _ := newRetryTestEngine(newFakeHLS(nil), &fakePageScraper{playlist: makePlaylist(1)})
	dir := t.TempDir()
	_, err := e.downloadPoster(context.Background(), srv.URL, dir)
	if err == nil {
		t.Fatal("downloadPoster accepted a body over the cap; want an error")
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 0 {
		t.Errorf("%d file(s) left in the output folder: %v", len(left), left)
	}
}

func TestDownloadPoster_EmptyBodyIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	e, _, _ := newRetryTestEngine(newFakeHLS(nil), &fakePageScraper{playlist: makePlaylist(1)})
	dir := t.TempDir()
	if _, err := e.downloadPoster(context.Background(), srv.URL, dir); err == nil {
		t.Fatal("downloadPoster accepted an empty body; want an error")
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 0 {
		t.Errorf("%d file(s) left in the output folder: %v", len(left), left)
	}
}

// Two runs into the same series folder shared one fixed ".poster-cover.jpg",
// so one run's deferred os.Remove deleted the file the other was about to hand
// to ffmpeg. Each download now gets a name of its own.
func TestDownloadPoster_GivesEachDownloadItsOwnFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("JPEGDATA"))
	}))
	defer srv.Close()

	e, _, _ := newRetryTestEngine(newFakeHLS(nil), &fakePageScraper{playlist: makePlaylist(1)})
	dir := t.TempDir()

	first, err := e.downloadPoster(context.Background(), srv.URL, dir)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := e.downloadPoster(context.Background(), srv.URL, dir)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if first == second {
		t.Fatalf("both downloads used %q", first)
	}
	for _, p := range []string{first, second} {
		if filepath.Dir(p) != dir {
			t.Errorf("%q is not in %q", p, dir)
		}
		if !strings.HasSuffix(p, ".jpg") {
			t.Errorf("%q does not end .jpg; ffmpeg picks the cover codec from the name", p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %q: %v", p, err)
		}
		if string(data) != "JPEGDATA" {
			t.Errorf("%q = %q, want JPEGDATA", p, data)
		}
	}
}
