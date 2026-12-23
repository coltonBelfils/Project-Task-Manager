package remote

import (
	"context"
	"net"
	"net/http"
	"time"

	"ptm/internal/httpcore"
)

// Serve serves h on ln until ctx is cancelled, then shuts down gracefully.
func Serve(ctx context.Context, ln net.Listener, h http.Handler) error {
	return httpcore.Serve(ctx, ln, &http.Server{Handler: h, ReadTimeout: 60 * time.Second, WriteTimeout: 120 * time.Second, IdleTimeout: 120 * time.Second})
}
