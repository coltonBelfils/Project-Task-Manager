package httpcore

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// stopGrace is how long Serve lets requests finish when the server stops.
const stopGrace = 5 * time.Second

type stoppingKey struct{}

// Stopping returns a channel that is closed when the server that got the request starts to shut
// down, so a long-lived stream can end without cancelling ordinary requests. It is nil (never
// ready) outside Serve.
func Stopping(ctx context.Context) <-chan struct{} {
	c, _ := ctx.Value(stoppingKey{}).(<-chan struct{})
	return c
}

// Serve runs srv on ln until ctx is cancelled, then shuts it down gracefully. What still runs
// after stopGrace is cut off.
func Serve(ctx context.Context, ln net.Listener, srv *http.Server) error {
	srv.ReadHeaderTimeout = 10 * time.Second
	srv.BaseContext = func(net.Listener) context.Context {
		return context.WithValue(context.Background(), stoppingKey{}, ctx.Done())
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), stopGrace)
		defer cancel()
		err := srv.Shutdown(shutCtx)
		if errors.Is(err, context.DeadlineExceeded) {
			return srv.Close() // such as a call still waiting for a team message
		}
		return err
	}
}
