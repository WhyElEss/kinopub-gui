//go:build android

package httpx

import (
	"context"
	"errors"
	"net"
	"time"
)

// newDialer returns a net.Dialer with a working DNS resolver for Android/Termux.
// Android's netd DNS proxy at [::1]:53 is inaccessible via raw UDP sockets from
// non-system processes (like Termux), which is why a fallback is needed at all.
// NewDialer is the exported alias used by other packages.
func NewDialer() *net.Dialer { return newDialer() }

// fallbackDNS is used only when the server the machine is configured with
// cannot be reached.
const fallbackDNS = "8.8.8.8:53"

func newDialer() *net.Dialer {
	return &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Resolver: &net.Resolver{
			PreferGo: true,
			// The configured server FIRST. This used to go straight to
			// 8.8.8.8 and ignore the address Go passed in, so every lookup
			// this app made on Android went to Google — past the network's
			// own DNS, past a VPN, past a proxy — and kept going there even
			// where netd works. The hard-wired server is now only the
			// fallback for the Termux case the comment above describes.
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				d := &net.Dialer{Timeout: 5 * time.Second}
				return dialFirst(ctx,
					func(ctx context.Context) (net.Conn, error) {
						if address == "" {
							return nil, errNoConfiguredDNS
						}
						return d.DialContext(ctx, network, address)
					},
					func(ctx context.Context) (net.Conn, error) {
						return d.DialContext(ctx, network, fallbackDNS)
					})
			},
		},
	}
}

var errNoConfiguredDNS = errors.New("no DNS server configured")
