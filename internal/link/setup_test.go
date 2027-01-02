package link

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallAndRemoveHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("T3CODE_HOME", "") // never the real T3 folder
	claude := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(claude), 0o755); err != nil {
		t.Fatal(err)
	}
	mine := `{
  "theme": "dark",
  "hooks": {
    "Stop": [{"hooks": [{"type": "command", "command": "say done"}]}],
    "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "old/ptm-link hook claude -p X"}, {"type": "command", "command": "lint"}]}]
  },
  "model": "opus"
}
`
	if err := os.WriteFile(claude, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini"), 0o755); err != nil { // Antigravity, without a config folder yet
		t.Fatal(err)
	}
	exe := "/home/u/.local/bin/ptm-link"
	agents, err := InstallHooks(home, exe)
	if err != nil || strings.Join(agents, ",") != "Claude Code,Antigravity" {
		t.Fatalf("agents %v, %v", agents, err)
	}
	first, _ := os.ReadFile(claude)
	text := string(first)
	if !(strings.Index(text, `"theme"`) < strings.Index(text, `"hooks"`) && strings.Index(text, `"hooks"`) < strings.Index(text, `"model"`)) {
		t.Fatalf("order changed:\n%s", text)
	}
	for _, want := range []string{"say done", `"lint"`, `"matcher": "Bash"`, `"StopFailure"`, "hook claude; fi", "Edit|Write|MultiEdit|NotebookEdit"} {
		if !strings.Contains(text, want) {
			t.Errorf("settings lack %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "old/ptm-link") || strings.Count(text, "hook claude") != 6 {
		t.Fatalf("expected exactly the six new hooks:\n%s", text)
	}
	if st, _ := os.Stat(claude); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	if b, _ := os.ReadFile(claude + ".before-ptm-link"); string(b) != mine {
		t.Error("no backup of the original")
	}
	agy, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "hooks.json"))
	var parsed map[string]map[string]json.RawMessage
	if err != nil || json.Unmarshal(agy, &parsed) != nil || len(parsed["ptm-link"]) != 3 || !strings.Contains(string(agy), `decision\":\"allow`) {
		t.Fatalf("antigravity hooks: %s %v", agy, err)
	}

	// Again: nothing changes.
	if _, err := InstallHooks(home, exe); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(claude); string(again) != text {
		t.Fatalf("not idempotent:\n%s", again)
	}

	if err := RemoveHooks(home); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(claude)
	if strings.Contains(string(after), "ptm-link") || !strings.Contains(string(after), "say done") || !strings.Contains(string(after), `"lint"`) {
		t.Fatalf("after removal:\n%s", after)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".gemini", "config", "hooks.json")); strings.Contains(string(b), "ptm-link") {
		t.Fatalf("antigravity hooks left: %s", b)
	}
	if _, ok := codexEvents["StopFailure"]; ok {
		t.Fatal("codexEvents must not register StopFailure")
	}
	if _, err := InstallHooks(home, "/it's/here"); err == nil {
		t.Fatal("accepted a path that breaks the hook command")
	}
}

func TestInstallHooksInT3AntigravityProfiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("T3CODE_HOME", "")
	profile := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "abc123")
	if err := os.MkdirAll(profile, 0o700); err != nil { // T3 has not made config/ yet
		t.Fatal(err)
	}
	agents, err := InstallHooks(home, "/home/u/.local/bin/ptm-link")
	if err != nil || strings.Join(agents, ",") != "Antigravity in T3 Code" {
		t.Fatalf("agents %v, %v", agents, err)
	}
	hooks := filepath.Join(profile, "config", "hooks.json")
	b, err := os.ReadFile(hooks)
	var parsed map[string]map[string]json.RawMessage
	if err != nil || json.Unmarshal(b, &parsed) != nil || len(parsed["ptm-link"]) != 3 {
		t.Fatalf("T3 profile hooks: %s %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".gemini")); err == nil {
		t.Fatal("wrote ~/.gemini although Antigravity is not installed there")
	}
	if err := RemoveHooks(home); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(hooks); strings.Contains(string(b), "ptm-link") {
		t.Fatalf("T3 profile hooks left: %s", b)
	}

	// T3CODE_HOME moves T3's folder.
	other := t.TempDir()
	t.Setenv("T3CODE_HOME", other)
	moved := filepath.Join(other, "userdata", "providers", "antigravity", "p1")
	if err := os.MkdirAll(moved, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallHooks(home, "/home/u/.local/bin/ptm-link"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(moved, "config", "hooks.json")); !strings.Contains(string(b), "hook antigravity") {
		t.Fatalf("T3CODE_HOME profile hooks: %s", b)
	}
}

func TestInstallHooksForFiltersHarnesses(t *testing.T) {
	home := t.TempDir()
	t.Setenv("T3CODE_HOME", "")
	for _, dir := range []string{".claude", ".gemini", ".codex", filepath.Join(".t3", "userdata", "providers", "antigravity", "p1")} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	agents, err := InstallHooksFor(home, "/home/u/.local/bin/ptm-link", []string{"antigravity"})
	if err != nil || strings.Join(agents, ",") != "Antigravity,Antigravity in T3 Code" {
		t.Fatalf("agents = %v, err = %v", agents, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); err == nil {
		t.Error("unexpectedly wrote Claude Code hooks")
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "hooks.json")); err == nil {
		t.Error("unexpectedly wrote Codex hooks")
	}
}

func TestProjectFromAgentsMD(t *testing.T) {
	dir := t.TempDir()
	for body, want := range map[string]string{
		"# Repo\n<!-- ptm:start -->\n- Use the ptm MCP server, passing `project: \"LOW\"`.\n<!-- ptm:end -->\n": "LOW",
		"## Project Task Tracking (ptm)\npassing `project` or `cwd`\n":                                          "",
		"Other text that says project: \"NOPE\"\n":                                                              "",
	} {
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := projectIn(dir); got != want {
			t.Errorf("%q: got %q, want %q", body, got, want)
		}
	}
}

// Installing hooks leaves the rest of a settings file as the user has it: the symlink into
// their dotfiles and the text of their own hooks (PTM-921).
func TestInstallHooksKeepsTheUsersFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("T3CODE_HOME", "") // never the real T3 folder
	dotfiles := filepath.Join(home, "dotfiles", "claude.json")
	link := filepath.Join(home, ".claude", "settings.json")
	for _, d := range []string{filepath.Dir(dotfiles), filepath.Dir(link), filepath.Join(home, ".codex")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const own = `"type": "command",
            "command": "a && b > c <d> caf\u00e9",
            "timeout": 1.50`
	mine := `{
  "a&b": "x > y",
  "hooks": {
    "Stop": [
      {
        "hooks": [
          {
            ` + own + `
          }
        ]
      }
    ],
    "PreToolUse": [
      {
        "matcher": "Bash|<x>",
        "hooks": [
          {
            "type": "command",
            "command": "old/ptm-link hook claude"
          },
          {
            ` + own + `
          }
        ]
      }
    ]
  }
}
`
	if err := os.WriteFile(dotfiles, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "dotfiles", "claude.json"), link); err != nil {
		t.Fatal(err)
	}
	// Codex's file is a link whose target does not exist yet.
	codexTarget := filepath.Join(home, "dotfiles", "new", "codex.json")
	codexLink := filepath.Join(home, ".codex", "hooks.json")
	if err := os.Symlink(codexTarget, codexLink); err != nil {
		t.Fatal(err)
	}

	install := func() string {
		t.Helper()
		if _, err := InstallHooks(home, "/opt/ptm-link"); err != nil {
			t.Fatal(err)
		}
		for _, l := range []string{link, codexLink} {
			if st, err := os.Lstat(l); err != nil || st.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("%s is no longer a symlink: %v %v", l, st, err)
			}
		}
		b, err := os.ReadFile(dotfiles)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	text := install()
	if strings.Count(text, own) != 2 || !strings.Contains(text, `"a&b": "x > y"`) {
		t.Fatalf("the user's own text changed:\n%s", text)
	}
	if !strings.Contains(text, "\"matcher\": \"Bash|<x>\",\n        \"hooks\"") {
		t.Fatalf("the user's group was reordered:\n%s", text)
	}
	if strings.Contains(text, "old/ptm-link") || strings.Count(text, "/opt/ptm-link' hook claude") != len(claudeEvents) {
		t.Fatalf("the target lacks the hooks:\n%s", text)
	}
	if st, _ := os.Stat(dotfiles); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	if b, err := os.ReadFile(codexTarget); err != nil || !strings.Contains(string(b), "hook codex") {
		t.Fatalf("the dangling link's target: %q %v", b, err)
	}
	if again := install(); again != text {
		t.Fatalf("a second install changed the file:\n%s", again)
	}
	if err := RemoveHooks(home); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dotfiles); strings.Contains(string(b), "ptm-link") || strings.Count(string(b), own) != 2 {
		t.Fatalf("after removal:\n%s", b)
	}
}
