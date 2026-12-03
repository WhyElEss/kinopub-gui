package gui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Sessions that survive a restart, and the list of them on the Security panel.
//
// Upstream restarts rarely, but this fork is redeployed with `up -d --build`,
// and every one of those signed the phone out. The file sits beside totp.json
// in the config volume and holds a SHA-256 of each token, never the token: the
// volume is exactly what gets copied when the box is backed up or moved, and a
// copy of it must not be a copy of the cookies.

// lastSeen moves on every request; writing the file each time would put an SD
// card write behind every poster the catalogue loads. Losing up to this much
// of "last used" on a crash is harmless — expiry runs off Created, which is
// written at sign-in.
const persistLastSeenEvery = 10 * time.Minute

// sessionIDLen is how much of the key the panel shows and a revoke names:
// enough to tell rows apart, useless as a cookie.
const sessionIDLen = 16

func sessionStorePath() string {
	dir, err := configDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "sessions.json")
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// sessionKeyOf is the map key for the request's cookie, or "".
func sessionKeyOf(r *http.Request) string {
	c, err := r.Cookie(authCookieName)
	if err != nil || c.Value == "" {
		return ""
	}
	return hashToken(c.Value)
}

// sessionBinding fingerprints the credentials a session is issued under. A new
// password hash, or a changed KINOPUB_AUTH_TOTP_SECRET (both need a restart),
// voids every session on the next request. A second factor enrolled from the
// page is handled where it is enabled — see handleTOTPEnable.
func sessionBinding(passwordHash, envTOTP string) string {
	sum := sha256.Sum256([]byte("kinopub-session|" + passwordHash + "|" + envTOTP))
	return hex.EncodeToString(sum[:16])
}

func (g *authGate) expired(s *authSession, now time.Time) bool {
	return now.Sub(s.Created) > sessionTTL || s.Binding != g.binding
}

var sessionKeyPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// loadSessions turns persistence on and reads what a previous run left.
// Anything unreadable starts from nothing: failing closed costs one sign-in,
// failing open would be a session nobody issued.
func (g *authGate) loadSessions(path string) {
	if !g.enabled() || path == "" {
		return
	}
	now := g.clock()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.storePath = path

	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("auth: cannot read %s — starting with no sessions: %v", path, err)
		}
		return
	}
	var parsed struct {
		Sessions map[string]*authSession `json:"sessions"`
		// The last TOTP step accepted, so a restart does not hand a shoulder-
		// surfed code a second chance inside its own 30-second window.
		LastTOTPStep int64 `json:"lastTotpStep,omitempty"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		log.Printf("auth: %s is not valid JSON — starting with no sessions", path)
		return
	}
	// A step from the future is either a clock that moved back or a tampered
	// file; refusing it would lock the owner out, so it is simply ignored.
	if step := parsed.LastTOTPStep; step > 0 && step <= now.Unix()/totpStepSeconds {
		g.lastTOTPStep = step
		g.haveLastStep = true
	}
	dropped := 0
	for key, s := range parsed.Sessions {
		if s == nil || !sessionKeyPattern.MatchString(key) || s.Created.IsZero() ||
			s.Created.After(now) || g.expired(s, now) {
			dropped++
			continue
		}
		g.sessions[key] = s
		g.persistedAt[key] = s.LastSeen
	}
	if dropped > 0 {
		g.persistLocked()
	}
}

// persistLocked writes the sessions out. Called under mu. A failed write keeps
// the session working in memory; it just will not survive a restart.
func (g *authGate) persistLocked() {
	if g.storePath == "" {
		return
	}
	stored := map[string]any{"version": 1, "sessions": g.sessions}
	if g.haveLastStep {
		stored["lastTotpStep"] = g.lastTOTPStep
	}
	body, err := json.MarshalIndent(stored, "", "  ")
	if err == nil {
		err = os.MkdirAll(filepath.Dir(g.storePath), 0o755)
	}
	if err == nil {
		tmp := fmt.Sprintf("%s.tmp-%d", g.storePath, os.Getpid())
		if err = os.WriteFile(tmp, append(body, '\n'), 0o600); err == nil {
			err = os.Rename(tmp, g.storePath)
		}
	}
	if err != nil {
		log.Printf("auth: could not save sessions to %s: %v", g.storePath, err)
		return
	}
	for key, s := range g.sessions {
		g.persistedAt[key] = s.LastSeen
	}
}

// revokeOthers signs out every session except the request's own. Called when
// a second factor is switched on: a session opened with the password alone
// must not outlive the decision that the password alone is not enough.
func (g *authGate) revokeOthers(r *http.Request) int {
	if !g.enabled() {
		return 0
	}
	mine := sessionKeyOf(r)
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for key := range g.sessions {
		if key != mine {
			delete(g.sessions, key)
			n++
		}
	}
	if n > 0 {
		g.persistLocked()
	}
	return n
}

type sessionView struct {
	ID       string    `json:"id"`
	Agent    string    `json:"agent"`
	IP       string    `json:"ip"`
	Created  time.Time `json:"created"`
	LastSeen time.Time `json:"lastSeen"`
	Expires  time.Time `json:"expires"`
	Current  bool      `json:"current"`
}

func (g *authGate) listSessions(r *http.Request) []sessionView {
	mine := sessionKeyOf(r)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sweep(g.clock())
	out := make([]sessionView, 0, len(g.sessions))
	for key, s := range g.sessions {
		out = append(out, sessionView{
			ID:       key[:sessionIDLen],
			Agent:    s.Agent,
			IP:       s.IP,
			Created:  s.Created,
			LastSeen: s.LastSeen,
			Expires:  s.Created.Add(sessionTTL),
			Current:  key == mine,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out
}

var (
	errNoSuchSession    = errors.New("no such session — it may have ended already")
	errRevokeOwnSession = errors.New("that is this browser — use Sign out instead")
)

// revokeSession ends one session by the id the panel showed. Its own row is
// refused: that is what Sign out is for, and doing it here would pull the page
// out from under the tap that asked.
func (g *authGate) revokeSession(r *http.Request, id string) error {
	mine := sessionKeyOf(r)
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(id) != sessionIDLen {
		return errNoSuchSession
	}
	for key := range g.sessions {
		if key[:sessionIDLen] != id {
			continue
		}
		if key == mine {
			return errRevokeOwnSession
		}
		delete(g.sessions, key)
		g.persistLocked()
		return nil
	}
	return errNoSuchSession
}

// describeAgent turns a User-Agent into the name the list shows. Only the label
// is stored.
//
// Every pattern here is a literal substring, so this is strings.Contains and
// not a regexp. It used to call regexp.MustCompile INSIDE the function, once
// per alternative: up to nine compilations on every sign-in and on every
// render of the Security panel, for matches a substring search does.
func describeAgent(ua string) string {
	has := func(needles ...string) bool {
		for _, n := range needles {
			if strings.Contains(ua, n) {
				return true
			}
		}
		return false
	}
	browser := ""
	switch {
	case has("Edg/"):
		browser = "Edge"
	case has("Firefox/", "FxiOS/"):
		browser = "Firefox"
	case has("Chrome/", "CriOS/"):
		browser = "Chrome"
	case has("Safari/"):
		browser = "Safari"
	}
	osName := ""
	switch {
	case has("iPhone"):
		osName = "iPhone"
	case has("iPad"):
		osName = "iPad"
	case has("Android"):
		osName = "Android"
	case has("Mac OS X", "Macintosh"):
		osName = "macOS"
	case has("Windows"):
		osName = "Windows"
	case has("Linux"):
		osName = "Linux"
	}
	switch {
	case browser != "" && osName != "":
		return browser + " on " + osName
	case browser != "":
		return browser
	case osName != "":
		return osName
	}
	return "unknown browser"
}

// ---------------------------------------------------------------------------
// Routes — all behind requireAuth, since none of them is in authExempt.
// ---------------------------------------------------------------------------

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	if !s.requireLogin(w) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ttlDays":   int(sessionTTL / (24 * time.Hour)),
		"persisted": s.auth.storePath != "",
		"sessions":  s.auth.listSessions(r),
	})
}

func (s *Server) handleSessionRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.requireLogin(w) {
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request body")
		return
	}
	switch err := s.auth.revokeSession(r, body.ID); {
	case errors.Is(err, errNoSuchSession):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errRevokeOwnSession):
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		log.Printf("auth: session %s signed out from %s", body.ID, clientIP(r))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func (s *Server) handleSessionRevokeOthers(w http.ResponseWriter, r *http.Request) {
	if !s.requireLogin(w) {
		return
	}
	n := s.auth.revokeOthers(r)
	if n > 0 {
		log.Printf("auth: %d other session(s) signed out from %s", n, clientIP(r))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": n})
}
