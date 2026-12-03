package gui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// apply is the one path in this program that overwrites its own executable.
// Verification used to be best-effort: no checksums.txt in the release, or no
// line for this asset, and the downloaded binary was installed on the strength
// of a size match alone.
func TestVerifyAsset(t *testing.T) {
	payload := []byte("a release binary")
	sum := sha256.Sum256(payload)
	good := hex.EncodeToString(sum[:])

	body := good + "  kinopub-gui-linux-arm64\n" +
		strings.Repeat("0", 64) + "  kinopub-gui-windows-amd64.exe\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	ctx := context.Background()
	client := srv.Client()

	t.Run("a matching line installs", func(t *testing.T) {
		if err := verifyAsset(ctx, client, srv.URL, "kinopub-gui-linux-arm64", good, "v1.2.3"); err != nil {
			t.Errorf("verifyAsset = %v, want nil", err)
		}
	})

	t.Run("no checksums.txt at all is a refusal", func(t *testing.T) {
		err := verifyAsset(ctx, client, "", "kinopub-gui-linux-arm64", good, "v1.2.3")
		if err == nil {
			t.Fatal("verifyAsset accepted a release with no checksums.txt")
		}
		if !strings.Contains(err.Error(), "checksums.txt") {
			t.Errorf("error = %v, want it to say why", err)
		}
	})

	t.Run("no line for this asset is a refusal", func(t *testing.T) {
		err := verifyAsset(ctx, client, srv.URL, "kinopub-gui-darwin-arm64", good, "v1.2.3")
		if err == nil {
			t.Fatal("verifyAsset accepted an asset that checksums.txt does not list")
		}
		if !strings.Contains(err.Error(), "no line for") {
			t.Errorf("error = %v, want it to say why", err)
		}
	})

	t.Run("a mismatch is a refusal", func(t *testing.T) {
		err := verifyAsset(ctx, client, srv.URL, "kinopub-gui-linux-arm64", strings.Repeat("f", 64), "v1.2.3")
		if err == nil {
			t.Fatal("verifyAsset accepted a hash that does not match")
		}
		if !strings.Contains(err.Error(), "checksum mismatch") {
			t.Errorf("error = %v, want it to say why", err)
		}
	})

	t.Run("the hash comparison ignores case", func(t *testing.T) {
		if err := verifyAsset(ctx, client, srv.URL, "kinopub-gui-linux-arm64", strings.ToUpper(good), "v1.2.3"); err != nil {
			t.Errorf("verifyAsset = %v, want nil", err)
		}
	})
}

// The self-updater must not point at upstream. Upstream's binaries carry none
// of this fork's authentication, so installing one would turn a
// password-protected server published through the tunnel into one with no
// accounts at all.
func TestUpdateRepoIsThisFork(t *testing.T) {
	if updateRepo != "WhyElEss/kinopub-gui" {
		t.Errorf("updateRepo = %q, want this fork", updateRepo)
	}
}
