package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/mcp"
	"ptm/internal/model"
	"ptm/internal/store"
)

func TestSetupClaudeIdempotentAndPreservesExisting(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "unused.db")

	// Pre-populate .mcp.json, .claude/settings.json, and AGENTS.md.
	if err := os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte(`{"mcpServers":{"other":{"command":"echo"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude", "settings.json"), []byte(`{
  "permissions": {"allow": ["Bash(make test)"]},
  "hooks": {
    "SessionStart": [{"matcher": "", "hooks": [{"type": "command", "command": "echo hi"}]}]
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("# My Repo\n\nExisting rules.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, env, raw := runCLI(t, dbPath, "--json", "-p", "LOW", "setup", "claude", "--dir", dir)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("setup claude failed: code=%d raw=%s", code, raw)
	}

	mcp1, err := os.ReadFile(filepath.Join(dir, ".mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var mcpObj map[string]any
	if err := json.Unmarshal(mcp1, &mcpObj); err != nil {
		t.Fatal(err)
	}
	servers := mcpObj["mcpServers"].(map[string]any)
	if servers["other"] == nil || servers["ptm"] == nil {
		t.Fatalf("expected both other and ptm in .mcp.json: %s", mcp1)
	}

	settings1, err := os.ReadFile(filepath.Join(dir, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settingsObj map[string]any
	if err := json.Unmarshal(settings1, &settingsObj); err != nil {
		t.Fatal(err)
	}
	if settingsObj["permissions"] == nil {
		t.Fatalf("lost existing permissions in settings.json: %s", settings1)
	}
	hooks := settingsObj["hooks"].(map[string]any)
	ss := hooks["SessionStart"].([]any)
	pc := hooks["PreCompact"].([]any)
	if len(ss) != 2 || len(pc) != 1 {
		t.Fatalf("expected 2 SessionStart (existing + ptm) and 1 PreCompact, got %d and %d: %s", len(ss), len(pc), settings1)
	}
	if !strings.Contains(string(settings1), "ptm prime -p LOW") {
		t.Fatalf("expected prime command with -p LOW in settings.json: %s", settings1)
	}

	agents1, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(agents1), "Existing rules.") || !strings.Contains(string(agents1), agentsStartMarker) || !strings.Contains(string(agents1), "ptm_next") {
		t.Fatalf("unexpected AGENTS.md content:\n%s", agents1)
	}

	// Re-run and verify byte-identical idempotency.
	code, env, raw = runCLI(t, dbPath, "--json", "-p", "LOW", "setup", "claude", "--dir", dir)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("second setup claude failed: code=%d raw=%s", code, raw)
	}
	mcp2, _ := os.ReadFile(filepath.Join(dir, ".mcp.json"))
	settings2, _ := os.ReadFile(filepath.Join(dir, ".claude", "settings.json"))
	agents2, _ := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	if !bytes.Equal(mcp1, mcp2) {
		t.Fatalf(".mcp.json not idempotent:\n%s\n---\n%s", mcp1, mcp2)
	}
	if !bytes.Equal(settings1, settings2) {
		t.Fatalf("settings.json not idempotent:\n%s\n---\n%s", settings1, settings2)
	}
	if !bytes.Equal(agents1, agents2) {
		t.Fatalf("AGENTS.md not idempotent:\n%s\n---\n%s", agents1, agents2)
	}
}

func TestSetupCodexIdempotentAndPreservesExisting(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "unused.db")

	if err := os.MkdirAll(filepath.Join(dir, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".codex", "config.toml"), []byte("model = \"gpt-5\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("# Existing\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, env, raw := runCLI(t, dbPath, "--json", "setup", "codex", "--dir", dir)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("setup codex failed: code=%d raw=%s", code, raw)
	}

	skill1, err := os.ReadFile(filepath.Join(dir, ".codex", "skills", "ptm", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(skill1), "name: ptm") {
		t.Fatalf("unexpected SKILL.md:\n%s", skill1)
	}

	cfg1, err := os.ReadFile(filepath.Join(dir, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfg1), `model = "gpt-5"`) || !strings.Contains(string(cfg1), "[mcp_servers.ptm]") {
		t.Fatalf("unexpected config.toml:\n%s", cfg1)
	}

	agents1, _ := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	if !strings.Contains(string(agents1), "# Existing") || !strings.Contains(string(agents1), agentsStartMarker) {
		t.Fatalf("unexpected AGENTS.md:\n%s", agents1)
	}

	// Re-run and verify idempotency.
	code, env, raw = runCLI(t, dbPath, "--json", "setup", "codex", "--dir", dir)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("second setup codex failed: code=%d raw=%s", code, raw)
	}
	skill2, _ := os.ReadFile(filepath.Join(dir, ".codex", "skills", "ptm", "SKILL.md"))
	cfg2, _ := os.ReadFile(filepath.Join(dir, ".codex", "config.toml"))
	agents2, _ := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	if !bytes.Equal(skill1, skill2) || !bytes.Equal(cfg1, cfg2) || !bytes.Equal(agents1, agents2) {
		t.Fatalf("codex setup not idempotent")
	}
}

func TestPrimeOutputBudgetAndSections(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "prime.db")
	projDir := t.TempDir()

	code, _, raw := runCLI(t, dbPath, "project", "create", "Busy Project", "--key", "BUSY", "--path", projDir)
	if code != model.ExitOK {
		t.Fatalf("project create: %s", raw)
	}

	// Add pinned notes, blocking user decision, stale task, in-progress task, and 25 ready tasks.
	for i := 1; i <= 6; i++ {
		code, _, raw = runCLI(t, dbPath, "-p", "BUSY", "note", "add", fmt.Sprintf("Convention %d", i), "--body", "Keep tests fast", "--pin")
		if code != model.ExitOK {
			t.Fatalf("note add: %s", raw)
		}
	}
	code, env, raw := runCLI(t, dbPath, "--json", "-p", "BUSY", "add", "Pick auth method", "--for", "user", "--kind", "decision")
	if code != model.ExitOK {
		t.Fatalf("add user dec: %s", raw)
	}
	var dec model.Task
	_ = json.Unmarshal(env.Data, &dec)

	code, env, raw = runCLI(t, dbPath, "--json", "-p", "BUSY", "add", "Build login", "--depends-on", dec.Key)
	if code != model.ExitOK {
		t.Fatalf("add blocked: %s", raw)
	}

	code, env, raw = runCLI(t, dbPath, "--json", "-p", "BUSY", "add", "Stale task")
	if code != model.ExitOK {
		t.Fatalf("add stale: %s", raw)
	}
	var staleTask model.Task
	_ = json.Unmarshal(env.Data, &staleTask)
	code, _, raw = runCLI(t, dbPath, "-p", "BUSY", "flag-update", staleTask.Key, "--reason", "API changed")
	if code != model.ExitOK {
		t.Fatalf("flag-update: %s", raw)
	}

	code, env, raw = runCLI(t, dbPath, "--json", "-p", "BUSY", "add", "Active work")
	if code != model.ExitOK {
		t.Fatalf("add wip: %s", raw)
	}
	var wipTask model.Task
	_ = json.Unmarshal(env.Data, &wipTask)
	code, _, raw = runCLI(t, dbPath, "-p", "BUSY", "start", wipTask.Key)
	if code != model.ExitOK {
		t.Fatalf("start wip: %s", raw)
	}

	for i := 1; i <= 25; i++ {
		code, _, raw = runCLI(t, dbPath, "-p", "BUSY", "add", fmt.Sprintf("Ready task number %d with extra descriptive text", i))
		if code != model.ExitOK {
			t.Fatalf("add ready %d: %s", i, raw)
		}
	}

	origWD, _ := os.Getwd()
	if err := os.Chdir(projDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	var out, errOut bytes.Buffer
	code = Execute([]string{"--db", dbPath, "prime"}, &out, &errOut, nil)
	if code != model.ExitOK {
		t.Fatalf("prime failed (%d): %s", code, errOut.String())
	}
	text := out.String()
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > maxPrimeLines {
		t.Fatalf("prime output exceeded %d lines (%d lines):\n%s", maxPrimeLines, len(lines), text)
	}
	for _, want := range []string{"PTM [BUSY]", "Log every task the user gives you", "Workflow: ptm_add", "Pinned notes:", "Blocking user decisions", "Needs update", "In progress:", "Ready tasks:"} {
		if !strings.Contains(text, want) {
			t.Fatalf("prime output missing %q:\n%s", want, text)
		}
	}

	// Unregistered directory exits 0 with a short hint.
	unregDir := t.TempDir()
	_ = os.Chdir(unregDir)
	out.Reset()
	errOut.Reset()
	code = Execute([]string{"--db", dbPath, "prime"}, &out, &errOut, nil)
	if code != model.ExitOK || !strings.Contains(out.String(), "no project registered") {
		t.Fatalf("expected unregistered dir prime to exit 0 with hint, got code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

func TestPrimeRemote(t *testing.T) {
	conn, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	st := store.NewLocal(conn)
	ctx := t.Context()
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "REM", Name: "Remote Project"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "REM", Title: "Remote task"}); err != nil {
		t.Fatal(err)
	}

	srv := mcp.NewServer(st, mcp.Options{ClientAddr: "100.64.0.1", LinkInstall: "curl -fsSL https://example.com/link/install.sh | sh"})
	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if gotAuth != "Bearer ptm_secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		srv.HTTPHandler().ServeHTTP(w, r)
	}))
	defer ts.Close()

	var out, errOut bytes.Buffer
	code := Execute([]string{"-p", "REM", "prime", "--remote", ts.URL, "--token", "ptm_secret"}, &out, &errOut, nil)
	if code != model.ExitOK {
		t.Fatalf("remote prime failed (%d): %s %s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "PTM [REM]") || !strings.Contains(out.String(), "Remote task") {
		t.Fatalf("unexpected remote prime output:\n%s", out.String())
	}
	// The ptm-link notice comes first.
	if !strings.HasPrefix(out.String(), "Tell the user (install_link)") || !strings.Contains(out.String(), "example.com/link/install.sh") {
		t.Fatalf("remote prime has no ptm-link notice first:\n%s", out.String())
	}
}

func TestSetupAntigravityIdempotentAndPreservesExisting(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "unused.db")
	mcpCfgPath := filepath.Join(t.TempDir(), "mcp_config.json")

	// Pre-populate .agents/hooks.json, mcp_config.json, and AGENTS.md.
	if err := os.MkdirAll(filepath.Join(dir, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".agents", "hooks.json"), []byte(`{
  "other-hook": {
    "PreToolUse": [{"matcher": "run_command", "hooks": [{"type": "command", "command": "echo ok"}]}]
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mcpCfgPath, []byte(`{"mcpServers":{"other":{"command":"echo"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("# Antigravity Repo\n\nKeep clean.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, env, raw := runCLI(t, dbPath, "--json", "-p", "LOW", "setup", "antigravity", "--dir", dir, "--mcp-config", mcpCfgPath)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("setup antigravity failed: code=%d raw=%s", code, raw)
	}

	hooks1, err := os.ReadFile(filepath.Join(dir, ".agents", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hooksObj map[string]any
	if err := json.Unmarshal(hooks1, &hooksObj); err != nil {
		t.Fatal(err)
	}
	if hooksObj["other-hook"] == nil {
		t.Fatalf("lost existing hook in .agents/hooks.json: %s", hooks1)
	}
	ptmHook, _ := hooksObj["ptm"].(map[string]any)
	ss, _ := ptmHook["SessionStart"].([]any)
	if len(ss) != 1 {
		t.Fatalf("expected 1 SessionStart handler in .agents/hooks.json: %s", hooks1)
	}
	h0, _ := ss[0].(map[string]any)
	if cmd, _ := h0["command"].(string); !strings.Contains(cmd, "ptm prime --format antigravity -p LOW") {
		t.Fatalf("unexpected SessionStart command %q in %s", cmd, hooks1)
	}

	skill1, err := os.ReadFile(filepath.Join(dir, ".agents", "skills", "ptm", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(skill1), "name: ptm") {
		t.Fatalf("unexpected SKILL.md:\n%s", skill1)
	}

	mcp1, err := os.ReadFile(mcpCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var mcpObj map[string]any
	if err := json.Unmarshal(mcp1, &mcpObj); err != nil {
		t.Fatal(err)
	}
	servers := mcpObj["mcpServers"].(map[string]any)
	if servers["other"] == nil || servers["ptm"] == nil {
		t.Fatalf("expected both other and ptm in mcp_config.json: %s", mcp1)
	}

	agents1, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(agents1), "Keep clean.") || !strings.Contains(string(agents1), agentsStartMarker) {
		t.Fatalf("unexpected AGENTS.md:\n%s", agents1)
	}

	// Re-run and verify byte-identical idempotency.
	code, env, raw = runCLI(t, dbPath, "--json", "-p", "LOW", "setup", "antigravity", "--dir", dir, "--mcp-config", mcpCfgPath)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("second setup antigravity failed: code=%d raw=%s", code, raw)
	}
	hooks2, _ := os.ReadFile(filepath.Join(dir, ".agents", "hooks.json"))
	skill2, _ := os.ReadFile(filepath.Join(dir, ".agents", "skills", "ptm", "SKILL.md"))
	mcp2, _ := os.ReadFile(mcpCfgPath)
	agents2, _ := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	if !bytes.Equal(hooks1, hooks2) || !bytes.Equal(skill1, skill2) || !bytes.Equal(mcp1, mcp2) || !bytes.Equal(agents1, agents2) {
		t.Fatalf("antigravity setup not idempotent")
	}
}

func TestPrimeAntigravityFormat(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "prime-agy.db")
	projDir := t.TempDir()

	code, _, raw := runCLI(t, dbPath, "project", "create", "Antigravity Proj", "--key", "AGY", "--path", projDir)
	if code != model.ExitOK {
		t.Fatalf("project create: %s", raw)
	}
	code, _, raw = runCLI(t, dbPath, "-p", "AGY", "add", "First task")
	if code != model.ExitOK {
		t.Fatalf("add task: %s", raw)
	}

	// Run from an unrelated directory, passing workspacePaths via Antigravity stdin JSON.
	unrelatedDir := t.TempDir()
	origWD, _ := os.Getwd()
	if err := os.Chdir(unrelatedDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	var out, errOut bytes.Buffer
	app := NewApp(&out, &errOut, nil)
	app.In = strings.NewReader(fmt.Sprintf(`{"conversationId":"c1","workspacePaths":[%q],"hookEventName":"SessionStart"}`, projDir))
	defer app.Close()

	root := app.NewRootCmd()
	root.SetArgs([]string{"--db", dbPath, "prime", "--format", "antigravity"})
	if err := root.Execute(); err != nil {
		t.Fatalf("prime --format antigravity failed: %v", err)
	}

	var resp struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("decode antigravity hook output (%s): %v", out.String(), err)
	}
	if len(resp.InjectSteps) != 1 {
		t.Fatalf("expected 1 injectStep, got %s", out.String())
	}
	msg := resp.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msg, "PTM [AGY]") || !strings.Contains(msg, "First task") {
		t.Fatalf("unexpected injected message:\n%s", msg)
	}
	if lines := strings.Split(strings.TrimRight(msg, "\n"), "\n"); len(lines) > maxPrimeLines {
		t.Fatalf("antigravity prime exceeded %d lines (%d)", maxPrimeLines, len(lines))
	}

	// Unregistered workspace returns empty JSON object {}.
	out.Reset()
	app2 := NewApp(&out, &errOut, nil)
	app2.In = strings.NewReader(fmt.Sprintf(`{"workspacePaths":[%q]}`, unrelatedDir))
	defer app2.Close()
	root2 := app2.NewRootCmd()
	root2.SetArgs([]string{"--db", dbPath, "prime", "--format", "antigravity"})
	if err := root2.Execute(); err != nil {
		t.Fatalf("unregistered prime --format antigravity failed: %v", err)
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("expected '{}' for unregistered workspace, got %q", out.String())
	}
}

func TestSetupAllIdempotent(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "unused.db")
	mcpCfgPath := filepath.Join(t.TempDir(), "mcp_config.json")

	code, env, raw := runCLI(t, dbPath, "--json", "-p", "LOW", "setup", "all", "--dir", dir, "--mcp-config", mcpCfgPath)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("setup all failed: code=%d raw=%s", code, raw)
	}

	var reply struct {
		Tool  string   `json:"tool"`
		Files []string `json:"files"`
	}
	if err := json.Unmarshal(env.Data, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Tool != "all" {
		t.Fatalf("expected tool=all, got %+v", reply)
	}

	expectedPaths := []string{
		filepath.Join(dir, ".agents", "hooks.json"),
		filepath.Join(dir, ".agents", "skills", "ptm", "SKILL.md"),
		filepath.Join(dir, ".mcp.json"),
		filepath.Join(dir, ".claude", "settings.json"),
		filepath.Join(dir, ".codex", "skills", "ptm", "SKILL.md"),
		filepath.Join(dir, ".codex", "config.toml"),
		filepath.Join(dir, "AGENTS.md"),
		mcpCfgPath,
	}
	if len(reply.Files) != len(expectedPaths) {
		t.Fatalf("expected %d deduplicated files, got %d (%v)", len(expectedPaths), len(reply.Files), reply.Files)
	}
	before := make(map[string][]byte, len(expectedPaths))
	for _, p := range expectedPaths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("missing %s: %v", p, err)
		}
		before[p] = b
	}

	// Re-run and verify idempotency.
	code, env, raw = runCLI(t, dbPath, "--json", "-p", "LOW", "setup", "all", "--dir", dir, "--mcp-config", mcpCfgPath)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("second setup all failed: code=%d raw=%s", code, raw)
	}
	for _, p := range expectedPaths {
		after, _ := os.ReadFile(p)
		if !bytes.Equal(before[p], after) {
			t.Fatalf("%s changed on re-run:\n%s\n---\n%s", p, before[p], after)
		}
	}
}

func TestPrimeProjectFromCommand(t *testing.T) {
	cases := map[string]string{
		"ptm prime":                                  "",
		"ptm prime -p LOW":                           "LOW",
		"ptm prime --format antigravity -p LOW":      "LOW",
		"ptm prime --project LOW --remote https://x": "LOW",
		"ptm prime --project=LOW":                    "LOW",
		"ptm prime -pLOW":                            "LOW",
		"echo -p LOW":                                "",
		"ptm next -p LOW":                            "",
	}
	for cmd, want := range cases {
		if got := primeProjectFromCommand(cmd); got != want {
			t.Errorf("primeProjectFromCommand(%q) = %q, want %q", cmd, got, want)
		}
	}
}

func TestSetupKeepsExistingProjectPin(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "unused.db")
	mcpCfgPath := filepath.Join(t.TempDir(), "mcp_config.json")

	// First setup pins LOW in both Claude and Antigravity hooks.
	code, env, raw := runCLI(t, dbPath, "--json", "-p", "LOW", "setup", "all", "--dir", dir, "--mcp-config", mcpCfgPath)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("setup all -p LOW failed: code=%d raw=%s", code, raw)
	}

	// Re-running each setup without -p keeps the pin and says so.
	for _, tool := range []string{"claude", "antigravity", "all"} {
		args := []string{"--json", "setup", tool, "--dir", dir}
		if tool != "claude" {
			args = append(args, "--mcp-config", mcpCfgPath)
		}
		code, env, raw = runCLI(t, dbPath, args...)
		if code != model.ExitOK || !env.OK {
			t.Fatalf("setup %s without -p failed: code=%d raw=%s", tool, code, raw)
		}
		if !strings.Contains(raw, "kept project pin -p LOW") {
			t.Fatalf("setup %s: expected a kept-pin note, got %s", tool, raw)
		}
	}
	settings, err := os.ReadFile(filepath.Join(dir, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(settings), `"ptm prime -p LOW"`) != 2 {
		t.Fatalf("expected SessionStart and PreCompact to keep ptm prime -p LOW: %s", settings)
	}
	hooks, err := os.ReadFile(filepath.Join(dir, ".agents", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hooks), "ptm prime --format antigravity -p LOW") {
		t.Fatalf("expected antigravity hook to keep -p LOW: %s", hooks)
	}

	// An explicit, different -p changes the pin and reports the change.
	code, env, raw = runCLI(t, dbPath, "--json", "-p", "NEW", "setup", "claude", "--dir", dir)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("setup claude -p NEW failed: code=%d raw=%s", code, raw)
	}
	if !strings.Contains(raw, "from -p LOW to -p NEW") {
		t.Fatalf("expected a changed-pin note, got %s", raw)
	}
	settings, _ = os.ReadFile(filepath.Join(dir, ".claude", "settings.json"))
	if strings.Contains(string(settings), "-p LOW") || strings.Count(string(settings), `"ptm prime -p NEW"`) != 2 {
		t.Fatalf("expected hooks repinned to NEW: %s", settings)
	}

	// Human output names the hook command and the note.
	var out, errOut bytes.Buffer
	if c := Execute([]string{"--db", dbPath, "setup", "claude", "--dir", dir}, &out, &errOut, nil); c != model.ExitOK {
		t.Fatalf("human setup claude failed: %s%s", out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "Hook command: ptm prime -p NEW") || !strings.Contains(out.String(), "Note: kept project pin -p NEW") {
		t.Fatalf("unexpected human output: %s", out.String())
	}
}
