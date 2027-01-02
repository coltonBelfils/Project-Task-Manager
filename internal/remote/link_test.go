package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/httpcore"
	"ptm/internal/model"
	"ptm/internal/store"
)

func doFrom(t *testing.T, h http.Handler, remoteAddr, method, path string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	for k, v := range headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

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
		rec := doFrom(t, h, "127.0.0.1:50000", "POST", "/mcp", strings.NewReader(body), hd)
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
	rec := doFrom(t, h, "127.0.0.1:50000", "GET", "/link/install.sh", nil, map[string]string{"X-Forwarded-For": "100.64.0.1"})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "server='https://example.com'") || !strings.Contains(rec.Body.String(), "setup --server") {
		t.Fatalf("installer: %d %s", rec.Code, rec.Body)
	}
	if rec := doFrom(t, h, "127.0.0.1:50000", "GET", "/link/install.sh", nil, map[string]string{"X-Forwarded-Host": "x;rm -rf ~"}); rec.Code != 404 {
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

	// The notice comes first, every time, until ptm-link connects or the user declines it.
	for _, hd := range []map[string]string{from("100.64.0.1"), from("100.64.0.1")} {
		var rpc struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(next(hd)), &rpc); err != nil {
			t.Fatal(err)
		}
		c := rpc.Result.Content
		if len(c) < 2 || !strings.Contains(c[0].Text, "install_link") || !strings.Contains(c[0].Text, "curl -fsSL https://example.com/link/install.sh | sh") ||
			!strings.HasPrefix(c[1].Text, "{") {
			t.Fatalf("notice is not the first block: %+v", c)
		}
	}
	initialize := func(hd map[string]string) string {
		body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"t","version":"1"}}}`
		return doFrom(t, h, "127.0.0.1:50000", "POST", "/mcp", strings.NewReader(body), hd).Body.String()
	}
	if !strings.Contains(initialize(from("100.64.0.1")), "install_link") {
		t.Fatal("no notice in the server instructions")
	}
	// Declining is per user and computer.
	hd := from("100.64.0.1")
	hd["Authorization"] = "Bearer " + bob
	if !strings.Contains(next(hd), "install_link") {
		t.Fatal("no notice for another user")
	}

	// The user declines it on one computer.
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_team","arguments":{"project":"TM","action":"settings","link_notice":false}}}`
	if rec := doFrom(t, h, "127.0.0.1:50000", "POST", "/mcp", strings.NewReader(body), from("100.64.0.2")); rec.Code != 200 || strings.Contains(rec.Body.String(), `"isError":true`) {
		t.Fatalf("decline: %s", rec.Body)
	}
	if strings.Contains(next(from("100.64.0.2")), "install_link") || strings.Contains(initialize(from("100.64.0.2")), "install_link") {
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
	lines, closeStream := openStream(t, "http://"+ln.Addr().String(), tokA, "mac&addr=100.64.0.3&addr=fd7a::3")
	select {
	case <-lines:
	case <-time.After(3 * time.Second):
		t.Fatal("stream sent nothing")
	}
	ping := func() string {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_team","arguments":{"action":"ping"}}}`
		return doFrom(t, h, "127.0.0.1:50000", "POST", "/mcp", strings.NewReader(body), from("100.64.0.3")).Body.String()
	}
	if got := ping(); !strings.Contains(got, `link\":\"connected`) {
		t.Fatalf("ping with ptm-link connected: %s", got)
	}
	defer func() {
		closeStream()
		deadline := time.Now().Add(3 * time.Second)
		for got := ping(); !strings.Contains(got, `link\":\"not connected`); got = ping() {
			if time.Now().After(deadline) {
				t.Fatalf("ping after ptm-link left: %s", got)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	for _, a := range []string{"100.64.0.3", "fd7a::3", "127.0.0.1"} {
		if strings.Contains(next(from(a)), "install_link") {
			t.Fatalf("notice on %s, which runs ptm-link", a)
		}
	}
}

func TestClientAddrAndPublicURL(t *testing.T) {
	a := &App{}
	r, _ := http.NewRequest("GET", "http://100.115.121.63:8788/mcp", nil)
	r.RemoteAddr = "100.64.0.9:5555"
	if got := a.proxy().ClientAddr(r); got != "100.64.0.9" {
		t.Fatalf("clientAddr = %q", got)
	}
	if got := a.proxy().BaseURL(r); got != "http://100.115.121.63:8788" {
		t.Fatalf("publicURL = %q", got)
	}
	// Non-loopback requests must ignore X-Forwarded-* unless TrustProxy is enabled.
	r.Host = "music-pi.example.ts.net:8443"
	r.Header.Set("X-Forwarded-For", "100.64.0.7")
	r.Header.Set("X-Forwarded-Host", "evil.example")
	r.Header.Set("X-Forwarded-Proto", "https")
	if gotAddr, gotURL := a.proxy().ClientAddr(r), a.proxy().BaseURL(r); gotAddr != "100.64.0.9" || gotURL != "http://music-pi.example.ts.net:8443" {
		t.Fatalf("untrusted X-Forwarded-*: addr=%q url=%q", gotAddr, gotURL)
	}
	// Loopback proxies (IPv4 and IPv6) honor X-Forwarded-*.
	for _, peer := range []string{"127.0.0.1:5555", "[::1]:5555"} {
		r.RemoteAddr = peer
		if gotAddr, gotURL := a.proxy().ClientAddr(r), a.proxy().BaseURL(r); gotAddr != "100.64.0.7" || gotURL != "https://evil.example" {
			t.Fatalf("loopback proxy %s: addr=%q url=%q", peer, gotAddr, gotURL)
		}
	}
	// TrustProxy allows X-Forwarded-* from non-loopback proxies too.
	trustedApp := &App{cfg: Config{TrustProxy: true}}
	r.RemoteAddr = "100.64.0.9:5555"
	if gotAddr, gotURL := trustedApp.proxy().ClientAddr(r), trustedApp.proxy().BaseURL(r); gotAddr != "100.64.0.7" || gotURL != "https://evil.example" {
		t.Fatalf("TrustProxy: addr=%q url=%q", gotAddr, gotURL)
	}
	// Configured PublicURL overrides both direct Host and proxy headers.
	configuredApp := &App{cfg: Config{PublicURL: "https://canonical.example:8443", TrustProxy: true}}
	if got := configuredApp.proxy().BaseURL(r); got != "https://canonical.example:8443" {
		t.Fatalf("configured PublicURL = %q", got)
	}
	r.RemoteAddr = "127.0.0.1:5555"
	if got := configuredApp.proxy().BaseURL(r); got != "https://canonical.example:8443" {
		t.Fatalf("configured PublicURL behind loopback = %q", got)
	}
}

func TestInstallScriptProxyTrustAndPublicURL(t *testing.T) {
	setupApp := func(t *testing.T, mutate func(*Config)) (*App, http.Handler) {
		t.Helper()
		dir := t.TempDir()
		links := filepath.Join(dir, "link")
		if err := os.MkdirAll(links, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(links, "ptm-link-darwin-arm64"), []byte("program"), 0o644); err != nil {
			t.Fatal(err)
		}
		a := newApp(t, filepath.Join(dir, "ptm.db"), func(c *Config) {
			c.LinkDir = links
			if mutate != nil {
				mutate(c)
			}
		})
		return a, a.Handler()
	}

	// Non-loopback client spoofing X-Forwarded-Host/Proto/For gets the real Host, not evil.example.
	_, h := setupApp(t, nil)
	rec := doFrom(t, h, "198.51.100.20:54321", "GET", "/link/install.sh", nil, map[string]string{
		"Host":              "real.example:8788",
		"X-Forwarded-Host":  "evil.example",
		"X-Forwarded-Proto": "https",
		"X-Forwarded-For":   "100.64.0.1",
	})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "server='http://real.example:8788'") || strings.Contains(rec.Body.String(), "evil.example") {
		t.Fatalf("non-loopback spoofed headers: %d %s", rec.Code, rec.Body)
	}
	if rec := doFrom(t, h, "198.51.100.20:54321", "GET", "/link/install.sh", nil, map[string]string{"Host": "x;rm -rf ~"}); rec.Code != 404 {
		t.Fatalf("unsafe direct Host: %d", rec.Code)
	}

	// Loopback proxy (IPv4 and IPv6) honors X-Forwarded-Host/Proto and still rejects unsafe forwarded hosts.
	for _, peer := range []string{"127.0.0.1:54321", "[::1]:54321"} {
		rec := doFrom(t, h, peer, "GET", "/link/install.sh", nil, map[string]string{
			"Host":              "127.0.0.1:8788",
			"X-Forwarded-Host":  "proxy.example:8443",
			"X-Forwarded-Proto": "https",
		})
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "server='https://proxy.example:8443'") {
			t.Fatalf("loopback %s: %d %s", peer, rec.Code, rec.Body)
		}
	}
	for _, bad := range []string{"x;rm -rf ~", "a.example, b.example"} {
		if rec := doFrom(t, h, "127.0.0.1:54321", "GET", "/link/install.sh", nil, map[string]string{"X-Forwarded-Host": bad}); rec.Code != 404 {
			t.Fatalf("loopback unsafe X-Forwarded-Host %q: %d", bad, rec.Code)
		}
	}

	// TrustProxy=true honors X-Forwarded-Host/Proto from a non-loopback proxy.
	_, trustedH := setupApp(t, func(c *Config) { c.TrustProxy = true })
	rec = doFrom(t, trustedH, "10.0.0.5:54321", "GET", "/link/install.sh", nil, map[string]string{
		"Host":              "10.0.0.2:8788",
		"X-Forwarded-Host":  "lb.example",
		"X-Forwarded-Proto": "https",
	})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "server='https://lb.example'") {
		t.Fatalf("TrustProxy=true: %d %s", rec.Code, rec.Body)
	}

	// Configured PublicURL overrides direct Host, loopback proxy headers, and TrustProxy headers,
	// and is used for worker_token mcp_url as well.
	_, pubH := setupApp(t, func(c *Config) {
		c.PublicURL = "https://canonical.example:8443/"
		c.TrustProxy = true
	})
	for _, peer := range []string{"198.51.100.20:54321", "127.0.0.1:54321"} {
		rec := doFrom(t, pubH, peer, "GET", "/link/install.sh", nil, map[string]string{
			"Host":              "other.example:8788",
			"X-Forwarded-Host":  "proxy.example",
			"X-Forwarded-Proto": "http",
		})
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "server='https://canonical.example:8443'") {
			t.Fatalf("PublicURL override from %s: %d %s", peer, rec.Code, rec.Body)
		}
	}
	if _, isErr := mcpCall(t, pubH, tokA, "ptm_project", `{"action":"create","key":"PUB","name":"Pub"}`); isErr {
		t.Fatal("create project")
	}
	if _, isErr := mcpCall(t, pubH, tokA, "ptm_add", `{"project":"PUB","title":"Leaf"}`); isErr {
		t.Fatal("add task")
	}
	out, isErr := mcpCall(t, pubH, tokA, "ptm_team", `{"project":"PUB","action":"worker_token","task":"1"}`)
	if isErr {
		t.Fatalf("worker_token error: %s", out)
	}
	var wt struct {
		Token  string `json:"token"`
		MCPURL string `json:"mcp_url"`
	}
	if err := json.Unmarshal([]byte(out), &wt); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(wt.Token, store.WorkerTokenPrefix) || wt.MCPURL != "https://canonical.example:8443/mcp?worker=PUB-1&agent=worker-pub-1" {
		t.Fatalf("worker_token reply: %s", out)
	}
}

func TestNormalizePublicURLAndEnv(t *testing.T) {
	valid := map[string]string{
		"":                               "",
		"  ":                             "",
		"https://ptm.example.com:8443":   "https://ptm.example.com:8443",
		"HTTPS://ptm.example.com:8443/":  "https://ptm.example.com:8443",
		"http://100.115.121.63:8788///":  "http://100.115.121.63:8788",
		"https://[fd7a:115c:a1e0::1]:84": "https://[fd7a:115c:a1e0::1]:84",
	}
	for raw, want := range valid {
		got, err := httpcore.NormalizePublicURL(raw)
		if err != nil || got != want {
			t.Errorf("httpcore.NormalizePublicURL(%q) = %q, %v; want %q, nil", raw, got, err, want)
		}
	}

	invalid := []string{
		"ptm.example.com:8443",
		"ftp://ptm.example.com",
		"https://user:pass@ptm.example.com",
		"https://ptm.example.com/mcp",
		"https://ptm.example.com?a=1",
		"https://ptm.example.com?",
		"https://ptm.example.com#frag",
		"https://x;rm -rf ~",
		"https://",
	}
	for _, raw := range invalid {
		if got, err := httpcore.NormalizePublicURL(raw); err == nil {
			t.Errorf("httpcore.NormalizePublicURL(%q) = %q, nil; want error", raw, got)
		}
	}

	dbPath := filepath.Join(t.TempDir(), "bad.db")
	if _, err := New(Config{DBPath: dbPath, PublicURL: "https://ptm.example.com/mcp"}); err == nil {
		t.Fatal("New accepted PublicURL with path")
	}
}

func TestLinkStreamOffersBuild(t *testing.T) {
	dir := t.TempDir()
	links := filepath.Join(dir, "link")
	if err := os.MkdirAll(links, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(links, "ptm-link-darwin-arm64"), []byte("program"), 0o644); err != nil {
		t.Fatal(err)
	}
	app := newApp(t, filepath.Join(dir, "ptm.db"), func(c *Config) { c.LinkDir = links })
	h := app.Handler()
	if _, isErr := mcpCall(t, h, tokA, "ptm_project", `{"action":"create","key":"TM","name":"Team"}`); isErr {
		t.Fatal("create project")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = Serve(ctx, ln, h) }()
	base := "http://" + ln.Addr().String()
	next := func(addr string) string {
		hd := auth(tokA)
		hd["X-Forwarded-For"] = addr
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_next","arguments":{"project":"TM"}}}`
		return doFrom(t, h, "127.0.0.1:50000", "POST", "/mcp", strings.NewReader(body), hd).Body.String()
	}
	firstUpdate := func(lines <-chan model.StreamLine) *model.LinkBuild {
		t.Helper()
		timeout := time.After(3 * time.Second)
		for {
			select {
			case l := <-lines:
				if l.Type == "update" {
					return l.Update
				}
				if l.Type == "agents" {
					return nil // the update line, if any, comes before the agents
				}
			case <-timeout:
				t.Fatal("stream sent nothing")
			}
		}
	}

	// An old ptm-link says nothing about what it runs on: it gets no offer, and the user is
	// told to reinstall it once.
	old, closeOld := openStream(t, base, tokA, "mac&addr=100.64.0.7")
	if u := firstUpdate(old); u != nil {
		t.Fatalf("offer to an old ptm-link: %+v", u)
	}
	if got := next("100.64.0.7"); !strings.Contains(got, "update_link") || strings.Contains(got, "install_link") {
		t.Fatalf("no reinstall notice for an old ptm-link: %s", got)
	}
	closeOld()

	// A current one is offered the published build for its system.
	cur, _ := openStream(t, base, tokA, "mac&addr=100.64.0.8&os=darwin&arch=arm64")
	u := firstUpdate(cur)
	sum := sha256.Sum256([]byte("program"))
	if u == nil || u.File != "ptm-link-darwin-arm64" || u.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("offer: %+v", u)
	}
	if got := next("100.64.0.8"); strings.Contains(got, "update_link") || strings.Contains(got, "install_link") {
		t.Fatalf("notice for a current ptm-link: %s", got)
	}
	// No build for its system: no offer.
	other, _ := openStream(t, base, tokA, "pc&os=linux&arch=amd64")
	if u := firstUpdate(other); u != nil {
		t.Fatalf("offer without a build: %+v", u)
	}
}

func TestMachineLinkedTracksStreams(t *testing.T) {
	dir := t.TempDir()
	app := newApp(t, filepath.Join(dir, "ptm.db"))
	h := app.Handler()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = Serve(ctx, ln, h) }()

	u, err := app.accounts.Authenticate(context.Background(), tokA)
	if err != nil {
		t.Fatal(err)
	}
	if app.machineLinked(u.ID, "pc") {
		t.Fatal("machineLinked true before stream opened")
	}
	lines, closeStream := openStream(t, "http://"+ln.Addr().String(), tokA, "pc")
	select {
	case <-lines:
	case <-time.After(3 * time.Second):
		t.Fatal("stream sent nothing")
	}
	if !app.machineLinked(u.ID, "pc") {
		t.Fatal("machineLinked false while stream open")
	}
	closeStream()
	deadline := time.Now().Add(3 * time.Second)
	for app.machineLinked(u.ID, "pc") {
		if time.Now().After(deadline) {
			t.Fatal("machineLinked stayed true after stream closed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHarnessMCPNoticeInNext(t *testing.T) {
	dir := t.TempDir()
	linkDir := filepath.Join(dir, "link")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linkDir, "ptm-link-darwin-arm64"), []byte("bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	app := newApp(t, filepath.Join(dir, "ptm.db"), func(c *Config) { c.LinkDir = linkDir; c.TrustProxy = true })
	h := app.Handler()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = Serve(ctx, ln, h) }()
	base := "http://" + ln.Addr().String()

	stream, closeStream := openStream(t, base, tokA, "mba&addr=100.64.0.9&os=darwin&arch=arm64")
	defer closeStream()
	select {
	case <-stream:
	case <-time.After(3 * time.Second):
		t.Fatal("stream sent nothing")
	}

	postCaps := func(harnesses string) {
		body := `{"machine":"mba","os":"darwin","arch":"arm64","harnesses":` + harnesses + `}`
		hd := map[string]string{"Authorization": "Bearer " + tokA, "Content-Type": "application/json"}
		if rec := doFrom(t, h, "100.64.0.9:50000", "POST", "/v1/link/capabilities", strings.NewReader(body), hd); rec.Code != 200 {
			t.Fatalf("capabilities: %d %s", rec.Code, rec.Body)
		}
	}
	next := func(addr string) string {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_next","arguments":{"all_projects":true}}}`
		hd := map[string]string{"Authorization": "Bearer " + tokA, "X-Forwarded-For": addr, "X-Forwarded-Host": "example.com", "X-Forwarded-Proto": "https"}
		return doFrom(t, h, "127.0.0.1:50000", "POST", "/mcp", strings.NewReader(body), hd).Body.String()
	}

	postCaps(`[{"harness":"antigravity","name":"Antigravity","installed":true,"status":"ok"},{"harness":"claude","name":"Claude Code","installed":true,"status":"missing"}]`)
	if got := next("100.64.0.9"); !strings.Contains(got, "harness_mcp") || !strings.Contains(got, "Claude Code (missing)") || !strings.Contains(got, "ptm-link doctor --fix") {
		t.Fatalf("expected harness_mcp notice, got: %s", got)
	}
	// Fixed clears the notice.
	postCaps(`[{"harness":"antigravity","name":"Antigravity","installed":true,"status":"ok"},{"harness":"claude","name":"Claude Code","installed":true,"status":"ok"}]`)
	if got := next("100.64.0.9"); strings.Contains(got, "harness_mcp") {
		t.Fatalf("unexpected harness_mcp after fix: %s", got)
	}
	// Unconfigured again, then suppressed by link_notice: false.
	postCaps(`[{"harness":"claude","name":"Claude Code","installed":true,"status":"stale_url"}]`)
	if got := next("100.64.0.9"); !strings.Contains(got, "Claude Code (stale_url)") {
		t.Fatalf("expected stale_url notice, got: %s", got)
	}
	decline := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_team","arguments":{"action":"settings","link_notice":false}}}`
	hd := map[string]string{"Authorization": "Bearer " + tokA, "X-Forwarded-For": "100.64.0.9", "X-Forwarded-Host": "example.com", "X-Forwarded-Proto": "https"}
	_ = doFrom(t, h, "127.0.0.1:50000", "POST", "/mcp", strings.NewReader(decline), hd)
	if got := next("100.64.0.9"); strings.Contains(got, "harness_mcp") {
		t.Fatalf("unexpected harness_mcp after link_notice:false: %s", got)
	}
}
