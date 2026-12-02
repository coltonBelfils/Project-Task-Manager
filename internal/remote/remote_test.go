package remote

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
)

const (
	tokA = "token-aaaaaaaaaaaaaaaa"
	tokB = "token-bbbbbbbbbbbbbbbb"
)

func newApp(t *testing.T, dbPath string, mutate ...func(*Config)) *App {
	t.Helper()
	cfg := Config{DBPath: dbPath, JournalMode: db.JournalDelete, Tokens: []string{tokA, tokB}}
	for _, m := range mutate {
		m(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func do(t *testing.T, h http.Handler, method, path string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func auth(tok string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/json"}
}

// callTool invokes an MCP tool over HTTP and returns the tool's JSON text payload.
func callTool(t *testing.T, h http.Handler, name, args string) string {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
	rec := do(t, h, http.MethodPost, "/mcp", strings.NewReader(body), auth(tokA))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s status = %d: %s", name, rec.Code, rec.Body.String())
	}
	var env struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Result.IsError || len(env.Result.Content) == 0 {
		t.Fatalf("%s failed: %s", name, rec.Body.String())
	}
	return env.Result.Content[0].Text
}

func TestNewValidatesConfig(t *testing.T) {
	dir := t.TempDir()
	if _, err := New(Config{Tokens: []string{tokA}}); err == nil {
		t.Fatal("expected error without DBPath")
	}
	if _, err := New(Config{DBPath: filepath.Join(dir, "a.db")}); err == nil || !strings.Contains(err.Error(), "PTM_MCP_TOKENS") {
		t.Fatalf("expected missing token error, got %v", err)
	}
	if _, err := New(Config{DBPath: filepath.Join(dir, "b.db"), Tokens: []string{"short"}}); err == nil {
		t.Fatal("expected short token error")
	}
	a, err := New(Config{DBPath: filepath.Join(dir, "c.db"), AllowNoAuth: true})
	if err != nil {
		t.Fatalf("AllowNoAuth: %v", err)
	}
	defer a.Close()
	rec := do(t, a.Handler(), http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("no-auth ping status = %d", rec.Code)
	}
}

func TestParseTokens(t *testing.T) {
	got := ParseTokens(" a, b\n c,,\td ")
	want := []string{"a", "b", "c", "d"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("ParseTokens = %q, want %q", got, want)
	}
	if len(ParseTokens("  ")) != 0 {
		t.Fatal("expected no tokens")
	}
}

func TestAuthOriginHealthAndRouting(t *testing.T) {
	a := newApp(t, filepath.Join(t.TempDir(), "ptm.db"), func(c *Config) {
		c.AllowedOrigins = []string{"https://ok.example"}
	})
	h := a.Handler()
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	cases := []struct {
		name    string
		headers map[string]string
		status  int
	}{
		{"no auth", map[string]string{"Content-Type": "application/json"}, http.StatusUnauthorized},
		{"wrong token", auth("token-wrong-wrong-wrong"), http.StatusUnauthorized},
		{"basic scheme", map[string]string{"Authorization": "Basic " + tokA}, http.StatusUnauthorized},
		{"token A", auth(tokA), http.StatusOK},
		{"token B", auth(tokB), http.StatusOK},
		{"lowercase scheme", map[string]string{"Authorization": "bearer " + tokA}, http.StatusOK},
		{"bad origin", map[string]string{"Authorization": "Bearer " + tokA, "Origin": "https://evil.example"}, http.StatusForbidden},
		{"good origin", map[string]string{"Authorization": "Bearer " + tokA, "Origin": "https://ok.example"}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, http.MethodPost, "/mcp", strings.NewReader(ping), tc.headers)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == http.StatusUnauthorized && !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
				t.Fatalf("missing WWW-Authenticate header")
			}
		})
	}

	if rec := do(t, h, http.MethodGet, "/healthz", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d", rec.Code)
	}
	if rec := do(t, h, http.MethodGet, "/nope", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown path status = %d", rec.Code)
	}
	if rec := do(t, h, http.MethodGet, "/admin/db", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated backup status = %d", rec.Code)
	}
	if rec := do(t, h, http.MethodGet, "/mcp", nil, auth(tokA)); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp status = %d", rec.Code)
	}
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBackupRestoreRoundTrip(t *testing.T) {
	src := newApp(t, filepath.Join(t.TempDir(), "src.db"))
	srcH := src.Handler()
	callTool(t, srcH, "ptm_project_create", `{"name":"Remote","key":"REM"}`)
	callTool(t, srcH, "ptm_add", `{"project":"REM","title":"Ship it"}`)

	rec := do(t, srcH, http.MethodGet, "/admin/db", nil, auth(tokA))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/gzip" {
		t.Fatalf("backup status = %d type = %q: %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	snapshot := rec.Body.Bytes()
	if !bytes.HasPrefix(gunzip(t, snapshot), []byte("SQLite format 3\x00")) {
		t.Fatal("backup is not a SQLite file")
	}

	dstPath := filepath.Join(t.TempDir(), "dst.db")
	dst := newApp(t, dstPath)
	// A second App on the same file stands in for another Lambda instance.
	peer := newApp(t, dstPath)
	dstH, peerH := dst.Handler(), peer.Handler()
	if out := callTool(t, peerH, "ptm_project_list", `{}`); strings.Contains(out, "REM") {
		t.Fatalf("fresh database already has REM: %s", out)
	}

	rec = do(t, dstH, http.MethodPut, "/admin/db", bytes.NewReader(snapshot), auth(tokA))
	if rec.Code != http.StatusOK {
		t.Fatalf("restore status = %d: %s", rec.Code, rec.Body.String())
	}
	var res struct {
		Projects int `json:"projects"`
		Tasks    int `json:"tasks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.Projects != 1 || res.Tasks != 1 {
		t.Fatalf("restore result = %+v (%v): %s", res, err, rec.Body.String())
	}
	if out := callTool(t, dstH, "ptm_list", `{"project":"REM"}`); !strings.Contains(out, "Ship it") {
		t.Fatalf("restored database missing task: %s", out)
	}
	// The peer still had the old file open; it must notice the replacement.
	if out := callTool(t, peerH, "ptm_list", `{"project":"REM"}`); !strings.Contains(out, "Ship it") {
		t.Fatalf("peer did not reopen the replaced database: %s", out)
	}

	var jm string
	conn, err := sql.Open("sqlite", dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.QueryRow(`PRAGMA journal_mode`).Scan(&jm); err != nil || jm != "delete" {
		t.Fatalf("restored journal_mode = %q (%v), want delete", jm, err)
	}

	// Overwriting a non-empty database needs ?replace=1.
	rec = do(t, dstH, http.MethodPut, "/admin/db", bytes.NewReader(snapshot), auth(tokA))
	if rec.Code != http.StatusConflict {
		t.Fatalf("second restore status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	rec = do(t, dstH, http.MethodPut, "/admin/db?replace=1", bytes.NewReader(snapshot), auth(tokA))
	if rec.Code != http.StatusOK {
		t.Fatalf("forced restore status = %d: %s", rec.Code, rec.Body.String())
	}
	if out := callTool(t, dstH, "ptm_list", `{"project":"REM"}`); !strings.Contains(out, "Ship it") {
		t.Fatalf("database unusable after forced restore: %s", out)
	}
}

func TestRestoreRejectsBadUploads(t *testing.T) {
	a := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := a.Handler()

	foreign := filepath.Join(t.TempDir(), "foreign.db")
	fconn, err := sql.Open("sqlite", foreign)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fconn.Exec(`CREATE TABLE notes(x TEXT)`); err != nil {
		t.Fatal(err)
	}
	_ = fconn.Close()
	foreignBytes, err := os.ReadFile(foreign)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		body   []byte
		status int
	}{
		{"not gzip", []byte("plain text"), http.StatusBadRequest},
		{"gzip garbage", gzipBytes(t, []byte("definitely not sqlite")), http.StatusUnprocessableEntity},
		{"foreign sqlite", gzipBytes(t, foreignBytes), http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, http.MethodPut, "/admin/db", bytes.NewReader(tc.body), auth(tokA))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
		})
	}
	// The live database must still work after rejected uploads.
	callTool(t, h, "ptm_project_create", `{"name":"Still","key":"STL"}`)
}
