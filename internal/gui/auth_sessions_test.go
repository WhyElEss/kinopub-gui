package gui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	uaIPhone = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1"
	uaMac    = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36"
)

func loginAs(t *testing.T, g *authGate, ua string) string {
	t.Helper()
	r := loginReq()
	r.Header.Set("User-Agent", ua)
	token, err := g.login(r, "admin", testPassword, "")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	return token
}

func withCookie(method, path, token string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	r.Host = "127.0.0.1:8765"
	if token != "" {
		r.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
	}
	return r
}

func signedIn(g *authGate, token string) bool {
	return g.validSession(withCookie("GET", "/api/state", token))
}

// ---------------------------------------------------------------------------
// Surviving a restart
// ---------------------------------------------------------------------------

func TestSessionsSurviveARestart(t *testing.T) {
	hash := testHash(t) // one hash for every gate below: the salt is part of the binding
	store := filepath.Join(t.TempDir(), "sessions.json")

	first := newAuthGate(hash, "", nil)
	first.loadSessions(store)
	token := loginAs(t, first, uaIPhone)

	info, err := os.Stat(store)
	if err != nil {
		t.Fatalf("signing in did not write the store: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("store mode = %v, want 0600", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(store)
	if strings.Contains(string(raw), token) {
		t.Error("the store holds the token itself; it must hold only a hash of it")
	}

	second := newAuthGate(hash, "", nil)
	second.loadSessions(store)
	if !signedIn(second, token) {
		t.Error("after a restart the same cookie no longer signs in")
	}

	second.dropSession(withCookie("POST", "/api/auth/logout", token))
	third := newAuthGate(hash, "", nil)
	third.loadSessions(store)
	if signedIn(third, token) {
		t.Error("a sign-out was forgotten across a restart")
	}
}

func TestANewPasswordVoidsStoredSessions(t *testing.T) {
	hash := testHash(t)
	store := filepath.Join(t.TempDir(), "sessions.json")
	g := newAuthGate(hash, "", nil)
	g.loadSessions(store)
	token := loginAs(t, g, uaMac)
	saved, _ := os.ReadFile(store)

	other := newAuthGate(testHash(t), "", nil)
	other.loadSessions(store)
	if signedIn(other, token) {
		t.Error("a session survived a password change")
	}
	after, _ := os.ReadFile(store)
	if strings.Contains(string(after), hashToken(token)) {
		t.Error("the voided session is still in the file, merely ignored")
	}

	// The same for a second factor that lives in the environment.
	if err := os.WriteFile(store, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KINOPUB_AUTH_TOTP_SECRET", "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP")
	envGate := newAuthGate(hash, "", nil)
	envGate.loadSessions(store)
	if signedIn(envGate, token) {
		t.Error("a session survived a changed KINOPUB_AUTH_TOTP_SECRET")
	}
}

func TestACorruptStoreSignsNobodyInAndBreaksNothing(t *testing.T) {
	hash := testHash(t)
	store := filepath.Join(t.TempDir(), "sessions.json")
	if err := os.WriteFile(store, []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := newAuthGate(hash, "", nil)
	g.loadSessions(store)
	if g.sessionCount() != 0 {
		t.Errorf("sessionCount = %d from a corrupt file, want 0", g.sessionCount())
	}
	if token := loginAs(t, g, uaMac); !signedIn(g, token) {
		t.Error("a fresh sign-in does not work after a corrupt store")
	}
}

func TestWithoutAPasswordNothingIsWritten(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	g := newAuthGate("", "", nil)
	g.loadSessions(store)
	if _, err := os.Stat(store); err == nil {
		t.Error("a login-less install wrote a session store")
	}
}

// ---------------------------------------------------------------------------
// The list and signing others out
// ---------------------------------------------------------------------------

func TestSessionListAndRevoke(t *testing.T) {
	g := newTestGate(t, nil)
	mac := loginAs(t, g, uaMac)
	phone := loginAs(t, g, uaIPhone)
	tablet := loginAs(t, g, "")

	list := g.listSessions(withCookie("GET", "/api/auth/sessions", mac))
	if len(list) != 3 {
		t.Fatalf("listed %d sessions, want 3", len(list))
	}
	var mine, phoneID string
	current := 0
	for _, s := range list {
		if s.Current {
			current++
			mine = s.ID
		}
		if s.Agent == "Safari on iPhone" {
			phoneID = s.ID
		}
		if !s.Expires.Equal(s.Created.Add(sessionTTL)) {
			t.Errorf("expires %v is not created + lifetime", s.Expires)
		}
	}
	if current != 1 {
		t.Errorf("%d rows marked current, want 1", current)
	}
	body, _ := json.Marshal(list)
	for _, tok := range []string{mac, phone, tablet} {
		if strings.Contains(string(body), tok) {
			t.Error("the list carries a token")
		}
	}

	req := withCookie("POST", "/api/auth/sessions/revoke", mac)
	if err := g.revokeSession(req, mine); err != errRevokeOwnSession {
		t.Errorf("revoking this browser from the list: err = %v, want errRevokeOwnSession", err)
	}
	if err := g.revokeSession(req, phoneID); err != nil {
		t.Fatalf("revoking another browser: %v", err)
	}
	if signedIn(g, phone) {
		t.Error("the revoked browser is still signed in")
	}
	if !signedIn(g, mac) {
		t.Error("revoking another browser signed this one out")
	}
	if err := g.revokeSession(req, "ffffffffffffffff"); err != errNoSuchSession {
		t.Errorf("unknown id: err = %v, want errNoSuchSession", err)
	}
	if err := g.revokeSession(req, ""); err != errNoSuchSession {
		t.Errorf("empty id: err = %v, want errNoSuchSession", err)
	}

	if n := g.revokeOthers(req); n != 1 {
		t.Errorf("revokeOthers = %d, want 1", n)
	}
	if signedIn(g, tablet) {
		t.Error("everywhere-else left the tablet signed in")
	}
	if !signedIn(g, mac) {
		t.Error("everywhere-else signed out this browser too")
	}
}

func TestSessionRoutesNeedASignIn(t *testing.T) {
	s := newTestServer(t)
	s.auth = newTestGate(t, nil)
	h := s.requireAuth(s.mux)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, withCookie("GET", "/api/auth/sessions", ""))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("signed out: status = %d, want 401", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, withCookie("POST", "/api/auth/sessions/revoke-others", ""))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("signed out revoke-others: status = %d, want 401", w.Code)
	}

	token := loginAs(t, s.auth, uaMac)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, withCookie("GET", "/api/auth/sessions", token))
	if w.Code != http.StatusOK {
		t.Fatalf("signed in: status = %d, want 200", w.Code)
	}
	var resp SessionListResponseForTest
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.TTLDays != 30 || len(resp.Sessions) != 1 || !resp.Sessions[0].Current {
		t.Errorf("unexpected reply: %s", w.Body.String())
	}
}

type SessionListResponseForTest struct {
	TTLDays  int           `json:"ttlDays"`
	Sessions []sessionView `json:"sessions"`
}

// Turning the second factor on from the page must end every session that got
// in on the password alone — except the one that just proved a code.
func TestEnablingTwoFactorSignsOutOtherBrowsers(t *testing.T) {
	s := newTestServer(t)
	s.auth = newAuthGate(testHash(t), "", readTOTPConfig)
	mine := loginAs(t, s.auth, uaMac)
	other := loginAs(t, s.auth, uaIPhone)

	secret, err := generateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	s.auth.pendingSecret = secret
	s.auth.pendingAt = time.Now()
	code, err := totpCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest("POST", "/api/auth/totp/enable", strings.NewReader(`{"code":"`+code+`"}`))
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: authCookieName, Value: mine})
	w := httptest.NewRecorder()
	s.handleTOTPEnable(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("enable: status = %d, body %s", w.Code, w.Body.String())
	}
	if signedIn(s.auth, other) {
		t.Error("a browser signed in on the password alone survived turning two-factor on")
	}
	if !signedIn(s.auth, mine) {
		t.Error("the browser that just proved a code was signed out")
	}
}

func TestDescribeAgent(t *testing.T) {
	cases := map[string]string{
		uaIPhone: "Safari on iPhone",
		uaMac:    "Chrome on macOS",
		"":       "unknown browser",
	}
	for ua, want := range cases {
		if got := describeAgent(ua); got != want {
			t.Errorf("describeAgent(%q) = %q, want %q", ua, got, want)
		}
	}
}
