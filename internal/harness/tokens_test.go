package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTokenCandidates(t *testing.T) {
	home := t.TempDir()
	tok := func(c string) string { return "ptm_" + strings.Repeat(c, 64) }
	write := func(rel, body string) {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".claude.json", `{"mcpServers":{"ptm":{"url":"https://pi.example.ts.net:8443/mcp","headers":{"Authorization":"Bearer `+tok("a")+`"}}}}`)
	write(".gemini/config/mcp_config.json", `{"mcpServers":{"other":{"serverUrl":"https://elsewhere.example/mcp","headers":{"Authorization":"Bearer `+tok("b")+`"}}}}`)
	write(".config/ptm/token", tok("c")+"\n")
	env := map[string]string{"PTM_TOKEN": tok("a")}
	got := TokenCandidates(home, "https://pi.example.ts.net:8443", func(k string) string { return env[k] })
	var list []string
	for _, c := range got {
		list = append(list, c.Token[4:5]+"@"+c.From)
	}
	if strings.Join(list, " ") != "c@~/.config/ptm/token a@$PTM_TOKEN" {
		t.Fatalf("candidates: %v", list)
	}

	path, err := SaveToken(home, tok("a"))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); strings.TrimSpace(string(b)) != tok("a") {
		t.Fatal("not saved")
	}
	if b, _ := os.ReadFile(path + ".bak"); strings.TrimSpace(string(b)) != tok("c") {
		t.Fatal("old token not kept")
	}
}

// A worker token (PTM-335) is never offered as the user's token, even from a file naming
// the server.
func TestTokenCandidatesSkipWorkerTokens(t *testing.T) {
	home := t.TempDir()
	worker := "ptm_" + "w_" + strings.Repeat("d", 64)
	body := `{"mcpServers":{"ptm":{"url":"https://pi.example.ts.net:8443/mcp?worker=LOW-1","headers":{"Authorization":"Bearer ` + worker + `"}}}}`
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := TokenCandidates(home, "https://pi.example.ts.net:8443", func(string) string { return "" }); len(got) != 0 {
		t.Fatalf("candidates: %+v", got)
	}
}

func TestSaveServer(t *testing.T) {
	home := t.TempDir()
	path, err := SaveServer(home, "  https://pi.example.ts.net:8443/mcp/  ")
	if err != nil {
		t.Fatal(err)
	}
	want := "https://pi.example.ts.net:8443"
	if b, err := os.ReadFile(path); err != nil || strings.TrimSpace(string(b)) != want {
		t.Fatalf("prime-remote = %q, %v; want %q", b, err, want)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("prime-remote mode = %v, %v; want 0600", st.Mode(), err)
	}
	// Saving the same normalized URL is a no-op.
	if path2, err := SaveServer(home, want); err != nil || path2 != path {
		t.Fatalf("second SaveServer = %q, %v", path2, err)
	}
}
