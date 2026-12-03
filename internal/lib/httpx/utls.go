// Package httpx — utls.go provides an HTTP transport that uses uTLS to
// impersonate a real browser's TLS fingerprint. This bypasses Cloudflare and
// CDN fingerprint-based throttling/blocking that affects Go's default
// crypto/tls implementation.
package httpx

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
	"golang.org/x/net/proxy"
)

// NewBrowserClient creates an HTTP client that impersonates Chrome's TLS
// fingerprint using uTLS. This prevents CDN throttling based on JA3/JA4
// fingerprint detection. Supports both HTTP/1.1 and HTTP/2 (ALPN negotiated).
//
// proxyURL is optional — pass nil for a direct connection.
// The returned client has no global Timeout (caller should use context).
func NewBrowserClient(proxyURL *url.URL) *http.Client {
	return &http.Client{
		Transport: &browserTransport{proxyURL: proxyURL},
		Timeout:   0,
	}
}

// browserTransport implements http.RoundTripper using uTLS for TLS connections.
// It handles both HTTP/1.1 and HTTP/2 based on ALPN negotiation.
type browserTransport struct {
	proxyURL  *url.URL
	mu        sync.Mutex
	h1        *http.Transport
	h2Clients map[string]*http2.ClientConn // addr → h2 conn
	alpn      map[string]string            // addr → protocol ALPN last chose

	// dialTLSFn is the seam the tests use. Production leaves it nil and the
	// real dialTLS runs: a uTLS handshake against a public CDN cannot be
	// stood up inside a unit test, so counting handshakes needs a stand-in.
	dialTLSFn func(ctx context.Context, addr string) (net.Conn, string, error)
}

// dial opens a TLS connection and reports the negotiated protocol.
func (t *browserTransport) dial(ctx context.Context, addr string) (net.Conn, string, error) {
	if t.dialTLSFn != nil {
		return t.dialTLSFn(ctx, addr)
	}
	return t.dialTLS(ctx, addr)
}

// RoundTrip sends req, reusing what is already known about the host.
//
// The ALPN map is what makes this cheap. ALPN is only readable from a finished
// TLS handshake, so the first request to a host must dial to find out which
// protocol to speak. This used to happen on EVERY request: a full TCP connect
// plus a Chrome-fingerprint TLS handshake, then — for a pooled HTTP/2
// connection — conn.Close() on the brand-new connection, and for HTTP/1.1
// conn.Close() followed by http.Transport dialing again. On a series download
// that is one wasted handshake per segment, against a CDN that is being
// watched for exactly that kind of traffic.
//
// A host does not change its mind about h2 vs http/1.1 between requests, so
// the first answer is remembered and later requests go straight to the pool.
func (t *browserTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		// Plain HTTP — use default transport.
		return http.DefaultTransport.RoundTrip(req)
	}

	addr := req.URL.Host
	if !hasPort(addr) {
		addr += ":443"
	}

	t.mu.Lock()
	proto, known := t.alpn[addr]
	cc := t.h2Clients[addr]
	t.mu.Unlock()

	if known && proto != "h2" {
		// HTTP/1.1: the pooled transport dials (with the uTLS fingerprint,
		// through DialTLSContext) and reuses connections on its own.
		return t.h1Transport().RoundTrip(req)
	}
	if known && cc != nil {
		resp, err := cc.RoundTrip(req)
		if err == nil {
			return resp, nil
		}
		// Stale connection: drop it and dial a fresh one below.
		t.mu.Lock()
		if t.h2Clients[addr] == cc {
			delete(t.h2Clients, addr)
		}
		t.mu.Unlock()
	}

	// First request to this host, or the h2 connection went away.
	ctx := req.Context()
	tlsConn, negotiated, err := t.dial(ctx, addr)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.alpn == nil {
		t.alpn = make(map[string]string)
	}
	t.alpn[addr] = negotiated
	t.mu.Unlock()

	if negotiated == "h2" {
		return t.roundTripH2(req, tlsConn, addr)
	}
	return t.roundTripH1(req, tlsConn)
}

// dialProxy opens a TCP connection to addr, routing through the configured
// proxy if one is set. Supports SOCKS5 and HTTP/HTTPS CONNECT proxies.
func (t *browserTransport) dialProxy(ctx context.Context, addr string) (net.Conn, error) {
	baseDialer := newDialer()

	if t.proxyURL == nil {
		return baseDialer.DialContext(ctx, "tcp", addr)
	}

	switch t.proxyURL.Scheme {
	case "socks5":
		var auth *proxy.Auth
		if t.proxyURL.User != nil {
			auth = &proxy.Auth{User: t.proxyURL.User.Username()}
			if pass, ok := t.proxyURL.User.Password(); ok {
				auth.Password = pass
			}
		}
		socksDialer, err := proxy.SOCKS5("tcp", t.proxyURL.Host, auth, proxy.Direct)
		if err != nil {
			return nil, fmt.Errorf("socks5 dialer: %w", err)
		}
		if cd, ok := socksDialer.(proxy.ContextDialer); ok {
			return cd.DialContext(ctx, "tcp", addr)
		}
		return socksDialer.Dial("tcp", addr)

	default:
		// HTTP/HTTPS proxy: dial proxy, then send CONNECT.
		conn, err := baseDialer.DialContext(ctx, "tcp", t.proxyURL.Host)
		if err != nil {
			return nil, fmt.Errorf("proxy dial: %w", err)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodConnect, "http://"+addr, nil)
		req.Host = addr
		if t.proxyURL.User != nil {
			req.SetBasicAuth(t.proxyURL.User.Username(), func() string {
				p, _ := t.proxyURL.User.Password()
				return p
			}())
		}
		if err := req.Write(conn); err != nil {
			conn.Close()
			return nil, fmt.Errorf("proxy CONNECT write: %w", err)
		}
		// The reply has to be parsed, not sliced. One Read is not one response:
		// TCP may hand back the status line in pieces, and the old
		// string(buf[9:12]) == "200" test both mis-read a split reply as a
		// failure and left any header bytes beyond that first Read sitting in
		// the socket, where the TLS handshake would then read them as records.
		//
		// resp.Body is deliberately NOT closed: for a 200 to CONNECT there is
		// no body framing, so Close would try to drain to EOF and block on a
		// tunnel that is about to carry TLS.
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("proxy CONNECT read: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			conn.Close()
			return nil, fmt.Errorf("proxy CONNECT failed: %s", resp.Status)
		}
		// Anything the parser read past the headers belongs to the tunnel, and
		// the raw conn handed to uTLS would never see it — the old single-Read
		// code dropped those bytes on the floor. The reader is handed on
		// instead, so the handshake sees the stream whole.
		return &bufferedConn{Conn: conn, r: br}, nil
	}
}

// bufferedConn is a connection whose reads come from r first: the bytes a
// bufio.Reader had already pulled off the socket while parsing the proxy's
// CONNECT reply, then the socket itself.
type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func (t *browserTransport) dialTLS(ctx context.Context, addr string) (net.Conn, string, error) {
	conn, err := t.dialProxy(ctx, addr)
	if err != nil {
		return nil, "", err
	}

	host, _, _ := net.SplitHostPort(addr)

	tlsConn := utls.UClient(conn, &utls.Config{
		ServerName: host,
	}, utls.HelloChrome_120)

	if err := tlsConn.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, "", err
	}

	alpn := tlsConn.ConnectionState().NegotiatedProtocol
	return tlsConn, alpn, nil
}

func (t *browserTransport) roundTripH2(req *http.Request, conn net.Conn, addr string) (*http.Response, error) {
	// A concurrent first request to the same host may have won the race and
	// already registered a connection; use it and drop ours rather than
	// keeping two.
	t.mu.Lock()
	if t.h2Clients == nil {
		t.h2Clients = make(map[string]*http2.ClientConn)
	}
	if cc, ok := t.h2Clients[addr]; ok {
		t.mu.Unlock()
		resp, err := cc.RoundTrip(req)
		if err == nil {
			conn.Close()
			return resp, nil
		}
		t.mu.Lock()
		if t.h2Clients[addr] == cc {
			delete(t.h2Clients, addr)
		}
	}
	t.mu.Unlock()

	tr := &http2.Transport{}
	cc, err := tr.NewClientConn(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("h2 client conn: %w", err)
	}

	t.mu.Lock()
	t.h2Clients[addr] = cc
	t.mu.Unlock()

	return cc.RoundTrip(req)
}

func (t *browserTransport) roundTripH1(req *http.Request, conn net.Conn) (*http.Response, error) {
	// The pre-established conn can't be easily injected into http.Transport,
	// so we close it and re-dial via DialTLSContext — this preserves both
	// proxy routing and the uTLS Chrome fingerprint for H1 connections. This
	// costs one extra handshake per host, not per request: RoundTrip remembers
	// that the host chose HTTP/1.1 and goes straight to h1Transport afterwards.
	conn.Close()
	return t.h1Transport().RoundTrip(req)
}

// h1Transport returns the pooling HTTP/1.1 transport, creating it once.
func (t *browserTransport) h1Transport() *http.Transport {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.h1 == nil {
		self := t // capture for closure
		t.h1 = &http.Transport{
			MaxIdleConns:        100,
			IdleConnTimeout:     90 * time.Second,
			MaxIdleConnsPerHost: 10,
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				tlsConn, _, err := self.dial(ctx, addr)
				return tlsConn, err
			},
		}
	}
	return t.h1
}

func hasPort(addr string) bool {
	_, _, err := net.SplitHostPort(addr)
	return err == nil
}

// WrapWithBrowserTLS wraps an existing client with browser TLS fingerprinting,
// preserving the proxy URL from the original transport if available.
func WrapWithBrowserTLS(client *http.Client) *http.Client {
	var proxyURL *url.URL
	if t, ok := client.Transport.(*http.Transport); ok && t != nil {
		if t.Proxy != nil {
			proxyURL, _ = t.Proxy(&http.Request{URL: &url.URL{Scheme: "https"}})
		}
	}
	wrapped := *client
	wrapped.Transport = &browserTransport{proxyURL: proxyURL}
	return &wrapped
}
