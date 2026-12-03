package kinopub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
)

// The marker list used to hold bare status numbers — "429", "500", "502",
// "503", "504" — and a bare "eof". Any message containing those three digits
// matched, so a permanent failure whose text happened to carry a segment
// number or a byte count was retried for as long as the scheduler would allow.
func TestIsTransientDownloadError_NoFalsePositivesFromDigits(t *testing.T) {
	permanent := []error{
		errors.New("HTTP 404"),
		errors.New("master playlist returned HTTP 403"),
		fmt.Errorf("segment https://cdn.example/seg_00500.ts: HTTP 404"),
		errors.New("ffmpeg exited with status 1: 500 frames muxed"),
		errors.New("no media playlist for quality 429p"),
		errors.New("manifest has no variant at 504 kbps"),
		errors.New("invalid manifest"),
		context.Canceled,
	}
	for _, err := range permanent {
		if isTransientDownloadError(err) {
			t.Errorf("isTransientDownloadError(%q) = true, want false", err)
		}
	}
}

func TestIsTransientDownloadError_StillCatchesRealOnes(t *testing.T) {
	transient := []error{
		errors.New("HTTP 503"),
		errors.New("media playlist returned HTTP 429"),
		errors.New("HTTP 500"),
		errors.New("HTTP 502"),
		errors.New("HTTP 504"),
		errors.New("dial tcp 1.2.3.4:443: i/o timeout"),
		errors.New("read: connection reset by peer"),
		errors.New("lookup cdn.example: no such host"),
		errors.New("net/http: TLS handshake timeout"),
		context.DeadlineExceeded,
		io.EOF,
		io.ErrUnexpectedEOF,
		fmt.Errorf("segment 12: %w", io.ErrUnexpectedEOF),
		fmt.Errorf("fetch: %w", context.DeadlineExceeded),
	}
	for _, err := range transient {
		if !isTransientDownloadError(err) {
			t.Errorf("isTransientDownloadError(%q) = false, want true", err)
		}
	}
}

func TestIsTransientDownloadError_NilIsNotTransient(t *testing.T) {
	if isTransientDownloadError(nil) {
		t.Error("nil counted as transient")
	}
}
