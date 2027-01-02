package harness

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepairAllHarnessesAndIdempotency(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")
	home := t.TempDir()
	tok := "ptm_" + strings.Repeat("5", 64)

	// Claude Code: existing server and project entry must stay intact.
	writeFixture(t, filepath.Join(home, ".claude.json"), `{"theme":"dark","mcpServers":{"github":{"type":"http","url":"https://api.github.com/mcp"}}}`)
	// Antigravity: existing sibling server + T3 profile with missing mcp_config.json.
	writeFixture(t, filepath.Join(home, ".gemini", "config", "mcp_config.json"), `{"mcpServers":{"my-memory-store":{"serverUrl":"http://localhost:8000/sse"}}}`)
	prof1 := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "p1")
	if err := os.MkdirAll(prof1, 0o700); err != nil {
		t.Fatal(err)
	}
	// Second T3 profile with a diverged regular file.
	prof2Cfg := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "p2", "config", "mcp_config.json")
	writeFixture(t, prof2Cfg, `{"mcpServers":{"ptm":{"serverUrl":"https://old.example/mcp"}}}`)
	// Cursor: stale URL.
	writeFixture(t, filepath.Join(home, ".cursor", "mcp.json"), `{"mcpServers":{"ptm":{"url":"https://old.example/mcp"}}}`)
	// Codex: local stdio.
	writeFixture(t, filepath.Join(home, ".codex", "config.toml"), "[mcp_servers.ptm]\ncommand = \"ptm\"\n")

	opts := RepairOptions{Home: home, Server: testServer + "/mcp/", Token: tok, LookPath: noBinaries}
	results, err := Repair(opts)
	if err != nil {
		t.Fatalf("Repair error: %v", err)
	}
	byID := map[string]RepairResult{}
	for _, r := range results {
		byID[r.Harness] = r
	}
	if byID["claude"].Action != "configured" || byID["claude"].AfterStatus != MCPOK {
		t.Errorf("claude = %+v", byID["claude"])
	}
	if byID["antigravity"].Action != "configured" || byID["antigravity"].AfterStatus != MCPOK || byID["antigravity"].Detail != "" {
		t.Errorf("antigravity = %+v", byID["antigravity"])
	}
	if byID["cursor"].Action != "repaired" || byID["cursor"].AfterStatus != MCPOK {
		t.Errorf("cursor = %+v", byID["cursor"])
	}
	if byID["codex"].Action != "repaired" || byID["codex"].AfterStatus != MCPOK {
		t.Errorf("codex = %+v", byID["codex"])
	}

	// Sibling servers preserved and modes locked to 0600.
	claudeBody, _ := os.ReadFile(filepath.Join(home, ".claude.json"))
	if !strings.Contains(string(claudeBody), `"github"`) || !strings.Contains(string(claudeBody), `"theme": "dark"`) {
		t.Errorf("claude lost existing keys: %s", claudeBody)
	}
	agyBody, _ := os.ReadFile(filepath.Join(home, ".gemini", "config", "mcp_config.json"))
	if !strings.Contains(string(agyBody), `"my-memory-store"`) || !strings.Contains(string(agyBody), `"serverUrl": "`+testServer+`/mcp"`) {
		t.Errorf("antigravity body: %s", agyBody)
	}
	for _, rel := range []string{".claude.json", ".gemini/config/mcp_config.json", ".cursor/mcp.json", ".codex/config.toml"} {
		if st, err := os.Stat(filepath.Join(home, rel)); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v, %v; want 0600", rel, st.Mode(), err)
		}
	}
	// T3 profile p1 symlinked to ~/.gemini/config/mcp_config.json.
	prof1Link := filepath.Join(prof1, "config", "mcp_config.json")
	if fi, err := os.Lstat(prof1Link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("p1 mcp_config.json is not a symlink: %v %v", fi, err)
	}
	// Diverged T3 profile p2 updated too.
	prof2Body, _ := os.ReadFile(prof2Cfg)
	if !strings.Contains(string(prof2Body), testServer+"/mcp") {
		t.Fatalf("p2 mcp_config.json not repaired: %s", prof2Body)
	}

	// Repair output never leaks secrets.
	rawJSON, _ := json.Marshal(results)
	for _, secret := range []string{tok, "Bearer"} {
		if strings.Contains(string(rawJSON), secret) {
			t.Fatalf("repair output leaks %q: %s", secret, rawJSON)
		}
	}

	// Second run is a clean no-op.
	again, err := Repair(opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range again {
		if r.Action != "unchanged" {
			t.Errorf("second run %s = %+v; want unchanged", r.Harness, r)
		}
	}
}

func TestRepairClaudeShadowedByProjectScope(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")
	home, proj := t.TempDir(), t.TempDir()
	tok := "ptm_" + strings.Repeat("6", 64)
	writeFixture(t, filepath.Join(home, ".claude.json"), `{}`)
	writeFixture(t, filepath.Join(proj, ".mcp.json"), `{"mcpServers":{"ptm":{"command":"ptm","args":["mcp"]}}}`)
	res, err := Repair(RepairOptions{Home: home, Server: testServer, Token: tok, Dir: proj, LookPath: noBinaries})
	if err != nil || len(res) != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !strings.Contains(res[0].Detail, "overrides or disables") {
		t.Fatalf("expected shadow warning, got %+v", res[0])
	}
}

func TestProbeEndpointAndHarnesses(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")
	tok := "ptm_" + strings.Repeat("7", 64)

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26"}}`))
	}))
	defer okSrv.Close()

	badJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer badJSONSrv.Close()

	ctx := context.Background()
	if got := ProbeEndpoint(ctx, okSrv.URL+"/mcp", tok); got.Status != ProbeOK {
		t.Errorf("ok probe = %+v", got)
	}
	if got := ProbeEndpoint(ctx, okSrv.URL+"/mcp", "wrong"); got.Status != ProbeAuthFailed || got.HTTPStatus != 401 {
		t.Errorf("auth fail probe = %+v", got)
	}
	if got := ProbeEndpoint(ctx, badJSONSrv.URL+"/mcp", tok); got.Status != ProbeProtocolError {
		t.Errorf("bad json probe = %+v", got)
	}
	if got := ProbeEndpoint(ctx, "http://127.0.0.1:1/mcp", tok); got.Status != ProbeUnreachable {
		t.Errorf("unreachable probe = %+v", got)
	}

	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".gemini", "config", "mcp_config.json"),
		`{"mcpServers":{"ptm":{"serverUrl":"`+okSrv.URL+`/mcp","headers":{"Authorization":"Bearer `+tok+`"}}}}`)
	probes := ProbeHarnesses(ctx, ScanOptions{Home: home, Server: okSrv.URL, LookPath: noBinaries}, "")
	if len(probes) != 1 || probes[0].Harness != "antigravity" || probes[0].Probe.Status != ProbeOK {
		t.Fatalf("probes = %+v", probes)
	}
	b, _ := json.Marshal(probes)
	if strings.Contains(string(b), tok) || strings.Contains(string(b), "Bearer") {
		t.Fatalf("probe output leaks token: %s", b)
	}
}
