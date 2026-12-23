package listen

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func addrMissing() error {
	return &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", syscall.EADDRNOTAVAIL)}
}

func TestTCPWaitsForAnAddressThatDoesNotExistYet(t *testing.T) {
	var logs []string
	tries := 0
	w := waiter{first: time.Millisecond, max: 4 * time.Millisecond, logEvery: time.Hour,
		logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
		listen: func(ctx context.Context, addr string) (net.Listener, error) {
			if tries++; tries < 6 {
				return nil, addrMissing()
			}
			return (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
		}}
	ln, err := w.tcp(t.Context(), "100.64.0.9:8788")
	if err != nil {
		t.Fatalf("a missing address must be waited for: %v", err)
	}
	defer ln.Close()
	if tries != 6 {
		t.Errorf("tries = %d, want 6", tries)
	}
	// Once when the wait starts and once when it ends, not once per try.
	if len(logs) != 2 || !strings.Contains(logs[0], "100.64.0.9:8788") {
		t.Errorf("logs = %q", logs)
	}
}

func TestTCPReportsOtherErrorsAtOnce(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := TCP(t.Context(), ln.Addr().String(), t.Logf); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("a taken port must fail at once, got %v", err)
	}
}

// 192.0.2.0/24 is reserved for documentation, so no computer has the address.
func TestTCPStopsWaitingWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	ln, err := TCP(ctx, "192.0.2.1:0", t.Logf)
	if err == nil {
		ln.Close()
		t.Skip("this computer may bind addresses it does not have (ip_nonlocal_bind)")
	}
	if !errors.Is(err, syscall.EADDRNOTAVAIL) || ctx.Err() == nil {
		t.Fatalf("want the bind error after the wait was cancelled, got %v (ctx %v)", err, ctx.Err())
	}
}
