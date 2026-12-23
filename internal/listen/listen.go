// Package listen opens the servers' listening sockets, waiting for an address the computer does
// not have yet: a VPN address such as Tailscale's appears some time after boot, and systemd user
// services cannot be ordered after the system service that brings it up.
package listen

import (
	"context"
	"errors"
	"net"
	"syscall"
	"time"
)

type waiter struct {
	first, max time.Duration // wait after the first failed try, doubled up to max
	logEvery   time.Duration
	logf       func(format string, args ...any)
	listen     func(ctx context.Context, addr string) (net.Listener, error)
}

// TCP listens on addr. While the computer does not have the address it tries again, until it
// appears or ctx ends, and then returns the last bind error. Any other error, such as a port in
// use, is returned at once.
func TCP(ctx context.Context, addr string, logf func(format string, args ...any)) (net.Listener, error) {
	return waiter{
		first: 250 * time.Millisecond, max: 5 * time.Second, logEvery: 10 * time.Minute, logf: logf,
		listen: func(ctx context.Context, addr string) (net.Listener, error) {
			return (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
		},
	}.tcp(ctx, addr)
}

func (w waiter) tcp(ctx context.Context, addr string) (net.Listener, error) {
	start := time.Now()
	var logged time.Time
	for wait := w.first; ; wait = min(2*wait, w.max) {
		ln, err := w.listen(ctx, addr)
		if err == nil && !logged.IsZero() {
			w.logf("%s is there after %s", addr, time.Since(start).Round(time.Second))
		}
		if !errors.Is(err, syscall.EADDRNOTAVAIL) {
			return ln, err
		}
		if logged.IsZero() || time.Since(logged) >= w.logEvery {
			logged = time.Now()
			w.logf("this computer does not have the address of %s (yet); waiting for it", addr)
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
	}
}
