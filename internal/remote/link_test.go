package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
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

	// The notice comes first, every time, for ptm prime too, until ptm-link connects or the user declines it.
	for _, hd := range []map[string]string{from("100.64.0.1"), from("100.64.0.1"), from("100.64.0.1", "User-Agent", "ptm-prime")} {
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
		return do(t, h, "POST", "/mcp", strings.NewReader(body), hd).Body.String()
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
	if rec := do(t, h, "POST", "/mcp", strings.NewReader(body), from("100.64.0.2")); rec.Code != 200 || strings.Contains(rec.Body.String(), `"isError":true`) {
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
		return do(t, h, "POST", "/mcp", strings.NewReader(body), from("100.64.0.3")).Body.String()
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
		return do(t, h, "POST", "/mcp", strings.NewReader(body), hd).Body.String()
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
