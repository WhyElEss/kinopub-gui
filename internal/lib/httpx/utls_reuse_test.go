package httpx

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ALPN is only readable from a finished handshake, so the first request to a
// host has to dial to learn it. This used to happen on EVERY request: a TCP
// connect plus a full Chrome-fingerprint TLS handshake, immediately thrown
// away. On a series download that is one wasted handshake per segment.
func TestRoundTrip_LearnsALPNOncePerHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	var dials atomic.Int32
	tr := &browserTransport{
		dialTLSFn: func(ctx context.Context, _ string) (net.Conn, string, error) {
			dials.Add(1)
			var d net.Dialer
			c, err := d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
			return c, "http/1.1", err
		},
	}
	client := &http.Client{Transport: tr}

	const requests = 6
	for i := 0; i < requests; i++ {
		resp, err := client.Get("https://cdn.example.invalid/seg.ts")
		if err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "ok" {
			t.Fatalf("request %d: body = %q", i+1, body)
		}
	}

	// One dial to discover the protocol, one for the pooled HTTP/1.1
	// connection the rest reuse. Before the ALPN was remembered this was two
	// per request.
	if got := dials.Load(); got > 2 {
		t.Errorf("%d dials for %d requests, want at most 2", got, requests)
	}
	if got := dials.Load(); got == 0 {
		t.Error("no dials at all; the test proves nothing")
	}
}

// fakeProxy answers one CONNECT with whatever reply the test gives it, written
// in the chunks the test lists — a reply split across TCP reads is the case the
// old single-Read parser got wrong.
func fakeProxy(t *testing.T, chunks []string, pause time.Duration) *url.URL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		for {
			line, err := br.ReadString('\n')
			if err != nil || strings.TrimSpace(line) == "" {
				break
			}
		}
		for _, c := range chunks {
			if _, err := io.WriteString(conn, c); err != nil {
				return
			}
			if pause > 0 {
				time.Sleep(pause)
			}
		}
		// Hold the connection open so the caller's checks are not racing a
		// close.
		time.Sleep(500 * time.Millisecond)
	}()
	u, err := url.Parse("http://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// The reply has to be parsed, not sliced. string(buf[9:12]) == "200" needed the
// status line to arrive whole in the first Read; a proxy that writes
// "HTTP/1.1 " and "200 Connection established" separately was reported as a
// failure even though the tunnel was fine.
func TestDialProxy_CONNECTReplySplitAcrossReads(t *testing.T) {
	proxy := fakeProxy(t, []string{"HTTP/1.1 ", "200 Connection established\r\n", "\r\n"}, 20*time.Millisecond)
	tr := &browserTransport{proxyURL: proxy}

	conn, err := tr.dialProxy(context.Background(), "cdn.example.invalid:443")
	if err != nil {
		t.Fatalf("dialProxy: %v", err)
	}
	conn.Close()
}

func TestDialProxy_CONNECTRefusalIsAnError(t *testing.T) {
	proxy := fakeProxy(t, []string{"HTTP/1.1 407 Proxy Authentication Required\r\n\r\n"}, 0)
	tr := &browserTransport{proxyURL: proxy}

	conn, err := tr.dialProxy(context.Background(), "cdn.example.invalid:443")
	if err == nil {
		conn.Close()
		t.Fatal("dialProxy accepted a 407; want an error")
	}
	if !strings.Contains(err.Error(), "407") {
		t.Errorf("error = %v, want it to name the status", err)
	}
}

// Bytes that arrive in the same packet as the CONNECT reply belong to the
// tunnel. The old single-Read parser read them into a 4 KiB buffer it then
// threw away, so the first bytes of the tunnel were lost and the TLS handshake
// on top of it saw a truncated stream. They must reach the caller.
func TestDialProxy_KeepsBytesThatArriveWithTheCONNECTReply(t *testing.T) {
	proxy := fakeProxy(t, []string{"HTTP/1.1 200 Connection established\r\n\r\nLEFTOVER"}, 0)
	tr := &browserTransport{proxyURL: proxy}

	conn, err := tr.dialProxy(context.Background(), "cdn.example.invalid:443")
	if err != nil {
		t.Fatalf("dialProxy: %v", err)
	}
	defer conn.Close()

	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("LEFTOVER"))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("reading the tunnel: %v", err)
	}
	if string(buf) != "LEFTOVER" {
		t.Errorf("tunnel delivered %q, want LEFTOVER", buf)
	}
}
