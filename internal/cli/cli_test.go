package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ptm/internal/model"
)

type jsonEnvelope struct {
	OK       bool            `json:"ok"`
	Data     json.RawMessage `json:"data"`
	Warnings []string        `json:"warnings"`
	Error    *model.AppError `json:"error"`
}

func runCLI(t *testing.T, dbPath string, args ...string) (int, jsonEnvelope, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	fullArgs := append([]string{"--db", dbPath}, args...)
	code := Execute(fullArgs, &out, &errOut, nil)
	var env jsonEnvelope
	_ = json.Unmarshal(out.Bytes(), &env)
	return code, env, out.String() + errOut.String()
}

func TestCLIWorkflowAndGuardrails(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cli.db")
	projDir := t.TempDir()

	// Create project bound to projDir.
	code, env, raw := runCLI(t, dbPath, "--json", "project", "create", "Lowlight", "--key", "LOW", "--path", projDir)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("project create failed: code=%d raw=%s", code, raw)
	}

	// Switch CWD to projDir to test automatic project detection!
	origWD, _ := os.Getwd()
	if err := os.Chdir(projDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	// Add parent, user decision, and dependent agent leaf without passing -p LOW.
	code, env, raw = runCLI(t, dbPath, "--json", "add", "Concurrency design")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("add parent failed: code=%d raw=%s", code, raw)
	}
	var parent model.Task
	_ = json.Unmarshal(env.Data, &parent)

	code, env, raw = runCLI(t, dbPath, "--json", "add", "Pick thread model", "--for", "user", "--kind", "decision", "--parent", parent.Key)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("add user decision failed: code=%d raw=%s", code, raw)
	}
	var dec model.Task
	_ = json.Unmarshal(env.Data, &dec)

	code, env, raw = runCLI(t, dbPath, "--json", "add", "Implement ThreadPool", "--depends-on", dec.Key)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("add agent task failed: code=%d raw=%s", code, raw)
	}
	var pool model.Task
	_ = json.Unmarshal(env.Data, &pool)

	// Guardrail: agent cannot start user task (exit code 5).
	code, env, raw = runCLI(t, dbPath, "--json", "start", dec.Key)
	if code != model.ExitGuardrail || env.OK || env.Error.Code != model.ErrCodeGuardrailUserTask {
		t.Fatalf("expected ExitGuardrail for user task, got code=%d raw=%s", code, raw)
	}

	// Guardrail: agent cannot start blocked task pool (exit code 5).
	code, env, raw = runCLI(t, dbPath, "--json", "start", pool.Key)
	if code != model.ExitGuardrail || env.OK || env.Error.Code != model.ErrCodeGuardrailBlocked {
		t.Fatalf("expected ExitGuardrail for blocked task, got code=%d raw=%s", code, raw)
	}

	// Resolve decision on user's behalf -> unblocks pool!
	code, env, raw = runCLI(t, dbPath, "--json", "resolve", dec.Key, "--by-user", "--resolution", "OS 1:1 threads")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("resolve failed: code=%d raw=%s", code, raw)
	}

	// Flag needs_update on pool -> guardrail blocks start until cleared.
	code, env, raw = runCLI(t, dbPath, "--json", "flag-update", pool.Key, "--reason", "Spec changed")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("flag-update failed: code=%d raw=%s", code, raw)
	}
	code, env, raw = runCLI(t, dbPath, "--json", "start", pool.Key)
	if code != model.ExitGuardrail || env.Error.Code != model.ErrCodeGuardrailStaleTask {
		t.Fatalf("expected ExitGuardrail for stale task, got code=%d raw=%s", code, raw)
	}

	// Update + clear-update atomically, then start & complete!
	code, env, raw = runCLI(t, dbPath, "--json", "update", pool.Key, "--desc", "Refreshed spec", "--clear-update")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("update --clear-update failed: code=%d raw=%s", code, raw)
	}
	code, _, raw = runCLI(t, dbPath, "--json", "start", pool.Key)
	if code != model.ExitOK {
		t.Fatalf("start after clear failed: code=%d raw=%s", code, raw)
	}
	code, _, raw = runCLI(t, dbPath, "--json", "done", pool.Key, "--resolution", "Implemented ThreadPool")
	if code != model.ExitOK {
		t.Fatalf("done failed: code=%d raw=%s", code, raw)
	}

	// Guide, schema, and init-agent-docs tests.
	code, _, raw = runCLI(t, dbPath, "guide", "--topic", "user-tasks")
	if code != model.ExitOK || !strings.Contains(raw, "ptm_resolve") {
		t.Fatalf("guide --topic user-tasks failed: code=%d raw=%s", code, raw)
	}
	code, env, raw = runCLI(t, dbPath, "schema")
	if code != model.ExitOK || !env.OK || !strings.Contains(string(env.Data), "exit_codes") || !strings.Contains(string(env.Data), `"difficulty"`) {
		t.Fatalf("schema failed: code=%d raw=%s", code, raw)
	}
	code, _, raw = runCLI(t, dbPath, "init-agent-docs", "--format", "agents-md")
	if code != model.ExitOK || !strings.Contains(raw, "ptm_next") || !strings.Contains(raw, "ptm_ask") {
		t.Fatalf("init-agent-docs failed: code=%d raw=%s", code, raw)
	}
	// Difficulty add, filter (list & ready), update, and clear.
	code, env, raw = runCLI(t, dbPath, "--json", "add", "Hard compiler task", "--difficulty", "hard")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("add --difficulty failed: code=%d raw=%s", code, raw)
	}
	var hardTask model.Task
	_ = json.Unmarshal(env.Data, &hardTask)
	if hardTask.Difficulty != model.DifficultyHard {
		t.Fatalf("expected difficulty=hard, got %q", hardTask.Difficulty)
	}
	code, env, raw = runCLI(t, dbPath, "--json", "list", "--difficulty", "hard")
	if code != model.ExitOK || !env.OK || !strings.Contains(string(env.Data), hardTask.Key) {
		t.Fatalf("list --difficulty failed: code=%d raw=%s", code, raw)
	}
	code, env, raw = runCLI(t, dbPath, "--json", "ready", "--difficulty", "hard")
	if code != model.ExitOK || !env.OK || !strings.Contains(string(env.Data), hardTask.Key) {
		t.Fatalf("ready --difficulty failed: code=%d raw=%s", code, raw)
	}
	code, env, raw = runCLI(t, dbPath, "--json", "update", hardTask.Key, "--difficulty", "none")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("update --difficulty none failed: code=%d raw=%s", code, raw)
	}
	var clearedTask model.Task
	_ = json.Unmarshal(env.Data, &clearedTask)
	if clearedTask.Difficulty != "" {
		t.Fatalf("expected cleared difficulty '', got %q", clearedTask.Difficulty)
	}
	code, _, _ = runCLI(t, dbPath, "--json", "add", "Bad diff", "--difficulty", "impossible")
	if code != model.ExitValidation {
		t.Fatalf("expected ExitValidation(2) for invalid difficulty, got %d", code)
	}
	// Not found exit code 3.
	code, _, _ = runCLI(t, dbPath, "--json", "show", "LOW-9999")
	if code != model.ExitNotFound {
		t.Fatalf("expected ExitNotFound(3), got %d", code)
	}
}

func TestCLITrivialAndEasyFixes(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cli_fixes.db")

	code, env, raw := runCLI(t, dbPath, "--json", "project", "create", "Lowlight", "--key", "LOW")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("project create failed: code=%d raw=%s", code, raw)
	}

	// PTM-24: flag error hint uses CommandPath().
	_, _, raw = runCLI(t, dbPath, "project", "list", "--bogus-flag")
	if !strings.Contains(raw, "ptm project list --help") {
		t.Fatalf("expected 'ptm project list --help' hint, got: %s", raw)
	}

	// PTM-25: invalid --actor fails with validation error (exit code 2); --quiet emits key only.
	code, _, _ = runCLI(t, dbPath, "--actor", "robot", "add", "Test")
	if code != model.ExitValidation {
		t.Fatalf("expected ExitValidation(2) for invalid --actor, got %d", code)
	}
	code, _, raw = runCLI(t, dbPath, "-p", "LOW", "--quiet", "add", "Parent Epic", "--kind", "epic")
	if code != model.ExitOK || strings.TrimSpace(raw) != "LOW-1" {
		t.Fatalf("expected quiet add to output 'LOW-1', got code=%d raw=%q", code, raw)
	}

	// PTM-23: resolve without --by-user fails guardrail on for:user task; with --by-user prints Auto-completed parents.
	code, _, _ = runCLI(t, dbPath, "-p", "LOW", "add", "User decision", "--for", "user", "--parent", "LOW-1")
	if code != model.ExitOK {
		t.Fatal("add user child failed")
	}
	code, env, raw = runCLI(t, dbPath, "--json", "resolve", "LOW-2", "--resolution", "A")
	if code != model.ExitGuardrail || env.OK {
		t.Fatalf("expected ExitGuardrail(5) without --by-user, got code=%d raw=%s", code, raw)
	}
	code, _, raw = runCLI(t, dbPath, "resolve", "LOW-2", "--by-user", "--resolution", "A")
	if code != model.ExitOK || !strings.Contains(raw, "Auto-completed parents: LOW-1") {
		t.Fatalf("expected Auto-completed parents in resolve output, got code=%d raw=%s", code, raw)
	}

	// PTM-26: conflicting flags rejected; ready --under and list --parent infer project from task key.
	code, _, _ = runCLI(t, dbPath, "-p", "LOW", "list", "--needs-update", "--no-stale")
	if code != model.ExitValidation {
		t.Fatalf("expected ExitValidation(2) for conflicting list flags, got %d", code)
	}
	_, _, _ = runCLI(t, dbPath, "-p", "LOW", "add", "Parent2")
	_, _, _ = runCLI(t, dbPath, "-p", "LOW", "add", "Child2", "--parent", "LOW-3")
	code, env, raw = runCLI(t, dbPath, "--json", "ready", "--under", "LOW-3")
	if code != model.ExitOK || !strings.Contains(string(env.Data), "LOW-4") {
		t.Fatalf("expected ready --under LOW-3 without -p to find LOW-4, got code=%d raw=%s", code, raw)
	}
	code, env, raw = runCLI(t, dbPath, "--json", "list", "--parent", "LOW-3")
	if code != model.ExitOK || !strings.Contains(string(env.Data), "LOW-4") {
		t.Fatalf("expected list --parent LOW-3 without -p to find LOW-4, got code=%d raw=%s", code, raw)
	}

	// PTM-27: canonical keys returned for comment, dep, ref, delete.
	code, env, raw = runCLI(t, dbPath, "-p", "LOW", "--json", "comment", "4", "hello")
	if code != model.ExitOK || !strings.Contains(string(env.Data), `"task_key":"LOW-4"`) && !strings.Contains(string(env.Data), `"task_key": "LOW-4"`) {
		t.Fatalf("expected canonical task_key LOW-4 in comment JSON, got code=%d raw=%s", code, raw)
	}
	code, env, raw = runCLI(t, dbPath, "-p", "LOW", "--json", "delete", "4")
	if code != model.ExitOK || !strings.Contains(string(env.Data), "LOW-4") {
		t.Fatalf("expected canonical LOW-4 in delete JSON, got code=%d raw=%s", code, raw)
	}
}

func TestCLIPermissionDeniedDBError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod permission test when running as root")
	}

	lockedParent := filepath.Join(t.TempDir(), "locked")
	sub := filepath.Join(lockedParent, "ptm")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockedParent, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(lockedParent, 0o755)
	})

	code, env, raw := runCLI(t, filepath.Join(sub, "ptm.db"), "--json", "ready", "--for", "agent", "--difficulty", "medium")
	if code != model.ExitGeneral {
		t.Fatalf("expected ExitGeneral(%d), got %d raw=%s", model.ExitGeneral, code, raw)
	}
	if env.OK || env.Error == nil {
		t.Fatalf("expected JSON error envelope, got raw=%s", raw)
	}
	if env.Error.Code != model.ErrCodeForbidden {
		t.Fatalf("expected error code %s, got %s (raw=%s)", model.ErrCodeForbidden, env.Error.Code, raw)
	}
	if !strings.Contains(env.Error.Hint, "--db") {
		t.Fatalf("expected actionable --db hint, got %q", env.Error.Hint)
	}
	if strings.Contains(env.Error.Message, "file exists") {
		t.Fatalf("error message must not contain misleading 'file exists': %s", env.Error.Message)
	}
}

func TestCLIVerifyCmdsAndFileScopePolicy(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "verify.db")

	code, env, raw := runCLI(t, dbPath, "--json", "project", "create", "Verify", "--key", "VRF")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("project create failed: code=%d raw=%s", code, raw)
	}

	// Add with repeatable --verify-cmd (including commas) and --file-scope-policy.
	code, env, raw = runCLI(t, dbPath, "--json", "-p", "VRF", "add", "Check parser",
		"--files", "internal/cli/task.go",
		"--verify-cmd", "go vet ./...",
		"--verify-cmd", "go test -tags a,b ./internal/cli",
		"--file-scope-policy", "strict")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("add failed: code=%d raw=%s", code, raw)
	}
	var added model.Task
	_ = json.Unmarshal(env.Data, &added)
	wantCmds := []string{"go vet ./...", "go test -tags a,b ./internal/cli"}
	if !slices.Equal(added.VerifyCmds, wantCmds) || added.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("added verify fields = cmds:%v policy:%q", added.VerifyCmds, added.FileScopePolicy)
	}

	// Plain text show and context display File Scope Policy and Verify Commands.
	code, _, raw = runCLI(t, dbPath, "-p", "VRF", "show", added.Key)
	if code != model.ExitOK || !strings.Contains(raw, "File Scope Policy: strict") ||
		!strings.Contains(raw, "Verify Commands:") || !strings.Contains(raw, "$ go test -tags a,b ./internal/cli") {
		t.Fatalf("show text missing verify fields: code=%d raw=%s", code, raw)
	}
	code, _, raw = runCLI(t, dbPath, "-p", "VRF", "context", added.Key)
	if code != model.ExitOK || !strings.Contains(raw, "File Scope Policy: strict") ||
		!strings.Contains(raw, "Verify Commands:") || !strings.Contains(raw, "$ go vet ./...") {
		t.Fatalf("context text missing verify fields: code=%d raw=%s", code, raw)
	}

	// JSON show and context round-trip.
	code, env, raw = runCLI(t, dbPath, "--json", "-p", "VRF", "show", added.Key)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("show json failed: code=%d raw=%s", code, raw)
	}
	var detail model.TaskDetail
	_ = json.Unmarshal(env.Data, &detail)
	if !slices.Equal(detail.VerifyCmds, wantCmds) || detail.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("show json verify fields = cmds:%v policy:%q", detail.VerifyCmds, detail.FileScopePolicy)
	}
	code, env, raw = runCLI(t, dbPath, "--json", "-p", "VRF", "context", added.Key)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("context json failed: code=%d raw=%s", code, raw)
	}
	var dossier model.ContextDossier
	_ = json.Unmarshal(env.Data, &dossier)
	if !slices.Equal(dossier.Task.VerifyCmds, wantCmds) || dossier.Task.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("context json verify fields = cmds:%v policy:%q", dossier.Task.VerifyCmds, dossier.Task.FileScopePolicy)
	}

	// Update replaces verify commands and policy, then clears both.
	code, env, raw = runCLI(t, dbPath, "--json", "-p", "VRF", "update", added.Key,
		"--verify-cmd", "make test", "--file-scope-policy", "warn")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("update failed: code=%d raw=%s", code, raw)
	}
	var updated model.Task
	_ = json.Unmarshal(env.Data, &updated)
	if !slices.Equal(updated.VerifyCmds, []string{"make test"}) || updated.FileScopePolicy != model.FileScopeWarn {
		t.Fatalf("updated verify fields = cmds:%v policy:%q", updated.VerifyCmds, updated.FileScopePolicy)
	}

	code, env, raw = runCLI(t, dbPath, "--json", "-p", "VRF", "update", added.Key,
		"--verify-cmd", "", "--file-scope-policy", "none")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("clear update failed: code=%d raw=%s", code, raw)
	}
	var cleared model.Task
	_ = json.Unmarshal(env.Data, &cleared)
	if len(cleared.VerifyCmds) != 0 || cleared.FileScopePolicy != model.FileScopeUnset {
		t.Fatalf("cleared verify fields = cmds:%v policy:%q", cleared.VerifyCmds, cleared.FileScopePolicy)
	}

	// Invalid --file-scope-policy fails with ExitValidation.
	code, _, _ = runCLI(t, dbPath, "--json", "-p", "VRF", "add", "Bad policy", "--file-scope-policy", "always")
	if code != model.ExitValidation {
		t.Fatalf("expected ExitValidation(2) for invalid --file-scope-policy, got %d", code)
	}

	// Schema exposes file_scope_policy enum.
	code, env, raw = runCLI(t, dbPath, "schema")
	if code != model.ExitOK || !env.OK || !strings.Contains(string(env.Data), `"file_scope_policy"`) {
		t.Fatalf("schema missing file_scope_policy: code=%d raw=%s", code, raw)
	}
}
