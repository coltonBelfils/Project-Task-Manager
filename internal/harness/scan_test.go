package harness

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testServer = "https://pi.example.ts.net:8443"

var testToken = "ptm_" + strings.Repeat("0123456789abcdef", 4) // built at runtime so no token literal is committed

func writeFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func noBinaries(string) (string, error) { return "", errors.New("not found") }

func byHarness(list []Status) map[string]Status {
	m := map[string]Status{}
	for _, h := range list {
		m[h.Harness] = h
	}
	return m
}

func TestScanClassifies(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")
	home := t.TempDir()
	// Claude Code: user scope OK.
	writeFixture(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{"ptm":{"type":"http","url":"`+testServer+`/mcp?k=secret","headers":{"Authorization":"Bearer `+testToken+`"}}}}`)
	// Antigravity: first file has no ptm, second has a stale URL.
	writeFixture(t, filepath.Join(home, ".gemini", "config", "mcp_config.json"), `{"mcpServers":{"other":{"command":"x"}}}`)
	writeFixture(t, filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"), `{"mcpServers":{"ptm":{"serverUrl":"https://old-host:8443/mcp","headers":{"Authorization":"Bearer `+testToken+`"}}}}`)
	// Codex: disabled.
	writeFixture(t, filepath.Join(home, ".codex", "config.toml"), `model = "gpt"
[mcp_servers.other]
command = "foo"

[mcp_servers.ptm]
url = "`+testServer+`/mcp"
bearer_token_env_var = "PTM_TOKEN"
enabled = false # off for now

[mcp_servers.ptm.http_headers]
Authorization = "Bearer `+testToken+`"
`)
	// Cursor: local stdio.
	writeFixture(t, filepath.Join(home, ".cursor", "mcp.json"), `{"mcpServers":{"ptm":{"command":"/usr/local/bin/ptm","args":["mcp"]}}}`)
	// T3 Code: installed by binary.
	lookPath := func(name string) (string, error) {
		if name == "t3" {
			return "/bin/t3", nil
		}
		return "", errors.New("no")
	}
	got := byHarness(Scan(ScanOptions{Home: home, Server: testServer, LookPath: lookPath}))
	want := map[string]string{"claude": MCPOK, "antigravity": MCPStaleURL, "codex": MCPDisabled, "cursor": MCPLocalStdio, "t3": MCPInherited}
	for id, status := range want {
		if got[id].Status != status || !got[id].Installed {
			t.Errorf("%s: got %+v, want status %s", id, got[id], status)
		}
	}
	if got["claude"].URL != testServer+"/mcp" {
		t.Errorf("claude url %q", got["claude"].URL)
	}
	if got["antigravity"].Config != "~/.gemini/antigravity/mcp_config.json" {
		t.Errorf("antigravity config %q", got["antigravity"].Config)
	}
	if got["cursor"].Command != "ptm" {
		t.Errorf("cursor command %q", got["cursor"].Command)
	}
	if got["t3"].Binary != "/bin/t3" {
		t.Errorf("t3 binary %q", got["t3"].Binary)
	}
	b, _ := json.Marshal(got)
	text := string(b) + Format(Scan(ScanOptions{Home: home, Server: testServer, LookPath: lookPath}))
	for _, secret := range []string{testToken, "secret", "Bearer"} {
		if strings.Contains(text, secret) {
			t.Fatalf("scan output leaks %q: %s", secret, text)
		}
	}
}

func TestScanMissingAndNotInstalled(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{"github":{"type":"http","url":"https://api.github.com/mcp"}}}`)
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := byHarness(Scan(ScanOptions{Home: home, Server: testServer, LookPath: noBinaries}))
	if got["claude"].Status != MCPMissing {
		t.Errorf("claude %+v", got["claude"])
	}
	if got["codex"].Status != MCPMissing || got["codex"].Config != "~/.codex/config.toml" {
		t.Errorf("codex %+v", got["codex"])
	}
	for _, id := range []string{"antigravity", "cursor", "t3"} {
		if got[id].Installed || got[id].Status != MCPNotInstalled {
			t.Errorf("%s %+v", id, got[id])
		}
	}
	if out := Format(Scan(ScanOptions{Home: t.TempDir(), LookPath: noBinaries})); !strings.Contains(out, "no agent harnesses") {
		t.Errorf("empty format %q", out)
	}
}

func TestScanClaudeScopes(t *testing.T) {
	home, proj := t.TempDir(), t.TempDir()
	claude := func(project string) string {
		return `{"mcpServers":{"ptm":{"type":"http","url":"` + testServer + `/mcp"}},"projects":{"` + proj + `":` + project + `}}`
	}
	writeFixture(t, filepath.Join(proj, ".mcp.json"), `{"mcpServers":{"ptm":{"command":"ptm","args":["mcp"]}}}`)

	cases := []struct {
		name, project, status, config string
	}{
		{"project .mcp.json wins over user", `{}`, MCPLocalStdio, filepath.Join(proj, ".mcp.json")},
		{"project server turned off", `{"disabledMcpjsonServers":["ptm"]}`, MCPDisabled, filepath.Join(proj, ".mcp.json")},
		{"local scope wins", `{"mcpServers":{"ptm":{"type":"http","url":"http://localhost:8080/mcp"}}}`, MCPStaleURL, "~/.claude.json"},
		{"user server disabled in project", `{"disabledMcpServers":["ptm"]}`, MCPDisabled, filepath.Join(proj, ".mcp.json")},
	}
	for _, c := range cases {
		writeFixture(t, filepath.Join(home, ".claude.json"), claude(c.project))
		got := byHarness(Scan(ScanOptions{Home: home, Server: testServer, Dir: proj, LookPath: noBinaries}))["claude"]
		if got.Status != c.status || got.Config != c.config {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
	// No .mcp.json: the user scope applies.
	os.Remove(filepath.Join(proj, ".mcp.json"))
	writeFixture(t, filepath.Join(home, ".claude.json"), claude(`{}`))
	if got := byHarness(Scan(ScanOptions{Home: home, Server: testServer, Dir: proj, LookPath: noBinaries}))["claude"]; got.Status != MCPOK {
		t.Errorf("user scope: %+v", got)
	}
}

func TestScanFindsRenamedEntryAndBadJSON(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, ".cursor", "mcp.json"), `{"mcpServers":{"tasks":{"url":"`+testServer+`/mcp/"}}}`)
	writeFixture(t, filepath.Join(home, ".gemini", "config", "mcp_config.json"), `{not json`)
	got := byHarness(Scan(ScanOptions{Home: home, Server: testServer, LookPath: noBinaries}))
	if got["cursor"].Status != MCPOK {
		t.Errorf("cursor %+v", got["cursor"])
	}
	if got["antigravity"].Status != MCPMissing || !strings.Contains(got["antigravity"].Detail, "cannot parse") {
		t.Errorf("antigravity %+v", got["antigravity"])
	}
}

func TestScanT3AntigravityProfiles(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")

	t.Run("synced symlink has no warning", func(t *testing.T) {
		home := t.TempDir()
		base := filepath.Join(home, ".gemini", "config", "mcp_config.json")
		writeFixture(t, base, `{"mcpServers":{"ptm":{"serverUrl":"`+testServer+`/mcp"}}}`)
		profCfg := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "p1", "config")
		if err := os.MkdirAll(profCfg, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(base, filepath.Join(profCfg, "mcp_config.json")); err != nil {
			t.Fatal(err)
		}
		got := byHarness(Scan(ScanOptions{Home: home, Server: testServer, LookPath: noBinaries}))["antigravity"]
		if !got.Installed || got.Status != MCPOK || got.Detail != "" {
			t.Fatalf("antigravity = %+v", got)
		}
	})

	t.Run("missing profile mcp_config.json is flagged", func(t *testing.T) {
		home := t.TempDir()
		writeFixture(t, filepath.Join(home, ".gemini", "config", "mcp_config.json"), `{"mcpServers":{"ptm":{"serverUrl":"`+testServer+`/mcp"}}}`)
		profDir := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "p1")
		if err := os.MkdirAll(profDir, 0o700); err != nil {
			t.Fatal(err)
		}
		got := byHarness(Scan(ScanOptions{Home: home, Server: testServer, LookPath: noBinaries}))["antigravity"]
		if !got.Installed || got.Status != MCPOK || !strings.Contains(got.Detail, "missing or out of sync") {
			t.Fatalf("antigravity = %+v", got)
		}
	})

	t.Run("diverged separate file is flagged", func(t *testing.T) {
		home := t.TempDir()
		writeFixture(t, filepath.Join(home, ".gemini", "config", "mcp_config.json"), `{"mcpServers":{"ptm":{"serverUrl":"`+testServer+`/mcp"}}}`)
		writeFixture(t, filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "p1", "config", "mcp_config.json"),
			`{"mcpServers":{"ptm":{"serverUrl":"https://old.example/mcp"}}}`)
		got := byHarness(Scan(ScanOptions{Home: home, Server: testServer, LookPath: noBinaries}))["antigravity"]
		if !got.Installed || !strings.Contains(got.Detail, "missing or out of sync") {
			t.Fatalf("antigravity = %+v", got)
		}
	})

	t.Run("t3-only antigravity install counts as installed and missing", func(t *testing.T) {
		home := t.TempDir()
		profDir := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "p1")
		if err := os.MkdirAll(profDir, 0o700); err != nil {
			t.Fatal(err)
		}
		got := byHarness(Scan(ScanOptions{Home: home, Server: testServer, LookPath: noBinaries}))["antigravity"]
		if !got.Installed || got.Status != MCPMissing || !strings.Contains(got.Detail, "missing or out of sync") {
			t.Fatalf("antigravity = %+v", got)
		}
	})
}

func TestSameServer(t *testing.T) {
	for _, c := range []struct {
		u, s string
		want bool
	}{
		{"https://pi:8443/mcp", "https://pi:8443", true},
		{"https://PI:8443/mcp", "https://pi:8443/", true},
		{"https://pi/mcp", "https://pi:443", true},
		{"http://pi:8443/mcp", "https://pi:8443", false},
		{"https://pi:9000/mcp", "https://pi:8443", false},
		{"https://pi/a/mcp", "https://pi/b", false},
		{"https://pi/base/mcp", "https://pi/base", true},
	} {
		if got := sameServer(c.u, c.s); got != c.want {
			t.Errorf("sameServer(%q, %q) = %v", c.u, c.s, got)
		}
	}
}

func TestCodexServersQuotedTable(t *testing.T) {
	s := codexServers(strings.NewReader(`[mcp_servers."ptm"]
command = 'ptm'
args = ["mcp"]
[profiles.x]
url = "ignored"
`))
	if len(s) != 1 || s["ptm"].Command != "ptm" || s["ptm"].URL != "" {
		t.Fatalf("%+v", s)
	}
}

// T3 Code counts as installed where $T3CODE_HOME puts it.
func TestScanFindsMovedT3(t *testing.T) {
	home := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(home, "apps", "t3"))
	if got := byHarness(Scan(ScanOptions{Home: home, LookPath: noBinaries}))["t3"]; got.Installed {
		t.Fatalf("T3 found before it exists: %+v", got)
	}
	writeFixture(t, T3Settings(filepath.Join(home, "apps", "t3")), "{}")
	if got := byHarness(Scan(ScanOptions{Home: home, LookPath: noBinaries}))["t3"]; !got.Installed || got.Status != MCPInherited {
		t.Fatalf("moved T3 not found: %+v", got)
	}
}
