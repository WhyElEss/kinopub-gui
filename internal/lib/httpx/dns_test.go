package httpx

import (
	"context"
	"errors"
	"net"
	"testing"
)

func TestDialFirst_PrefersTheFirstThatWorks(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	dialUp := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ln.Addr().String())
	}
	var secondTried bool
	second := func(ctx context.Context) (net.Conn, error) {
		secondTried = true
		return dialUp(ctx)
	}

	conn, err := dialFirst(context.Background(), dialUp, second)
	if err != nil {
		t.Fatalf("dialFirst: %v", err)
	}
	conn.Close()
	if secondTried {
		// The whole point: the configured resolver is preferred, and the
		// hard-wired public one is only reached when the first fails.
		t.Error("the fallback was dialled even though the first choice worked")
	}
}

func TestDialFirst_FallsBack(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	boom := errors.New("no route")
	conn, err := dialFirst(context.Background(),
		func(context.Context) (net.Conn, error) { return nil, boom },
		func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", ln.Addr().String())
		})
	if err != nil {
		t.Fatalf("dialFirst: %v", err)
	}
	conn.Close()
}

func TestDialFirst_ReportsTheLastError(t *testing.T) {
	boom := errors.New("no route")
	if _, err := dialFirst(context.Background(),
		func(context.Context) (net.Conn, error) { return nil, errors.New("first") },
		func(context.Context) (net.Conn, error) { return nil, boom }); !errors.Is(err, boom) {
		t.Errorf("err = %v, want the last failure", err)
	}
}

func TestDialFirst_HonoursACancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	_, err := dialFirst(ctx, func(context.Context) (net.Conn, error) {
		called = true
		return nil, nil
	})
	if err == nil {
		t.Fatal("dialFirst ignored a cancelled context")
	}
	if called {
		t.Error("a dial was attempted after cancellation")
	}
}
