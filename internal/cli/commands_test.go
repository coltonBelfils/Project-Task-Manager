package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"ptm/internal/feedback"
	"ptm/internal/model"
	"ptm/internal/projpath"
	"ptm/internal/store"
)

// The CLI runs and administers the server (PTM-876). Work on tasks, notes and plans goes through
// MCP or the web UI, whose guards the CLI would have to repeat, so a new command here needs a
// reason to exist outside them.
func TestOnlyServerAndOperatorCommands(t *testing.T) {
	want := []string{
		"dispatch", "dispatch cancel", "dispatch machines", "dispatch models", "dispatch plan", "dispatch redirect",
		"dispatch requests", "dispatch retry", "dispatch run", "dispatch runs", "dispatch settings",
		"export",
		"feedback", "feedback list", "feedback promote", "feedback set-status", "feedback show",
		"import",
		"mcp",
		"project", "project create", "project list",
		"serve",
		"token", "token create", "token list", "token revoke",
		"user", "user add", "user list", "user me", "user show", "user update",
	}
	var got []string
	var walk func(c *cobra.Command, prefix string)
	walk = func(c *cobra.Command, prefix string) {
		for _, sub := range c.Commands() {
			if !sub.Hidden {
				got = append(got, prefix+sub.Name())
				walk(sub, prefix+sub.Name()+" ")
			}
		}
	}
	walk(NewApp(io.Discard, io.Discard, nil).NewRootCmd(), "")
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("commands:\n got %q\nwant %q", got, want)
	}
}

// Whoever still types or scripts a removed command hears where its work went.
func TestRemovedCommandsPointToMCP(t *testing.T) {
	env := newCLITestEnv(t)
	for _, name := range []string{"next", "add", "setup"} {
		e := env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", name)
		if !strings.Contains(e.Error.Message, "unknown command") || !strings.Contains(e.Error.Hint, "ptm_") || !strings.Contains(e.Error.Hint, "ptm --help") {
			t.Errorf("%s: %+v", name, e.Error)
		}
	}
}

func TestProjectCreateAndList(t *testing.T) {
	env := newCLITestEnv(t)

	// Empty project list (human, --quiet, --json).
	out := env.mustRun("project", "list")
	if !strings.Contains(out, "No projects found") {
		t.Fatalf("expected empty project message, got %q", out)
	}
	if qOut := env.mustRun("--quiet", "proj", "ls"); strings.TrimSpace(qOut) != "" {
		t.Fatalf("expected empty quiet project list, got %q", qOut)
	}
	lsEnv := env.mustJSON("project", "list")
	var emptyProjs []model.ProjectSummary
	if err := json.Unmarshal(lsEnv.Data, &emptyProjs); err != nil || len(emptyProjs) != 0 {
		t.Fatalf("expected empty JSON project list, got %s (err=%v)", string(lsEnv.Data), err)
	}

	// Missing --key, invalid key, invalid --actor.
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "project", "create", "NoKey")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "project", "create", "BadKey", "--key", "1")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "--actor", "invalid", "project", "create", "BadActor", "--key", "BAD")

	// Create projects across human, --quiet, and --json modes using -k and --key + alias `proj`.
	projDirA := t.TempDir()
	humanCreate := env.mustRun("project", "create", "Alpha App", "-k", "ALP", "--slug", "alpha-app", "--desc", "Alpha desc", "--path", projDirA)
	if !strings.Contains(humanCreate, "Created project ALP (Alpha App)") || !strings.Contains(humanCreate, "at ") {
		t.Fatalf("unexpected human project create output: %q", humanCreate)
	}

	quietCreate := env.mustRun("--quiet", "proj", "create", "Beta App", "--key", "BET")
	if strings.TrimSpace(quietCreate) != "BET" {
		t.Fatalf("expected quiet key BET, got %q", quietCreate)
	}

	jsonCreate := env.mustJSON("project", "create", "Gamma App", "--key", "GAM")
	var gam model.Project
	if err := json.Unmarshal(jsonCreate.Data, &gam); err != nil || gam.Key != "GAM" || gam.Slug != "gamma-app" {
		t.Fatalf("unexpected created GAM project: %s (err=%v)", string(jsonCreate.Data), err)
	}

	// Duplicate key / duplicate slug -> ExitConflict (4).
	env.expectError(model.ExitConflict, model.ErrCodeConflict, "--json", "project", "create", "Dup Key", "--key", "ALP")
	env.expectError(model.ExitConflict, model.ErrCodeConflict, "--json", "project", "create", "Dup Slug", "--key", "DUP", "--slug", "alpha-app")

	if out := env.mustRun("project", "list"); !strings.Contains(out, "ALP") || !strings.Contains(out, "path: ") || !strings.Contains(out, "BET") {
		t.Fatalf("list: %q", out)
	}
	if out := env.mustRun("--quiet", "project", "list"); strings.Fields(out)[0] != "ALP" || len(strings.Fields(out)) != 3 {
		t.Fatalf("quiet list: %q", out)
	}
	if _, err := env.store().UpdateProject(t.Context(), "BET", store.UpdateProjectInput{Archived: new(true)}); err != nil {
		t.Fatal(err)
	}
	if out := env.mustRun("project", "list"); strings.Contains(out, "BET") {
		t.Fatalf("archived project listed: %q", out)
	}
	if out := env.mustRun("project", "list", "--archived"); !strings.Contains(out, "[ARCHIVED]") {
		t.Fatalf("list --archived: %q", out)
	}
}

func TestServeAndUsageErrors(t *testing.T) {
	env := newCLITestEnv(t)

	// serve: nil ServeFn -> ExitGeneral (1); wired ServeFn receives exact flags & store.
	env.expectError(model.ExitGeneral, model.ErrCodeGeneral, "--json", "serve")

	var gotHost, gotWebDir string
	var gotPort int
	var gotOpen bool
	var gotStore *store.Store
	stubServe := func(ctx context.Context, st *store.Store, fb feedback.Opener, host string, port int, webDir string, openBrowser bool) error {
		if fb == nil {
			t.Error("serve got no feedback opener")
		}
		gotStore = st
		gotHost = host
		gotPort = port
		gotWebDir = webDir
		gotOpen = openBrowser
		return nil
	}
	code, _, _, stderr := env.runWithServe(stubServe, "serve", "--host", "127.0.0.1", "--port", "9999", "--web-dir", "/tmp/web", "--open")
	if code != model.ExitOK || stderr != "" {
		t.Fatalf("serve with stub failed: code=%d stderr=%s", code, stderr)
	}
	if gotStore == nil || gotHost != "127.0.0.1" || gotPort != 9999 || gotWebDir != "/tmp/web" || !gotOpen {
		t.Fatalf("serve flags not forwarded properly: host=%q port=%d webDir=%q open=%v store=%v", gotHost, gotPort, gotWebDir, gotOpen, gotStore)
	}
	errServe := func(context.Context, *store.Store, feedback.Opener, string, int, string, bool) error {
		return errors.New("bind failed")
	}
	code, _, _, _ = env.runWithServe(errServe, "--json", "serve")
	if code != model.ExitGeneral {
		t.Fatalf("expected ExitGeneral on serve error, got %d", code)
	}

	// Unknown command / unknown flag (human & json).
	ukEnv := env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "no-such-cmd")
	if ukEnv.Error == nil || !strings.Contains(ukEnv.Error.Message, "unknown command") {
		t.Fatalf("expected unknown command validation error, got %+v", ukEnv.Error)
	}
	code, _, _, errOut := env.run("project", "list", "--unknown-flag")
	if code != model.ExitValidation || !strings.Contains(errOut, "ptm project list --help") {
		t.Fatalf("expected validation exit code and CommandPath hint in stderr, got code=%d stderr=%q", code, errOut)
	}
	// Missing required flag and wrong arg count are Cobra errors too: exit 2, VALIDATION_ERROR (PTM-86).
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "project", "create", "NoKey")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "project", "create")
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

	code, env, raw := runCLI(t, filepath.Join(sub, "ptm.db"), "--json", "project", "list")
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

// PTM-64: an invalid --actor or $PTM_ACTOR fails every command (exit 2), reads included.
func TestInvalidActorIsRefused(t *testing.T) {
	env := newCLITestEnv(t)
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "--actor", "bogus", "project", "list")
	t.Setenv("PTM_ACTOR", "bogus")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "project", "list")
	t.Setenv("PTM_ACTOR", "user")
	env.mustJSON("project", "list")
}

// The project comes from -p, else from the working directory: a project's path or a marker file.
func TestProjectOfTheWorkingDirectory(t *testing.T) {
	env := newCLITestEnv(t)
	alpha, beta := t.TempDir(), t.TempDir()
	env.mustJSON("project", "create", "Alpha", "--key", "ALPHA", "--path", alpha)
	env.mustJSON("project", "create", "Beta", "--key", "BETA")
	if err := os.WriteFile(filepath.Join(beta, projpath.MarkerFileName), []byte("BETA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(alpha, "pkg", "sub")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PTM_DB", env.dbPath) // and without --db
	project := func(args ...string) string {
		t.Helper()
		code, e, stdout, stderr := env.runRaw(append([]string{"--json", "dispatch", "settings"}, args...)...)
		if code != model.ExitOK {
			t.Fatalf("%v: %s %s", args, stdout, stderr)
		}
		return fbData[model.DispatchSettings](t, e).ProjectKey
	}
	t.Chdir(sub)
	if got := project(); got != "ALPHA" {
		t.Errorf("below the project's path: %s", got)
	}
	t.Chdir(beta)
	if got := project(); got != "BETA" {
		t.Errorf("marker file: %s", got)
	}
	if got := project("-p", "ALPHA"); got != "ALPHA" {
		t.Errorf("-p: %s", got)
	}
	t.Chdir(t.TempDir())
	e := env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "dispatch", "settings")
	if !strings.Contains(e.Error.Hint, "-p <KEY>") {
		t.Errorf("no project: %+v", e.Error)
	}
}

func TestMCPCLICommand(t *testing.T) {
	env := newCLITestEnv(t)
	projDir := t.TempDir()

	env.mustJSON("project", "create", "Lowlight", "--key", "LOW", "--path", projDir)
	st := env.store()
	addTask(t, st, store.CreateTaskInput{ProjectKey: "LOW", Title: "Trivial agent task", Difficulty: model.DifficultyTrivial})
	addTask(t, st, store.CreateTaskInput{ProjectKey: "LOW", Title: "Hard agent task", Difficulty: model.DifficultyHard})
	addTask(t, st, store.CreateTaskInput{ProjectKey: "LOW", Title: "User decision", OwnerRole: model.OwnerUser, Kind: model.KindDecision})

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ptm_find","arguments":{"ready":true,"owner_role":"agent","difficulty":"trivial"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ptm_start","arguments":{"task":"LOW-3"}}}`,
	}, "\n") + "\n"

	runMCP := func(args ...string) []string {
		t.Helper()
		var out, errOut bytes.Buffer
		app := NewApp(&out, &errOut, nil)
		app.In = strings.NewReader(input)
		root := app.NewRootCmd()
		root.SetArgs(append([]string{"--db", env.dbPath}, args...))
		root.SilenceErrors = true
		root.SilenceUsage = true
		if err := root.Execute(); err != nil {
			t.Fatalf("mcp execute %v failed: %v (stderr=%q)", args, err, errOut.String())
		}
		if errOut.Len() != 0 {
			t.Fatalf("expected empty stderr, got %q", errOut.String())
		}
		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		if len(lines) != 4 {
			t.Fatalf("expected 4 JSON-RPC responses (notification omitted), got %d: %q", len(lines), out.String())
		}
		return lines
	}

	// Test --cwd forwarding and --actor agent guardrail enforcement.
	lines := runMCP("mcp", "--cwd", projDir, "--actor", "agent")

	var readyResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &readyResp); err != nil {
		t.Fatal(err)
	}
	if readyResp.Result.IsError {
		t.Fatalf("ptm_find failed: %+v", readyResp)
	}
	var readyPage struct {
		Tasks []model.CompactTask `json:"tasks"`
		Total int                 `json:"total"`
	}
	if err := json.Unmarshal([]byte(readyResp.Result.Content[0].Text), &readyPage); err != nil {
		t.Fatal(err)
	}
	readyTasks := readyPage.Tasks
	if len(readyTasks) != 1 || readyTasks[0].Key != "LOW-1" {
		t.Fatalf("expected only trivial task LOW-1, got %+v", readyTasks)
	}

	var startResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[3]), &startResp); err != nil {
		t.Fatal(err)
	}
	if !startResp.Result.IsError || !strings.Contains(startResp.Result.Content[0].Text, model.ErrCodeGuardrailUserTask) {
		t.Fatalf("expected agent guardrail error on LOW-3, got %+v", startResp)
	}

	// Test -p forwarding and --actor user override.
	userLines := runMCP("-p", "LOW", "--actor", "user", "mcp")
	var userStartResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(userLines[3]), &userStartResp); err != nil {
		t.Fatal(err)
	}
	if userStartResp.Result.IsError {
		t.Fatalf("expected user actor to be allowed to start LOW-3, got %+v", userStartResp)
	}
}
