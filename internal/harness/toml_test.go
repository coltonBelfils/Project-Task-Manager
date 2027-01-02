package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditCodexMCPCreateAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".codex", "config.toml")
	tok := "ptm_" + strings.Repeat("a", 64)
	url := "https://pi.example.ts.net:8443/mcp"

	if err := EditCodexMCP(path, "ptm", url, tok); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v; want 0600", st.Mode(), err)
	}
	gotURL, gotTok := codexServerAuth(path, "ptm")
	if gotURL != url || gotTok != tok {
		t.Fatalf("codexServerAuth = (%q, redacted match=%v)", gotURL, gotTok == tok)
	}
	// Idempotent second call.
	if err := EditCodexMCP(path, "ptm", url, tok); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(path)
	if string(second) != string(first) {
		t.Fatalf("not idempotent:\nfirst:\n%s\nsecond:\n%s", first, second)
	}
}

func TestEditCodexMCPReplacesExistingPreservingSiblings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	orig := `# Top comment
model = "gpt-5"

[mcp_servers.other]
command = "foo"

[mcp_servers."ptm"]
command = "/usr/local/bin/ptm"
args = ["mcp"]
enabled = false

[mcp_servers."ptm".http_headers]
Authorization = "Bearer old-token"

[profiles.fast]
model = "mini"
`
	if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	tok := "ptm_" + strings.Repeat("b", 64)
	if err := EditCodexMCP(path, "ptm", "https://pi.example.ts.net:8443/mcp", tok); err != nil {
		t.Fatal(err)
	}
	gotBytes, _ := os.ReadFile(path)
	got := string(gotBytes)
	for _, keep := range []string{"# Top comment", `model = "gpt-5"`, "[mcp_servers.other]", `command = "foo"`, "[profiles.fast]", `model = "mini"`} {
		if !strings.Contains(got, keep) {
			t.Errorf("lost %q:\n%s", keep, got)
		}
	}
	for _, drop := range []string{"/usr/local/bin/ptm", "enabled = false", "old-token"} {
		if strings.Contains(got, drop) {
			t.Errorf("kept stale %q:\n%s", drop, got)
		}
	}
	if b, err := os.ReadFile(path + ".before-ptm-link"); err != nil || string(b) != orig {
		t.Fatalf("backup mismatch: %v", err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v; want 0600", st.Mode())
	}
	if st, _ := os.Stat(path + ".before-ptm-link"); st.Mode().Perm() != 0o600 {
		t.Errorf("backup mode = %v; want 0600", st.Mode())
	}
}

func TestEditCodexMCPFollowsSymlink(t *testing.T) {
	dir := t.TempDir()
	realFile := filepath.Join(dir, "dotfiles", "config.toml")
	if err := os.MkdirAll(filepath.Dir(realFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realFile, []byte("model = \"gpt\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realFile, linkPath); err != nil {
		t.Fatal(err)
	}
	tok := "ptm_" + strings.Repeat("c", 64)
	if err := EditCodexMCP(linkPath, "ptm", "https://pi.example.ts.net:8443/mcp", tok); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(linkPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink broken: %v %v", fi, err)
	}
	if st, _ := os.Stat(realFile); st.Mode().Perm() != 0o600 {
		t.Errorf("target mode = %v; want 0600", st.Mode())
	}
}
