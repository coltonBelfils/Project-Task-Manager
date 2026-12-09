package remote

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLinkInstallerAndNotice(t *testing.T) {
	dir := t.TempDir()
	links := filepath.Join(dir, "link")
	app := newApp(t, filepath.Join(dir, "ptm.db"), func(c *Config) { c.LinkDir = links })
	h := app.Handler()
	bob := newUser(t, h, "bob")
	for _, tok := range []string{tokA, bob} {
		if _, isErr := mcpCall(t, h, tok, "ptm_project", `{"action":"create","key":"TM","name":"Team"}`); isErr {
			t.Fatal("create project")
		}
	}
	from := func(addr string, extra ...string) map[string]string {
		hd := auth(tokA)
		hd["X-Forwarded-For"] = "203.0.113.5, " + addr
		for i := 0; i+1 < len(extra); i += 2 {
			hd[extra[i]] = extra[i+1]
		}
		return hd
	}
	next := func(hd map[string]string) string {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_next","arguments":{"project":"TM"}}}`
		rec := do(t, h, "POST", "/mcp", strings.NewReader(body), hd)
		if rec.Code != 200 {
			t.Fatalf("ptm_next: %d %s", rec.Code, rec.Body)
		}
		return rec.Body.String()
	}

	// Without programs there is no installer and no notice.
	if rec := do(t, h, "GET", "/link/install.sh", nil, nil); rec.Code != 404 {
		t.Fatalf("installer without programs: %d", rec.Code)
	}
	if strings.Contains(next(from("100.64.0.1")), "install_link") {
		t.Fatal("notice without programs")
	}

	if err := os.MkdirAll(links, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(links, "ptm-link-darwin-arm64"), []byte("program"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := do(t, h, "GET", "/link/install.sh", nil, map[string]string{"X-Forwarded-For": "100.64.0.1"})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "server='https://example.com'") || !strings.Contains(rec.Body.String(), "setup --server") {
		t.Fatalf("installer: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "GET", "/link/install.sh", nil, map[string]string{"X-Forwarded-Host": "x;rm -rf ~"}); rec.Code != 404 {
		t.Fatalf("unsafe host: %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/link/ptm-link-darwin-arm64", nil, nil); rec.Code != 200 || rec.Body.String() != "program" {
		t.Fatalf("program: %d %s", rec.Code, rec.Body)
	}
	for _, p := range []string{"/link/ptm-link-linux-amd64", "/link/..%2Fptm.db", "/link/ptm.db"} {
		if rec := do(t, h, "GET", p, nil, nil); rec.Code != 404 {
			t.Fatalf("%s: %d", p, rec.Code)
		}
	}

	// ptm prime does not use the notice up.
	if strings.Contains(next(from("100.64.0.1", "User-Agent", "ptm-prime")), "install_link") {
		t.Fatal("notice for ptm prime")
	}
	out := next(from("100.64.0.1"))
	if !strings.Contains(out, "install_link") || !strings.Contains(out, "curl -fsSL https://example.com/link/install.sh | sh") {
		t.Fatalf("no notice: %s", out)
	}
	if strings.Contains(next(from("100.64.0.1")), "install_link") {
		t.Fatal("notice twice in a day")
	}
	// Each user and computer counts on its own.
	hd := from("100.64.0.1")
	hd["Authorization"] = "Bearer " + bob
	if !strings.Contains(next(hd), "install_link") {
		t.Fatal("another user's notice was used up")
	}
	// A day later it comes again.
	if _, err := app.conn.Exec(`UPDATE link_devices SET noticed_at = '2026-01-01T00:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(next(from("100.64.0.1")), "install_link") {
		t.Fatal("no notice the next day")
	}

	// The user declines it on one computer.
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_team","arguments":{"project":"TM","action":"settings","link_notice":false}}}`
	if rec := do(t, h, "POST", "/mcp", strings.NewReader(body), from("100.64.0.2")); rec.Code != 200 || strings.Contains(rec.Body.String(), `"isError":true`) {
		t.Fatalf("decline: %s", rec.Body)
	}
	if strings.Contains(next(from("100.64.0.2")), "install_link") {
		t.Fatal("notice after the user declined")
	}

	// Once ptm-link connects, agents on that computer hear nothing more, by any of its addresses.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = Serve(ctx, ln, h) }()
	lines, _ := openStream(t, "http://"+ln.Addr().String(), tokA, "mac&addr=100.64.0.3&addr=fd7a::3")
	select {
	case <-lines:
	case <-time.After(3 * time.Second):
		t.Fatal("stream sent nothing")
	}
	for _, a := range []string{"100.64.0.3", "fd7a::3", "127.0.0.1"} {
		if _, err := app.conn.Exec(`UPDATE link_devices SET noticed_at = NULL`); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(next(from(a)), "install_link") {
			t.Fatalf("notice on %s, which runs ptm-link", a)
		}
	}
}

func TestClientAddrAndPublicURL(t *testing.T) {
	r, _ := http.NewRequest("GET", "http://100.115.121.63:8788/mcp", nil)
	r.RemoteAddr = "100.64.0.9:5555"
	if got := clientAddr(r); got != "100.64.0.9" {
		t.Fatalf("clientAddr = %q", got)
	}
	if got := publicURL(r); got != "http://100.115.121.63:8788" {
		t.Fatalf("publicURL = %q", got)
	}
	r.Host = "music-pi.example.ts.net:8443"
	r.Header.Set("X-Forwarded-For", "100.64.0.7")
	if clientAddr(r) != "100.64.0.7" || publicURL(r) != "https://music-pi.example.ts.net:8443" {
		t.Fatalf("behind a proxy: %q %q", clientAddr(r), publicURL(r))
	}
}
