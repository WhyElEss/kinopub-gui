package httpx

import (
	"context"
	"fmt"
	"net"
)

// dialFirst tries each dial in order and returns the first connection that
// opens, or the last error when none does.
//
// It exists so a platform that needs a fallback DNS server can still PREFER
// the one the machine is configured with. Hard-wiring a public resolver sends
// every lookup to a third party and walks past the user's own DNS, their VPN
// and their proxy; trying the configured server first costs one failed connect
// on the platforms where it genuinely does not work.
func dialFirst(ctx context.Context, dials ...func(context.Context) (net.Conn, error)) (net.Conn, error) {
	var lastErr error
	for _, dial := range dials {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, err := dial(ctx)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no dialer to try")
	}
	return nil, lastErr
}
