package link

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestDaemonCapabilitiesIncludesHarnessesWithoutSecrets(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")
	home := t.TempDir()
	tok := "ptm_" + strings.Repeat("9", 64)
	const server = "https://pi.example.ts.net:8443"
	agyCfg := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	if err := os.MkdirAll(filepath.Dir(agyCfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyCfg, []byte(`{"mcpServers":{"ptm":{"serverUrl":"`+server+`/mcp","headers":{"Authorization":"Bearer `+tok+`"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{
		Client:          Client{Server: server, Token: tok},
		Machine:         "mba",
		Home:            home,
		NoProviderProbe: true,
		LookPath:        func(string) (string, error) { return "", errors.New("not found") },
	}
	caps := d.Capabilities(context.Background())
	if strings.Contains(string(caps.Harnesses), tok) || strings.Contains(string(caps.Harnesses), "Bearer") {
		t.Fatalf("harnesses leaked secret: %s", caps.Harnesses)
	}
	var list []model.MachineHarness
	if err := json.Unmarshal(caps.Harnesses, &list); err != nil {
		t.Fatal(err)
	}
	byID := map[string]model.MachineHarness{}
	for _, h := range list {
		byID[h.Harness] = h
	}
	if byID["antigravity"].Status != "ok" || !byID["antigravity"].Installed {
		t.Errorf("antigravity = %+v", byID["antigravity"])
	}
	if byID["claude"].Status != "missing" || !byID["claude"].Installed {
		t.Errorf("claude = %+v", byID["claude"])
	}
}
