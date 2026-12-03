package kinopubapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRedactTokens(t *testing.T) {
	in := `{"access_token":"abc123","expires_in":86400,"token_type":"bearer","refresh_token":"def456"}`
	got := redactTokens(in)
	for _, secret := range []string{"abc123", "def456"} {
		if strings.Contains(got, secret) {
			t.Errorf("redactTokens kept %q: %s", secret, got)
		}
	}
	// The shape still has to be readable, which is the whole point of the line.
	if !strings.Contains(got, `"expires_in":86400`) || !strings.Contains(got, `"token_type":"bearer"`) {
		t.Errorf("redactTokens mangled the rest of the body: %s", got)
	}
}

func TestRedactTokens_DeviceCodeResponse(t *testing.T) {
	in := `{"code":"secret-device-code","user_code":"ABCD-EFGH","verification_uri":"https://kino.pub/device","interval":5}`
	got := redactTokens(in)
	if strings.Contains(got, "secret-device-code") || strings.Contains(got, "ABCD-EFGH") {
		t.Errorf("redactTokens kept a code: %s", got)
	}
	if !strings.Contains(got, "https://kino.pub/device") {
		t.Errorf("redactTokens dropped the verification URI: %s", got)
	}
}

// The debug hook is what writes to the container log. A token set must never
// reach it: the same credentials are encrypted at rest, and `docker logs` keeps
// whatever lands there until the container is recreated.
func TestOAuthDebugLineCarriesNoToken(t *testing.T) {
	const access = "live-access-token-value"
	const refresh = "live-refresh-token-value"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"` + access + `","refresh_token":"` + refresh + `","expires_in":86400}`))
	}))
	defer srv.Close()

	var lines []string
	c := New(srv.Client(), Tokens{}, WithDebug(func(m string) { lines = append(lines, m) }))
	c.host = srv.URL

	if _, err := c.PollDeviceToken(context.Background(), "device-code"); err != nil {
		t.Fatalf("PollDeviceToken: %v", err)
	}
	if len(lines) == 0 {
		t.Fatal("the debug hook was never called; the test proves nothing")
	}
	for _, l := range lines {
		if strings.Contains(l, access) || strings.Contains(l, refresh) {
			t.Errorf("a token reached the log: %s", l)
		}
	}
}
