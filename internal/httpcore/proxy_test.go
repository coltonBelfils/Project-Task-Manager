package httpcore

import (
	"crypto/tls"
	"net/http/httptest"
	"testing"
)

func TestLoopback(t *testing.T) {
	for h, want := range map[string]bool{"127.0.0.1": true, "localhost": true, "::1": true, "[::1]": true, "app.localhost": true, "LOCALHOST.": true,
		"10.0.0.5": false, "evil.example": false, "localhost.evil.example": false, "": false} {
		if got := IsLoopbackHost(h); got != want {
			t.Errorf("IsLoopbackHost(%q) = %v", h, got)
		}
	}
	for addr, want := range map[string]bool{"127.0.0.1:8787": true, "localhost:80": true, "[::1]:9000": true,
		":8787": false, "0.0.0.0:8787": false, "10.0.0.5:80": false, "example.com:80": false, "app.localhost:80": false, "nonsense": false} {
		if got := IsLoopbackAddr(addr); got != want {
			t.Errorf("IsLoopbackAddr(%q) = %v", addr, got)
		}
	}
}

// BaseURL and ClientAddr are tested through the hosted server (internal/remote/link_test.go).
func TestIsHTTPS(t *testing.T) {
	for _, c := range []struct {
		name, peer, proto, forwardedFor string
		tls, trust, want                bool
	}{
		{name: "plain", peer: "127.0.0.1:1"},
		{name: "own TLS", peer: "192.0.2.1:1", tls: true, want: true},
		{name: "local proxy", peer: "127.0.0.1:1", proto: "HTTPS", want: true},
		{name: "local proxy that does not name the protocol", peer: "[::1]:1", forwardedFor: "192.0.2.1", want: true},
		{name: "local proxy, plain http", peer: "127.0.0.1:1", proto: "http", forwardedFor: "192.0.2.1"},
		{name: "a stranger's claim", peer: "192.0.2.1:1", proto: "https", forwardedFor: "192.0.2.9"},
		{name: "trusted proxy elsewhere", peer: "192.0.2.1:1", proto: "https", trust: true, want: true},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.peer
		if c.tls {
			r.TLS = &tls.ConnectionState{}
		}
		if c.proto != "" {
			r.Header.Set("X-Forwarded-Proto", c.proto)
		}
		if c.forwardedFor != "" {
			r.Header.Set("X-Forwarded-For", c.forwardedFor)
		}
		if got := (Proxy{Trust: c.trust}).IsHTTPS(r); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
