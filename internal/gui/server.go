package gui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ZioSHik/kinopub-gui/internal/domain"
	"github.com/ZioSHik/kinopub-gui/internal/services/kinopubapi"
)

// Server hosts the REST API, the SSE event stream and the embedded SPA.
type Server struct {
	version  string
	static   fs.FS
	hub      *Hub
	mgr      *JobManager
	settings *settingsStore
	watches  *watchList
	// watchCheckMu makes one followed title's check atomic, and watchSweepMu
	// keeps two sweeps from overlapping. Both exist because the decision "this
	// episode is not queued yet" and the queueing itself were far apart — a
	// kino.pub round trip and a walk of the whole library apart — so two checks
	// could both queue the same episode, and the two downloads then share one
	// work path and write over each other.
	watchCheckMu sync.Mutex
	watchSweepMu sync.Mutex
	// findNew is findNewEpisodes, behind a field so a test can stand in for it.
	findNew func(context.Context, Watch) ([]string, int, int, error)
	updater *updateChecker
	tools    *toolInstaller
	restart  func() // set by main to re-exec the freshly installed binary
	mux      *http.ServeMux

	// allowLAN opens the guard to private-network hosts (-lan); selfUpdate is
	// cleared by -no-self-update so a packaged/containerised build cannot
	// replace its own binary underneath the image.
	allowLAN   bool
	selfUpdate bool

	// publicHost is the one public name this server may be addressed by
	// (-public-host, e.g. a Cloudflare Tunnel hostname). Empty unless asked
	// for, and main refuses to set it without a configured password: an
	// unauthenticated kinopub-gui on a public hostname is the one failure that
	// must be impossible.
	publicHost string

	// auth is the login. Nil-safe: without a password hash in the environment
	// it reports disabled and every request goes through, which is upstream's
	// behaviour.
	auth *authGate

	// kino.pub official-API device login (background poll) state.
	kpMu    sync.Mutex
	kpLogin *kpLoginSession

	// kpLogoutGen is bumped on every logout. Each cached client captures the
	// generation at build time and refuses to persist refreshed tokens once it
	// changes, so a late background refresh can't resurrect a cleared session.
	kpLogoutGen atomic.Int64

	// Cached discovery client (one per server so refreshes serialize). Shared by
	// discovery, preview and the download engine so all token refreshes funnel
	// through one client's mutex (kino.pub rotates the refresh token each time).
	kpClientMu     sync.Mutex
	kpClientCached *kinopubapi.Client

	// Per-process secret signing the in-app player's HLS proxy URLs, so the
	// proxy only fetches URLs this server itself produced (not an open proxy).
	hlsKey []byte
	// hlsSem bounds concurrent upstream fetches to kino.pub's CDN: hls.js loads
	// every audio/video rendition playlist at once, and the CDN rate-limits the
	// burst with transient 403s. Smoothing the burst keeps playback reliable.
	hlsSem chan struct{}

	// uhdOK caches that this device's 4K/HEVC support has been enabled, so the
	// API includes 2160p files. Enabled lazily on first catalog/stream use.
	uhdMu sync.Mutex
	uhdOK bool
}

// NewServer builds the HTTP handler. static is the embedded frontend (rooted at
// the build output directory).
func NewServer(version string, static fs.FS) *Server {
	cleanupOldExecutable()    // remove a leftover binary from a previous self-update
	ensureManagedBinOnPath()  // so a previously installed ffmpeg/ffprobe is found
	ensureSystemToolsOnPath() // so a system ffmpeg (Homebrew, …) is found from a .app launch
	hub := newHub()
	s := &Server{
		version:    version,
		static:     static,
		hub:        hub,
		mgr:        newJobManager(hub),
		settings:   newSettingsStore(),
		watches:    newWatchList(),
		updater:    newUpdateChecker(version),
		tools:      &toolInstaller{},
		hlsKey:     randomKey(32),
		hlsSem:     make(chan struct{}, 4),
		selfUpdate: true,
	}
	// One seam, so a test can prove the serialization in checkWatch without an
	// API client: the real work of a check goes through this field.
	s.findNew = s.findNewEpisodes
	// The login, if one is configured. Built here rather than in main so tests
	// and the tray build get the same server either way.
	s.auth = newAuthGate(
		os.Getenv("KINOPUB_AUTH_PASSWORD_HASH"),
		os.Getenv("KINOPUB_AUTH_USER"),
		readTOTPConfig,
	)
	// Beside totp.json in the config dir, so a redeploy keeps the phone signed
	// in. A no-op when no password is configured.
	s.auth.loadSessions(sessionStorePath())
	// Teach the scheduler how to launch a job: resolve the single shared API
	// client (nil when not signed in → run() fails the job with a clear message)
	// and start the run goroutine. Sharing one client across discovery and every
	// download serializes refresh-token rotations through its mutex (kino.pub
	// invalidates the old token on each refresh, so independent clients would
	// lock the account out).
	s.mgr.startFn = func(j *Job) {
		apiClient, _ := s.kpClient()
		// A job can sit in the queue — or on pause — for hours after the settings
		// that describe how it should run were changed. Re-read them here, at the
		// moment it actually starts, unless this job carries values typed into
		// Advanced options for itself.
		cfg := j.cfg
		if j.followDefaults {
			cur := s.settings.get()
			cfg = withTuning(cfg, cur.Concurrency, cur.Retries, cur.MinIntervalMS, cur.Proxy)
			j.mu.Lock()
			j.cfg = cfg
			j.mu.Unlock()
			s.mgr.markPersistDirty()
		}
		go s.mgr.run(context.Background(), j, cfg, j.seedTitles, j.title, j.posterURL, apiClient)
	}
	s.mgr.setMaxActive(s.settings.get().MaxActiveJobs)
	// Restore the persisted queue: downloads interrupted by a restart come back
	// as paused cards (failed ones keep their error) with Resume/Retry working —
	// the engine skips completed episodes and continues partial .hls-tmp segments.
	s.mgr.attachStore(newJobStore())
	s.routes()
	return s
}

// SetRestart registers a function the server calls to re-exec the process after
// an in-place update has been installed.
func (s *Server) SetRestart(fn func()) { s.restart = fn }

// SetSelfUpdate enables or disables the in-app updater (on by default).
func (s *Server) SetSelfUpdate(v bool) { s.selfUpdate = v }

// Handler returns the root http.Handler.
//
// Upstream has no login of its own: local features (Library, Doctor, Settings,
// the folder picker) work without signing in, and only kino.pub operations fail
// with a clear error when no credentials are available. This fork adds one —
// see auth.go — which is off unless KINOPUB_AUTH_PASSWORD_HASH is set. When it
// is, everything under /api/ except the login routes needs a session, and the
// static bundle stays open because it IS the login form.
//
// All routes sit behind guardLocalOnly, which protects this credential-holding
// server from web pages: it rejects requests whose Host is not a loopback
// address (defeating DNS-rebinding) and cross-origin requests carrying a foreign
// Origin (defeating a malicious site's direct fetch to 127.0.0.1). SetAllowLAN
// widens the accepted Hosts to the local network; see hostAllowed for the
// trade-off that makes.
func (s *Server) Handler() http.Handler {
	var h http.Handler = s.requireAuth(s.mux)
	if s.auth.enabled() {
		// Only worth sending once a login exists — which is also the only case
		// where this server is meant to be reachable from a browser that did
		// not come from the LAN. A CSP on a loopback-only install would be a
		// new way to break the player for no gain.
		h = securityHeaders(h)
	}
	return guardLocalOnly(h, s.allowLAN, s.publicHost)
}

// SetPublicHost names the single public hostname the server accepts (a
// Cloudflare Tunnel origin). Callers must have verified a password is
// configured — see cmd/kinopub-gui.
func (s *Server) SetPublicHost(h string) { s.publicHost = strings.ToLower(strings.TrimSpace(h)) }

// AuthEnabled reports whether a password is configured, so main can refuse to
// publish a login-less server and can say what it is serving.
func (s *Server) AuthEnabled() bool { return s.auth.enabled() }

// TOTPEnabled reports whether a second factor is in force right now, for the
// startup banner.
func (s *Server) TOTPEnabled() bool { return s.auth.totpRequired() }

// SetAllowLAN opens the server to other machines on the local network (see
// hostAllowed). Off by default; the -lan flag turns it on for a home-server
// install, where the LAN itself is the trust boundary.
func (s *Server) SetAllowLAN(v bool) { s.allowLAN = v }

// guardLocalOnly wraps the mux with anti-rebinding / anti-CSRF checks suitable
// for a loopback-only control server. With allowLAN set, private-network hosts
// are accepted too.
func guardLocalOnly(next http.Handler, allowLAN bool, publicHost string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostAllowed(r.Host, allowLAN, publicHost) {
			msg := "forbidden: this server only accepts loopback requests"
			if !allowLAN {
				msg += " (start it with -lan to allow your local network)"
			}
			writeErr(w, http.StatusForbidden, msg)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !originAllowed(origin, r.Host, allowLAN, publicHost) {
			writeErr(w, http.StatusForbidden, "forbidden: cross-origin request")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// originAllowed reports whether a request's Origin is acceptable. It accepts an
// exact host match, or any host the Host header itself would be accepted as — so
// localhost ↔ 127.0.0.1 ↔ ::1 mixups and the Vite dev proxy work without
// weakening security: a real cross-site Origin (an external domain) is still
// rejected, and the hostAllowed(r.Host) check above already defeats
// DNS-rebinding for the loopback-only case.
func originAllowed(origin, host string, allowLAN bool, publicHost string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Host == host {
		return true
	}
	return hostAllowed(u.Host, allowLAN, publicHost)
}

// hostAllowed reports whether a Host header may reach the server: loopback
// always, plus private-network and mDNS/single-label names when LAN access is
// enabled.
//
// Accepting a private-IP Host deliberately gives up the DNS-rebinding defense
// for those addresses — a public name CAN resolve to 192.168.x.y. That is the
// trade the -lan flag makes explicit: on a home LAN, anyone who can reach the
// port can already use this server, since it has no user accounts.
func hostAllowed(host string, allowLAN bool, publicHost string) bool {
	if isLoopbackHost(host) {
		return true
	}
	if publicHost != "" && isPublicHost(host, publicHost) {
		return true
	}
	return allowLAN && isPrivateHost(host)
}

// isPublicHost reports whether a Host header names the one public hostname this
// server was told to answer to. The port is ignored — the tunnel forwards the
// name the browser typed, and a browser omits :443.
//
// This is the ONLY way a name that public DNS can resolve gets through, and it
// is what -public-host buys. It gives up the DNS-rebinding defence for that one
// name, which is why main refuses to set it unless a password is configured:
// from then on a session, not the Host header, is what grants access.
func isPublicHost(host, publicHost string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	return strings.EqualFold(h, publicHost)
}

// isPrivateHost reports whether a Host header names a machine that can only
// exist on the local network: an RFC1918 / link-local / unique-local IP, an
// mDNS ".local" name, or a bare single-label hostname (which public DNS cannot
// serve).
func isPrivateHost(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	if h == "" {
		return false
	}
	if strings.HasSuffix(strings.ToLower(h), ".local") {
		return true
	}
	return !strings.Contains(h, ".")
}

// isLoopbackHost reports whether the Host header refers to a loopback address.
// An empty Host (HTTP/1.0 or some proxies) is accepted because the listener
// itself is bound to loopback.
func isLoopbackHost(host string) bool {
	if host == "" {
		return true
	}
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func (s *Server) routes() {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("GET /api/events", s.handleEvents)

	// This server's own login (not kino.pub's). The first three are reachable
	// without a session — see authExempt — because the page they serve IS the
	// login form.
	mux.HandleFunc("GET /api/auth/meta", s.handleAuthMeta)
	mux.HandleFunc("POST /api/auth/login", s.handleAuthLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("GET /api/auth/totp", s.handleTOTPStatus)
	mux.HandleFunc("POST /api/auth/totp/begin", s.handleTOTPBegin)
	mux.HandleFunc("POST /api/auth/totp/enable", s.handleTOTPEnable)
	mux.HandleFunc("POST /api/auth/totp/disable", s.handleTOTPDisable)
	mux.HandleFunc("GET /api/auth/sessions", s.handleSessions)
	mux.HandleFunc("POST /api/auth/sessions/revoke", s.handleSessionRevoke)
	mux.HandleFunc("POST /api/auth/sessions/revoke-others", s.handleSessionRevokeOthers)

	// kino.pub official-API (device-code) auth.
	mux.HandleFunc("GET /api/kp/status", s.handleKPStatus)
	mux.HandleFunc("GET /api/kp/user", s.handleKPUser)
	mux.HandleFunc("POST /api/kp/login", s.handleKPLogin)
	mux.HandleFunc("POST /api/kp/logout", s.handleKPLogout)

	// Discovery (search / tops / catalog / collections / item details).
	mux.HandleFunc("GET /api/discover/search", s.handleDiscoverSearch)
	mux.HandleFunc("GET /api/discover/items", s.handleDiscoverItems)
	mux.HandleFunc("GET /api/discover/collections", s.handleDiscoverCollections)
	mux.HandleFunc("GET /api/discover/collection", s.handleDiscoverCollection)
	mux.HandleFunc("GET /api/discover/bookmarks", s.handleDiscoverBookmarks)
	mux.HandleFunc("GET /api/discover/bookmark", s.handleDiscoverBookmark)
	mux.HandleFunc("GET /api/discover/genres", s.handleDiscoverGenres)
	mux.HandleFunc("GET /api/discover/countries", s.handleDiscoverCountries)
	mux.HandleFunc("GET /api/discover/history", s.handleDiscoverHistory)
	mux.HandleFunc("GET /api/discover/watching", s.handleDiscoverWatching)
	mux.HandleFunc("GET /api/discover/item", s.handleDiscoverItem)
	mux.HandleFunc("GET /api/discover/similar", s.handleDiscoverSimilar)
	mux.HandleFunc("GET /api/discover/stream", s.handleDiscoverStream)
	mux.HandleFunc("POST /api/discover/marktime", s.handleDiscoverMarkTime)
	mux.HandleFunc("GET /api/hls", s.handleHLSProxy)

	mux.HandleFunc("GET /api/ffmpeg", s.handleFFmpeg)

	mux.HandleFunc("GET /api/deps", s.handleDeps)
	mux.HandleFunc("POST /api/deps/install", s.handleDepsInstall)

	mux.HandleFunc("GET /api/update", s.handleUpdateCheck)
	mux.HandleFunc("POST /api/update/apply", s.handleUpdateApply)

	mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/settings", s.handlePutSettings)

	mux.HandleFunc("POST /api/preview", s.handlePreview)

	mux.HandleFunc("GET /api/jobs", s.handleListJobs)
	mux.HandleFunc("POST /api/jobs", s.handleCreateJob)
	mux.HandleFunc("POST /api/jobs/clear", s.handleClearJobs)
	mux.HandleFunc("GET /api/jobs/{id}", s.handleGetJob)
	mux.HandleFunc("DELETE /api/jobs/{id}", s.handleDeleteJob)
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.handleCancelJob)
	mux.HandleFunc("POST /api/jobs/{id}/retry", s.handleRetryJob)
	mux.HandleFunc("POST /api/jobs/{id}/retry-episode", s.handleRetryEpisode)
	mux.HandleFunc("POST /api/jobs/{id}/prioritize", s.handlePrioritizeJob)
	mux.HandleFunc("POST /api/jobs/{id}/prioritize-episode", s.handlePrioritizeEpisode)
	mux.HandleFunc("POST /api/jobs/{id}/pause", s.handlePauseJob)
	mux.HandleFunc("POST /api/jobs/{id}/resume", s.handleResumeJob)
	mux.HandleFunc("POST /api/jobs/{id}/pause-episode", s.handlePauseEpisode)
	mux.HandleFunc("POST /api/jobs/{id}/cancel-episode", s.handleCancelEpisode)
	mux.HandleFunc("POST /api/jobs/{id}/resume-episode", s.handleResumeEpisode)
	mux.HandleFunc("POST /api/jobs/{id}/audio", s.handleAudioAnswer)

	mux.HandleFunc("GET /api/watches", s.handleListWatches)
	mux.HandleFunc("POST /api/watches", s.handleCreateWatch)
	mux.HandleFunc("POST /api/watches/check", s.handleCheckAllWatches)
	mux.HandleFunc("DELETE /api/watches/{id}", s.handleDeleteWatch)
	mux.HandleFunc("POST /api/watches/{id}/check", s.handleCheckWatch)
	mux.HandleFunc("POST /api/watches/{id}/pause", s.handlePauseWatch)

	mux.HandleFunc("POST /api/doctor", s.handleDoctor)
	mux.HandleFunc("GET /api/library", s.handleLibrary)
	mux.HandleFunc("GET /api/library/downloaded", s.handleLibraryDownloaded)
	mux.HandleFunc("POST /api/library/delete", s.handleDeleteLibrary)
	mux.HandleFunc("POST /api/library/delete-episode", s.handleDeleteLibraryEpisode)
	mux.HandleFunc("POST /api/open", s.handleOpenPath)
	mux.HandleFunc("GET /api/fs", s.handleFS)
	mux.HandleFunc("GET /api/img", s.handleImage)

	// SPA / static assets.
	mux.HandleFunc("GET /", s.handleStatic)

	s.mux = mux
}

// ---------------------------------------------------------------------------
// Snapshot / events
// ---------------------------------------------------------------------------

func (s *Server) snapshot() map[string]any {
	return map[string]any{
		"version":      s.version,
		"canOpenFiles": canOpenInOS(),
		"jobs":         s.mgr.list(),
		"watches":      s.watches.list(),
		"kpauth":       s.kpStatus(),
		"ffmpeg":       ffmpegStatus(),
		"settings":     s.settings.get(),
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": s.version})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.snapshot())
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if _, ok := w.(http.Flusher); !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	rc := http.NewResponseController(w)
	ch := s.hub.subscribe()
	defer s.hub.unsubscribe(ch)

	// Initial full snapshot so a fresh client is immediately consistent. A write
	// error (slow/half-open client) ends the handler, releasing the goroutine
	// and the hub subscription instead of pinning them on a blocked Write.
	if err := s.writeSSE(rc, w, Event{Type: "snapshot", Data: s.snapshot()}); err != nil {
		return
	}

	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			if err := writeWithDeadline(rc, w, []byte(": ping\n\n")); err != nil {
				return
			}
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if err := s.writeSSE(rc, w, ev); err != nil {
				return
			}
		}
	}
}

// writeSSE marshals ev and writes it as an SSE data frame under a write
// deadline, returning any error so the caller can tear the stream down.
func (s *Server) writeSSE(rc *http.ResponseController, w io.Writer, ev Event) error {
	data, err := json.Marshal(ev)
	if err != nil {
		return nil // a single unmarshalable event shouldn't kill the stream
	}
	return writeWithDeadline(rc, w, []byte(fmt.Sprintf("data: %s\n\n", data)))
}

// writeWithDeadline writes p with a bounded deadline and flushes, so a stuck
// client cannot pin the handler goroutine indefinitely.
func writeWithDeadline(rc *http.ResponseController, w io.Writer, p []byte) error {
	_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := w.Write(p); err != nil {
		return err
	}
	return rc.Flush()
}

// ---------------------------------------------------------------------------
// FFmpeg / settings
// ---------------------------------------------------------------------------

func (s *Server) handleFFmpeg(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, ffmpegStatus())
}

func (s *Server) handleDeps(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, depsView())
}

func (s *Server) handleDepsInstall(w http.ResponseWriter, r *http.Request) {
	// Downloading a static ffmpeg can take a while; run on a background context
	// so it isn't aborted if the request context is cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	err := s.tools.installFFmpeg(ctx)
	cancel()
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	// Let every connected client refresh its ffmpeg indicator.
	s.hub.broadcast(Event{Type: "ffmpeg", Data: ffmpegStatus()})
	writeJSON(w, http.StatusOK, depsView())
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	// Report "not supported" rather than an error: the UI renders the note in
	// place of the update button, which is exactly the right thing to show when
	// the binary is managed by something else (a container image, a package).
	if !s.selfUpdate {
		writeJSON(w, http.StatusOK, UpdateStatus{
			Current:   s.version,
			Supported: false,
			Note:      "self-update is disabled for this build — update the container image instead",
		})
		return
	}
	force := r.URL.Query().Get("force") == "1"
	writeJSON(w, http.StatusOK, s.updater.status(r.Context(), force))
}

func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if !s.selfUpdate {
		writeErr(w, http.StatusForbidden, "self-update is disabled for this build")
		return
	}
	// Run on a background context with a generous timeout so a slow download
	// isn't aborted if the request context is cancelled mid-way. 10 minutes
	// accommodates a ~10 MB asset even on a very slow route (~20 KB/s).
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	version, err := s.updater.apply(ctx)
	cancel()
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	canRestart := s.restart != nil
	writeJSON(w, http.StatusOK, map[string]any{"updated": true, "version": version, "restarting": canRestart})
	if canRestart {
		// Restart shortly after the response is flushed so the browser tab can
		// reconnect to the new process on the same port.
		go func() {
			time.Sleep(800 * time.Millisecond)
			s.restart()
		}()
	}
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.settings.get())
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var in Settings
	if err := decodeJSON(w, r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := s.settings.save(in)
	if err != nil {
		// A rejected template is the user's typo, not a server fault — and the UI
		// shows the message, so the status has to say "fix your input".
		status := http.StatusInternalServerError
		if errors.Is(err, errInvalidSettings) {
			status = http.StatusBadRequest
		}
		writeErr(w, status, err.Error())
		return
	}
	s.mgr.setMaxActive(saved.MaxActiveJobs) // apply new concurrency limit (may dispatch queued jobs)
	s.invalidateKPClient()                  // proxy may have changed → rebuild the client
	s.hub.broadcast(Event{Type: "settings", Data: saved})
	writeJSON(w, http.StatusOK, saved)
}

// ---------------------------------------------------------------------------
// Preview
// ---------------------------------------------------------------------------

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	var req RunRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	resp, err := s.preview(r.Context(), req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---------------------------------------------------------------------------
// Jobs
// ---------------------------------------------------------------------------

// StartRequest is the create-job payload: a RunRequest plus optional metadata
// seeded from a prior preview so the live view shows titles without re-fetching.
type StartRequest struct {
	RunRequest
	SeedTitle  string            `json:"seedTitle"`
	SeedPoster string            `json:"seedPoster"`
	SeedTitles map[string]string `json:"seedTitles"`
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.mgr.list())
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	var req StartRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// The work folder is an install-wide choice, not a per-download one, so it
	// comes from the settings unless a caller states otherwise.
	if req.WorkDir == "" {
		req.WorkDir = s.settings.get().WorkDir
	}
	cfg, err := buildRunConfig(req.RunRequest)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if cfg.InputURL == "" {
		writeErr(w, http.StatusBadRequest, "a kino.pub URL is required")
		return
	}
	// ffmpeg is required for real downloads (not dry-run).
	if !cfg.DryRun {
		if _, lookErr := exec.LookPath(cfg.FFmpegPath); lookErr != nil {
			writeErr(w, http.StatusPreconditionFailed, "ffmpeg not found on PATH — install ffmpeg to download")
			return
		}
	}

	// Whether the tuning values are the saved defaults or something the user
	// typed for this one download. Only the former follow later changes; an
	// explicit choice in Advanced options is not overwritten behind their back.
	cur := s.settings.get()
	followDefaults := req.Concurrency == cur.Concurrency && req.Retries == cur.Retries &&
		req.MinIntervalMS == cur.MinIntervalMS && strings.TrimSpace(req.Proxy) == strings.TrimSpace(cur.Proxy)

	job := s.launchJob(cfg, req.SeedTitle, req.SeedPoster, req.SeedTitles, false, followDefaults)
	writeJSON(w, http.StatusAccepted, job.snapshot())
}

// launchJob creates a job from a resolved config plus seed metadata, registers
// it, and submits it to the scheduler. Shared by create and retry. Callers must
// validate cfg.InputURL and ffmpeg availability before calling. front=true puts
// the job at the head of the wait queue (per-episode retries jump the line).
func (s *Server) launchJob(cfg domain.RunConfig, title, poster string, seedTitles map[string]string, front, followDefaults bool) *Job {
	job := newJob(s.mgr.nextID(), cfg.InputURL, cfg)
	job.followDefaults = followDefaults
	if title != "" {
		job.title = title
	}
	if poster != "" {
		job.posterURL = poster
	}
	job.seedTitles = seedTitles
	// Hand the job to the global scheduler: it dispatches immediately if a slot
	// is free (or the limit is unlimited), otherwise the job waits as "queued"
	// until a running download finishes. startFn (set in NewServer) launches the
	// run goroutine.
	s.mgr.submit(job, front)
	return job
}

// handleRetryJob re-runs a finished job IN PLACE (same card): the engine skips
// episodes already marked complete in the state store, so only the failed or
// never-started episodes are downloaded again. No new job is created.
func (s *Server) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	src, ok := s.mgr.get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	src.mu.Lock()
	running := !src.finished() && src.status != statusPaused
	cfg := src.cfg
	src.mu.Unlock()
	if running {
		writeErr(w, http.StatusConflict, "job is still running")
		return
	}
	if cfg.InputURL == "" {
		writeErr(w, http.StatusBadRequest, "this job cannot be retried")
		return
	}
	if !cfg.DryRun {
		if _, lookErr := exec.LookPath(cfg.FFmpegPath); lookErr != nil {
			writeErr(w, http.StatusPreconditionFailed, "ffmpeg not found on PATH — install ffmpeg to download")
			return
		}
	}
	if !s.mgr.rerunJob(r.PathValue("id")) {
		writeErr(w, http.StatusConflict, "job cannot be retried")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleRetryEpisode retries a single episode IN PLACE — no new job card. If the
// job is still running, the failed episode is re-queued live into the same run
// (its siblings keep downloading). If the job has finished, the whole job is
// re-run, which re-attempts every not-yet-completed episode (the engine skips
// the completed ones), so retrying several failed episodes never spawns a pile
// of new jobs.
func (s *Server) handleRetryEpisode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Season  int `json:"season"`
		Episode int `json:"episode"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	src, ok := s.mgr.get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	src.mu.Lock()
	live := src.status == statusRunning || src.status == statusResolving
	cfg := src.cfg
	src.mu.Unlock()
	if cfg.InputURL == "" {
		writeErr(w, http.StatusBadRequest, "this job cannot be retried")
		return
	}
	key := domain.EpisodeKey{Season: body.Season, Episode: body.Episode}

	if live {
		// Re-queue into the running engine — no new card.
		if !s.mgr.retryEpisodeLive(r.PathValue("id"), key) {
			writeErr(w, http.StatusConflict, "episode cannot be retried")
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	// Finished/paused/queued job → re-run it in place but scoped to JUST this
	// episode, so retrying one episode re-downloads only that one (not every
	// not-yet-completed episode). The card is reused — no new job is created.
	if !cfg.DryRun {
		if _, lookErr := exec.LookPath(cfg.FFmpegPath); lookErr != nil {
			writeErr(w, http.StatusPreconditionFailed, "ffmpeg not found on PATH — install ffmpeg to download")
			return
		}
	}
	if !s.mgr.rerunJobEpisode(r.PathValue("id"), key) {
		writeErr(w, http.StatusConflict, "episode cannot be retried")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handlePrioritizeEpisode promotes a single episode to the front of a running
// job's download queue, so it starts next instead of in selection order.
func (s *Server) handlePrioritizeEpisode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Season  int `json:"season"`
		Episode int `json:"episode"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.mgr.prioritizeEpisode(r.PathValue("id"), domain.EpisodeKey{Season: body.Season, Episode: body.Episode}) {
		writeErr(w, http.StatusConflict, "episode cannot be prioritized — the job is not running")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handlePrioritizeJob moves a queued (not-yet-started) job to the front of the
// global download queue so it is dispatched before other waiting jobs.
func (s *Server) handlePrioritizeJob(w http.ResponseWriter, r *http.Request) {
	if !s.mgr.prioritizeJob(r.PathValue("id")) {
		writeErr(w, http.StatusConflict, "job cannot be prioritized — it is not waiting in the queue")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handlePauseJob pauses a whole download: a queued job is held out of dispatch, a
// running one is stopped with its partial progress preserved for a later resume.
func (s *Server) handlePauseJob(w http.ResponseWriter, r *http.Request) {
	if !s.mgr.pauseJob(r.PathValue("id")) {
		writeErr(w, http.StatusConflict, "job cannot be paused — it is already finished or paused")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleResumeJob resumes a paused download, continuing from where it stopped.
func (s *Server) handleResumeJob(w http.ResponseWriter, r *http.Request) {
	if !s.mgr.resumeJob(r.PathValue("id")) {
		writeErr(w, http.StatusConflict, "job cannot be resumed — it is not paused")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handlePauseEpisode holds a single not-yet-started episode of a running job.
func (s *Server) handlePauseEpisode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Season  int `json:"season"`
		Episode int `json:"episode"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.mgr.pauseEpisode(r.PathValue("id"), domain.EpisodeKey{Season: body.Season, Episode: body.Episode}) {
		writeErr(w, http.StatusConflict, "episode cannot be paused — it is not waiting in this running job")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleCancelEpisode drops a single episode from a running job — its siblings
// keep downloading; the row settles as failed/"canceled" with a working Retry.
func (s *Server) handleCancelEpisode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Season  int `json:"season"`
		Episode int `json:"episode"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.mgr.cancelEpisode(r.PathValue("id"), domain.EpisodeKey{Season: body.Season, Episode: body.Episode}) {
		writeErr(w, http.StatusConflict, "episode cannot be canceled — it is not active in this running job")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleResumeEpisode releases a paused episode back into its running job.
func (s *Server) handleResumeEpisode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Season  int `json:"season"`
		Episode int `json:"episode"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.mgr.resumeEpisode(r.PathValue("id"), domain.EpisodeKey{Season: body.Season, Episode: body.Episode}) {
		writeErr(w, http.StatusConflict, "episode cannot be resumed — it is not paused")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	job, ok := s.mgr.get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, job.snapshot())
}

func (s *Server) handleDeleteJob(w http.ResponseWriter, r *http.Request) {
	removed, exists := s.mgr.remove(r.PathValue("id"))
	if !exists {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	if !removed {
		writeErr(w, http.StatusConflict, "job is still running — cancel it first")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
}

func (s *Server) handleClearJobs(w http.ResponseWriter, r *http.Request) {
	n := s.mgr.clearFinished()
	writeJSON(w, http.StatusOK, map[string]int{"removed": n})
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	if !s.mgr.cancelJob(r.PathValue("id")) {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"canceling": true})
}

func (s *Server) handleAudioAnswer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Indices []int `json:"indices"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.mgr.answerAudio(r.PathValue("id"), body.Indices) {
		writeErr(w, http.StatusConflict, "no pending audio selection for this job")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---------------------------------------------------------------------------
// Doctor / library / fs / image
// ---------------------------------------------------------------------------

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	var req DoctorRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.OutputDir == "" {
		req.OutputDir = s.settings.get().OutputPath
	}
	req.WorkDir = s.settings.get().WorkDir
	req.WorkDirBusy = s.mgr.hasActiveJobs()
	report, err := runDoctor(r.Context(), req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleLibrary(w http.ResponseWriter, r *http.Request) {
	dirs := s.libraryDirs()
	writeJSON(w, http.StatusOK, scanLibrary(dirs))
}

// handleLibraryDownloaded reports which episodes of a kino.pub item are already
// downloaded, so the title card can mark them.
func (s *Server) handleLibraryDownloaded(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, "id is required")
		return
	}
	writeJSON(w, http.StatusOK, downloadedForItem(s.libraryDirs(), id))
}

func (s *Server) handleDeleteLibrary(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dir string `json:"dir"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Dir == "" {
		writeErr(w, http.StatusBadRequest, "dir is required")
		return
	}
	if err := deleteLibrarySeries(body.Dir, s.libraryDirs()); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleDeleteLibraryEpisode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dir string `json:"dir"`
		Key string `json:"key"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Dir == "" || body.Key == "" {
		writeErr(w, http.StatusBadRequest, "dir and key are required")
		return
	}
	if err := deleteLibraryEpisode(body.Dir, body.Key, s.libraryDirs()); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleOpenPath(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path   string `json:"path"`
		Reveal bool   `json:"reveal"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Path == "" {
		writeErr(w, http.StatusBadRequest, "path is required")
		return
	}
	if !s.openPathAllowed(body.Path) {
		writeErr(w, http.StatusForbidden, "path is outside the configured library/output folders")
		return
	}
	if _, err := os.Stat(body.Path); err != nil {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	if !canOpenInOS() {
		// Not a server fault and not something a retry fixes: this install has no
		// desktop to open anything in.
		writeErr(w, http.StatusNotImplemented,
			"this server has no desktop session to open files in — copy the path and open it from your own machine")
		return
	}
	if err := openInOS(body.Path, body.Reveal); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// openPathAllowed reports whether target lies inside one of the configured
// library/output folders or an active job's output path. This confines the
// /api/open endpoint to the directories the user actually downloads into, so it
// cannot be coaxed into opening or revealing arbitrary files on disk.
func (s *Server) openPathAllowed(target string) bool {
	abs, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	abs = filepath.Clean(abs)

	roots := s.libraryDirs()
	roots = append(roots, s.mgr.outputPaths()...)
	for _, root := range roots {
		rabs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(rabs), abs)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

// libraryDirs returns the set of directories to scan for downloads: both default
// output paths (series and films) plus any extra dirs the user configured. A
// film folder that isn't scanned would leave films out of the Library and out of
// the "already downloaded" marks, and would make deleting them fail the
// inside-a-known-root check.
func (s *Server) libraryDirs() []string {
	cfg := s.settings.get()
	seen := make(map[string]bool)
	var dirs []string
	add := func(d string) {
		if d == "" || seen[d] {
			return
		}
		seen[d] = true
		dirs = append(dirs, d)
	}
	add(cfg.OutputPath)
	add(cfg.MovieOutputPath)
	for _, d := range cfg.LibraryDirs {
		add(d)
	}
	return dirs
}

func (s *Server) handleFS(w http.ResponseWriter, r *http.Request) {
	listing, err := listDir(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, listing)
}

func (s *Server) handleImage(w http.ResponseWriter, r *http.Request) {
	proxyImage(w, r, r.URL.Query().Get("u"))
}

// ---------------------------------------------------------------------------
// Static SPA
// ---------------------------------------------------------------------------

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if s.static == nil {
		writeErr(w, http.StatusNotFound, "frontend not built")
		return
	}
	upath := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if upath == "" {
		upath = "index.html"
	}

	// Try the requested asset; on miss, fall back to index.html (SPA routing).
	f, err := s.static.Open(upath)
	if err != nil {
		s.serveIndex(w, r)
		return
	}
	stat, statErr := f.Stat()
	if statErr != nil || stat.IsDir() {
		f.Close()
		s.serveIndex(w, r)
		return
	}
	defer f.Close()

	setContentType(w, upath)
	if strings.HasPrefix(upath, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, upath, stat.ModTime(), rs)
		return
	}
	_, _ = io.Copy(w, f)
}

func (s *Server) serveIndex(w http.ResponseWriter, r *http.Request) {
	f, err := s.static.Open("index.html")
	if err != nil {
		writeErr(w, http.StatusNotFound, "frontend not built — run `make web` (or build the web/ project)")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = io.Copy(w, f)
}

func setContentType(w http.ResponseWriter, name string) {
	switch {
	case strings.HasSuffix(name, ".html"):
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	case strings.HasSuffix(name, ".js"):
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	case strings.HasSuffix(name, ".css"):
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case strings.HasSuffix(name, ".svg"):
		w.Header().Set("Content-Type", "image/svg+xml")
	case strings.HasSuffix(name, ".json"):
		w.Header().Set("Content-Type", "application/json")
	case strings.HasSuffix(name, ".woff2"):
		w.Header().Set("Content-Type", "font/woff2")
	case strings.HasSuffix(name, ".png"):
		w.Header().Set("Content-Type", "image/png")
	case strings.HasSuffix(name, ".webp"):
		w.Header().Set("Content-Type", "image/webp")
	case strings.HasSuffix(name, ".ico"):
		w.Header().Set("Content-Type", "image/x-icon")
	}
}
