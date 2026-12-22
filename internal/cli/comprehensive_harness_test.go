package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/projpath"
)

// cliTestEnv provides an isolated SQLite database and clean environment per test.
type cliTestEnv struct {
	t      *testing.T
	dbPath string
}

func newCLITestEnv(t *testing.T) *cliTestEnv {
	t.Helper()
	t.Setenv("PTM_DB", "")
	t.Setenv("PTM_FEEDBACK_DB", "")
	t.Setenv("PTM_ACTOR", "")
	t.Setenv("PTM_ACTOR_NAME", "")
	return &cliTestEnv{
		t:      t,
		dbPath: filepath.Join(t.TempDir(), "ptm.db"),
	}
}

func (e *cliTestEnv) run(args ...string) (int, jsonEnvelope, string, string) {
	e.t.Helper()
	return e.runWithServe(nil, args...)
}

func (e *cliTestEnv) runWithServe(serveFn ServeFunc, args ...string) (int, jsonEnvelope, string, string) {
	e.t.Helper()
	fullArgs := append([]string{"--db", e.dbPath}, args...)
	return e.runRawWithServe(serveFn, fullArgs...)
}

func (e *cliTestEnv) runRaw(args ...string) (int, jsonEnvelope, string, string) {
	e.t.Helper()
	return e.runRawWithServe(nil, args...)
}

func (e *cliTestEnv) runRawWithServe(serveFn ServeFunc, args ...string) (int, jsonEnvelope, string, string) {
	e.t.Helper()
	var out, errOut bytes.Buffer
	code := Execute(args, &out, &errOut, serveFn)
	var env jsonEnvelope
	_ = json.Unmarshal(out.Bytes(), &env)
	return code, env, out.String(), errOut.String()
}

func (e *cliTestEnv) mustJSON(args ...string) jsonEnvelope {
	e.t.Helper()
	hasJSON := false
	for _, a := range args {
		if a == "--json" {
			hasJSON = true
			break
		}
	}
	if !hasJSON {
		args = append([]string{"--json"}, args...)
	}
	code, env, stdout, stderr := e.run(args...)
	if code != model.ExitOK || !env.OK {
		e.t.Fatalf("command %v failed: code=%d stdout=%s stderr=%s", args, code, stdout, stderr)
	}
	return env
}

func (e *cliTestEnv) mustRun(args ...string) string {
	e.t.Helper()
	code, _, stdout, stderr := e.run(args...)
	if code != model.ExitOK {
		e.t.Fatalf("command %v failed: code=%d stdout=%s stderr=%s", args, code, stdout, stderr)
	}
	return stdout
}

func (e *cliTestEnv) expectError(wantCode int, wantErrCode string, args ...string) jsonEnvelope {
	e.t.Helper()
	code, env, stdout, stderr := e.run(args...)
	if code != wantCode {
		e.t.Fatalf("command %v: want exit code %d, got %d (stdout=%s stderr=%s)", args, wantCode, code, stdout, stderr)
	}
	if wantErrCode != "" {
		if env.Error == nil {
			e.t.Fatalf("command %v: expected JSON error %q, got stdout=%s stderr=%s", args, wantErrCode, stdout, stderr)
		}
		if env.Error.Code != wantErrCode {
			e.t.Fatalf("command %v: want error code %s, got %s (msg=%q)", args, wantErrCode, env.Error.Code, env.Error.Message)
		}
	}
	return env
}

// clone creates an independent identical SQLite database copy in a fresh TempDir.
func (e *cliTestEnv) clone(t *testing.T) *cliTestEnv {
	t.Helper()
	conn, err := db.Open(e.dbPath)
	if err != nil {
		t.Fatalf("open source db for clone: %v", err)
	}
	if _, err := conn.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		_ = conn.Close()
		t.Fatalf("checkpoint wal before clone: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close source db after checkpoint: %v", err)
	}

	dstPath := filepath.Join(t.TempDir(), "ptm.db")
	data, err := os.ReadFile(e.dbPath)
	if err != nil {
		t.Fatalf("read source db: %v", err)
	}
	if err := os.WriteFile(dstPath, data, 0o644); err != nil {
		t.Fatalf("write cloned db: %v", err)
	}
	return &cliTestEnv{
		t:      t,
		dbPath: dstPath,
	}
}

func (e *cliTestEnv) assertDBIntegrity(t *testing.T) {
	t.Helper()
	conn, err := db.Open(e.dbPath)
	if err != nil {
		t.Fatalf("open db for integrity check: %v", err)
	}
	defer conn.Close()

	var integrity string
	if err := conn.QueryRow(`PRAGMA integrity_check;`).Scan(&integrity); err != nil {
		t.Fatalf("PRAGMA integrity_check: %v", err)
	}
	if integrity != "ok" {
		t.Fatalf("expected integrity_check=ok, got %q", integrity)
	}

	rows, err := conn.Query(`PRAGMA foreign_key_check;`)
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("foreign_key_check found violating rows")
	}

	var migCount int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&migCount); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if migCount != 40 {
		t.Fatalf("expected 40 schema migrations, got %d", migCount)
	}
}

func decodeTask(t *testing.T, raw json.RawMessage) model.Task {
	t.Helper()
	var task model.Task
	if err := json.Unmarshal(raw, &task); err != nil {
		t.Fatalf("unmarshal Task: %v (raw=%s)", err, string(raw))
	}
	return task
}

func decodeTasks(t *testing.T, raw json.RawMessage) []model.Task {
	t.Helper()
	var tasks []model.Task
	if err := json.Unmarshal(raw, &tasks); err != nil {
		t.Fatalf("unmarshal []Task: %v (raw=%s)", err, string(raw))
	}
	return tasks
}

func decodeTaskDetail(t *testing.T, raw json.RawMessage) model.TaskDetail {
	t.Helper()
	var d model.TaskDetail
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("unmarshal TaskDetail: %v (raw=%s)", err, string(raw))
	}
	return d
}

// richFixture captures canonical keys across a multi-project SQLite database
// exercising every enum, relationship, hierarchy, staleness, and status state.
type richFixture struct {
	AlphaDir      string
	BetaMarkerDir string

	AlphaKey string
	BetaKey  string
	ArchKey  string

	// Representative task keys covering all states, kinds, difficulties, priorities, and graphs.
	EpicRoot           string // composite epic (level 1)
	EpicSubParent      string // composite task under epic (level 2), has open children
	ReadyAgentLeaf     string // todo, agent, ready, P0, hard, under EpicSubParent
	DoneLeaf           string // done, agent, trivial, P3, under EpicSubParent (also stale via --include-done)
	InProgressLeaf     string // in_progress, agent, P1, medium
	BlockedExternal    string // blocked, agent, P2, easy
	CancelledTask      string // cancelled, agent, P2, chore
	UserDecision       string // todo, user, decision, P0, unblocks DepOnUserLeaf
	UserQuestionEmpty  string // todo, user, question, empty desc (lint trigger)
	UserDoneTask       string // done, user, task
	UserStaleTask      string // todo, user, task, needs_update=direct
	DepOnUserLeaf      string // todo, agent, blocked by UserDecision
	DepOnCancelledLeaf string // todo, agent, depends on CancelledTask (lint trigger)
	BlockedParent      string // composite parent depending on UserDecision
	InheritedDepChild  string // todo, agent, child of BlockedParent (blocked_by_deps via parent)
	CompositeWithUser  string // composite parent containing an open user child + open agent child
	CompositeUserChild string // todo, user, child of CompositeWithUser
	CompositeAgChild   string // todo, agent, child of CompositeWithUser
	StaleDirectLeaf    string // todo, agent, needs_update=direct, expert
	StaleParent        string // composite parent flagged needs_update=direct
	StalePropChild     string // todo, agent, needs_update=propagated (origin=StaleParent)
	StaleOverrideChild string // todo, agent, needs_update=direct preserved under StaleParent
	DiamondTop         string // done, bug
	DiamondLeft        string // todo, agent, depends on DiamondTop
	DiamondRight       string // todo, agent, depends on DiamondTop
	DiamondJoin        string // todo, agent, depends on DiamondLeft + DiamondRight
	OversizedLeaf      string // todo, agent, >5 file refs (lint trigger)
	BetaReadyLeaf      string // BETA task, ready, P1, easy
	BetaCrossDepLeaf   string // BETA task depending on Alpha ReadyAgentLeaf
	ArchTask           string // task inside archived ARCH project
}

// seedRichFixture populates an isolated SQLite database via real CLI calls
// covering all 6 kinds, 5 statuses, 2 owner roles, 4 priorities, 6 difficulties,
// 5 reference types, multi-level trees, diamond & cross-project deps, staleness, and comments.
func seedRichFixture(t *testing.T) (*cliTestEnv, richFixture) {
	t.Helper()
	env := newCLITestEnv(t)

	alphaDir := t.TempDir()
	betaMarkerDir := t.TempDir()

	env.mustJSON("project", "create", "Alpha Core", "--key", "ALPHA", "--slug", "alpha-core", "--desc", "Primary alpha project", "--path", alphaDir)
	env.mustJSON("project", "create", "Beta Runtime", "--key", "BETA", "--slug", "beta-runtime", "--desc", "Cross-project companion")
	if err := os.WriteFile(filepath.Join(betaMarkerDir, projpath.MarkerFileName), []byte("BETA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env.mustJSON("project", "create", "Archived Legacy", "--key", "ARCH")

	addTask := func(args ...string) string {
		t.Helper()
		full := append([]string{"add"}, args...)
		return decodeTask(t, env.mustJSON(full...).Data).Key
	}

	var fx richFixture
	fx.AlphaDir = alphaDir
	fx.BetaMarkerDir = betaMarkerDir
	fx.AlphaKey = "ALPHA"
	fx.BetaKey = "BETA"
	fx.ArchKey = "ARCH"

	// 1. Multi-level hierarchy in ALPHA.
	fx.EpicRoot = addTask("-p", "ALPHA", "Platform Rewrite Epic", "--kind", "epic", "--priority", "0", "--tag", "core,rewrite")
	fx.EpicSubParent = addTask("-p", "ALPHA", "Backend Engine", "--parent", fx.EpicRoot, "--kind", "task", "--priority", "1", "--tag", "backend")
	fx.ReadyAgentLeaf = addTask("-p", "ALPHA", "Implement lexer tokens", "--parent", fx.EpicSubParent, "--priority", "0", "--difficulty", "hard", "--files", "lexer.go:Scan", "--accept", "lexer unit tests pass", "--tag", "backend,cli", "--desc", "Tokenizes identifiers and literals cleanly")
	fx.DoneLeaf = addTask("-p", "ALPHA", "Bootstrap module manifest", "--parent", fx.EpicSubParent, "--priority", "3", "--difficulty", "trivial", "--tag", "backend")
	env.mustJSON("done", fx.DoneLeaf, "--resolution", "go.mod initialized")

	// 2. Active, externally blocked, and cancelled tasks.
	fx.InProgressLeaf = addTask("-p", "ALPHA", "Wire SQLite WAL pool", "--priority", "1", "--difficulty", "medium", "--tag", "backend,sqlite", "--files", "db.go")
	env.mustJSON("start", fx.InProgressLeaf)

	fx.BlockedExternal = addTask("-p", "ALPHA", "Await upstream vendor SDK", "--priority", "2", "--difficulty", "easy", "--tag", "vendor")
	env.mustJSON("block", fx.BlockedExternal, "--reason", "Waiting for SDK v2 tarball")

	fx.CancelledTask = addTask("-p", "ALPHA", "Deprecated XML exporter", "--kind", "chore", "--priority", "2", "--tag", "legacy")
	env.mustJSON("cancel", fx.CancelledTask, "--reason", "Replaced by JSON")

	// 3. User tasks (decision, empty question, done, stale) and dependent tasks.
	fx.UserDecision = addTask("-p", "ALPHA", "Choose TLS backend", "--for", "user", "--kind", "decision", "--priority", "0", "--desc", "1) stdlib crypto/tls 2) rustls FFI", "--tag", "security")
	fx.UserQuestionEmpty = addTask("-p", "ALPHA", "Confirm release date", "--for", "user", "--kind", "question", "--priority", "2")
	fx.UserDoneTask = addTask("-p", "ALPHA", "Approve security audit", "--for", "user", "--kind", "task", "--priority", "1", "--desc", "Sign off checklist")
	env.mustJSON("resolve", fx.UserDoneTask, "--by-user", "--resolution", "Approved with no findings")
	fx.UserStaleTask = addTask("-p", "ALPHA", "Review revised API contract", "--for", "user", "--kind", "task", "--priority", "1", "--desc", "Review v2 endpoints")
	env.mustJSON("flag-update", fx.UserStaleTask, "--reason", "Endpoints changed")

	fx.DepOnUserLeaf = addTask("-p", "ALPHA", "Implement TLS listener", "--depends-on", fx.UserDecision, "--priority", "1", "--difficulty", "medium", "--tag", "security,backend")
	fx.DepOnCancelledLeaf = addTask("-p", "ALPHA", "Add XML schema validator", "--priority", "3", "--tag", "legacy")
	// Add dep while CancelledTask wasn't cancelled? Wait: AddDependency rejects cancelled prereq, so create prereq->add dep->cancel prereq!
	prereqToCancel := addTask("-p", "ALPHA", "Temp prereq to cancel", "--kind", "chore")
	env.mustJSON("dep", "add", fx.DepOnCancelledLeaf, "--on", prereqToCancel)
	env.mustJSON("cancel", prereqToCancel, "--reason", "Superseded")
	fx.CancelledTask = prereqToCancel

	// 4. Inherited dependency via composite parent.
	fx.BlockedParent = addTask("-p", "ALPHA", "TLS Subsystems", "--depends-on", fx.UserDecision, "--priority", "1")
	fx.InheritedDepChild = addTask("-p", "ALPHA", "Configure ALPN protocols", "--parent", fx.BlockedParent, "--priority", "1", "--difficulty", "easy", "--tag", "security")

	// 5. Composite parent containing an open user child + open agent child.
	fx.CompositeWithUser = addTask("-p", "ALPHA", "Auth Rollout", "--kind", "epic", "--priority", "1")
	fx.CompositeUserChild = addTask("-p", "ALPHA", "Provide OAuth client secret", "--parent", fx.CompositeWithUser, "--for", "user", "--desc", "Paste client secret")
	fx.CompositeAgChild = addTask("-p", "ALPHA", "Hook OAuth callback route", "--parent", fx.CompositeWithUser, "--difficulty", "easy")

	// 6. Staleness tree (direct + propagated + preserved direct child + done stale).
	fx.StaleDirectLeaf = addTask("-p", "ALPHA", "Optimize register allocator", "--priority", "0", "--difficulty", "expert", "--tag", "backend")
	env.mustJSON("flag-update", fx.StaleDirectLeaf, "--reason", "SSA IR changed")

	fx.StaleParent = addTask("-p", "ALPHA", "Refactor codegen pipeline", "--priority", "1")
	fx.StalePropChild = addTask("-p", "ALPHA", "Update instruction selection", "--parent", fx.StaleParent, "--difficulty", "hard")
	fx.StaleOverrideChild = addTask("-p", "ALPHA", "Update ABI calling convention", "--parent", fx.StaleParent, "--difficulty", "medium")
	env.mustJSON("flag-update", fx.StaleOverrideChild, "--reason", "Independent ABI change")
	env.mustJSON("flag-update", fx.StaleParent, "--reason", "Pipeline pass order changed")
	env.mustJSON("flag-update", fx.DoneLeaf, "--reason", "Manifest format bumped", "--include-done")

	// 7. Diamond DAG + bug kind + oversized leaf (6 file refs).
	fx.DiamondTop = addTask("-p", "ALPHA", "Fix parser panic on EOF", "--kind", "bug", "--priority", "0", "--difficulty", "easy", "--tag", "cli")
	env.mustJSON("done", fx.DiamondTop, "--resolution", "Guarded EOF peek")
	fx.DiamondLeft = addTask("-p", "ALPHA", "Add parser fuzz corpus", "--depends-on", fx.DiamondTop, "--tag", "cli")
	fx.DiamondRight = addTask("-p", "ALPHA", "Add parser error spans", "--depends-on", fx.DiamondTop, "--tag", "cli")
	fx.DiamondJoin = addTask("-p", "ALPHA", "Run parity suite", "--depends-on", fx.DiamondLeft+","+fx.DiamondRight, "--tag", "cli")

	fx.OversizedLeaf = addTask("-p", "ALPHA", "Touch many subsystems at once", "--files", "a.go", "--files", "b.go", "--files", "c.go", "--files", "d.go", "--files", "e.go", "--files", "f.go", "--priority", "3")

	// 8. Cross-project BETA tasks & archived ARCH task.
	fx.BetaReadyLeaf = addTask("-p", "BETA", "Build runtime scheduler", "--priority", "1", "--desc", "Small-model-ready fixture leaf.", "--files", "runtime/scheduler.go", "--verify-cmd", "go test ./runtime", "--difficulty", "easy", "--tag", "runtime")
	fx.BetaCrossDepLeaf = addTask("-p", "BETA", "Integrate Alpha lexer", "--depends-on", fx.ReadyAgentLeaf, "--priority", "2", "--desc", "Small-model-ready fixture leaf.", "--files", "runtime/scheduler.go", "--verify-cmd", "go test ./runtime", "--difficulty", "medium", "--tag", "runtime,cli")

	fx.ArchTask = addTask("-p", "ARCH", "Legacy migration note", "--priority", "3")
	env.mustJSON("project", "archive", "ARCH")

	// 9. References (all 5 types, intra & cross-project) and comments (agent & user).
	env.mustJSON("ref", "add", fx.ReadyAgentLeaf, fx.InProgressLeaf, "--type", "related", "--note", "Shared buffers")
	env.mustJSON("ref", "add", fx.ReadyAgentLeaf, fx.BetaReadyLeaf, "--type", "see_also", "--note", "Cross-project consumer")
	env.mustJSON("ref", "add", fx.DiamondJoin, fx.DoneLeaf, "--type", "supersedes")
	env.mustJSON("ref", "add", fx.DepOnUserLeaf, fx.UserDecision, "--type", "informed_by", "--note", "Uses selected TLS library")
	env.mustJSON("ref", "add", fx.OversizedLeaf, fx.StaleDirectLeaf, "--type", "duplicates")

	env.mustJSON("--actor", "agent", "--actor-name", "coder-bot", "comment", fx.ReadyAgentLeaf, "Initial lexer outline ready")
	env.mustJSON("--actor", "user", "--actor-name", "alice", "comment", fx.ReadyAgentLeaf, "Keep ASCII fast path")

	return env, fx
}

// TestEveryRegisteredCommandCovered asserts that every non-hidden command and alias
// registered on NewRootCmd() appears in our explicit coverage manifest and in `ptm schema`.
func TestEveryRegisteredCommandCovered(t *testing.T) {
	coveredCommands := []string{
		"add",
		"block",
		"cancel",
		"clear-update",
		"comment",
		"context",
		"delete",
		"dep",
		"activity", // activity_test.go
		"cost",     // cost_test.go
		"dispatch", // dispatch_test.go
		"dispatch cancel",
		"dispatch machines",
		"dispatch models",
		"dispatch plan",
		"dispatch redirect",
		"dispatch requests",
		"dispatch retry",
		"dispatch run",
		"dispatch runs",
		"dispatch settings",
		"dep add",
		"dep rm",
		"dep tree",
		"done",
		"export",
		"flag-update",
		"guide",
		"import",
		"init-agent-docs",
		"lint",
		"list",
		"mcp",
		"move",
		"next",
		"prime",
		"project",
		"project archive",
		"project create",
		"project list",
		"project show",
		"project update",
		"project delete", "project merge", "project removals", "project rename", "project reset", // project_lifecycle_test.go
		"ready",
		"ref",
		"ref add",
		"ref rm",
		"release", // release_test.go
		"reopen",
		"resolve",
		"rollup",
		"schema",
		"search",
		"serve",
		"setup", "setup all", "setup antigravity", "setup claude", "setup codex", // setup_test.go
		"show",
		"split",
		"stale",
		"stale-rule", "stale-rule add", "stale-rule list", "stale-rule rm", // stale_rule_test.go
		"start",
		"status",
		"note", "note add", "note archive", "note edit", "note list", "note show", // notes_test.go
		"feedback", "feedback add", "feedback list", "feedback promote", "feedback set-status", "feedback show", // feedback_test.go
		"token", // token and user commands: accounts_test.go
		"token create",
		"token list",
		"token revoke",
		"tree",
		"unblock",
		"update",
		"user",
		"user add",
		"user list",
		"user me",
		"user show",
		"user update",
		"user-queue",
		"why-blocked",
	}

	coveredAliases := []string{
		"proj",
		"project ls",
		"ls",
		"rm",
		"mark-stale",
		"needs-update",
		"inbox",
		"agent-guide",
	}

	app := NewApp(io.Discard, io.Discard, nil)
	root := app.NewRootCmd()

	var discovered []string
	var discoveredAliases []string
	var walk func(c *cobra.Command, prefix string)
	walk = func(c *cobra.Command, prefix string) {
		for _, sub := range c.Commands() {
			if sub.Hidden {
				continue
			}
			full := sub.Name()
			if prefix != "" {
				full = prefix + " " + sub.Name()
			}
			discovered = append(discovered, full)
			for _, al := range sub.Aliases {
				if prefix != "" {
					discoveredAliases = append(discoveredAliases, prefix+" "+al)
				} else {
					discoveredAliases = append(discoveredAliases, al)
				}
			}
			if sub.HasSubCommands() {
				walk(sub, full)
			}
		}
	}
	walk(root, "")

	slices.Sort(discovered)
	slices.Sort(coveredCommands)
	if !slices.Equal(discovered, coveredCommands) {
		t.Fatalf("command coverage mismatch:\ndiscovered: %v\ncovered:    %v", discovered, coveredCommands)
	}

	slices.Sort(discoveredAliases)
	slices.Sort(coveredAliases)
	if !slices.Equal(discoveredAliases, coveredAliases) {
		t.Fatalf("alias coverage mismatch:\ndiscovered: %v\ncovered:    %v", discoveredAliases, coveredAliases)
	}

	// Verify `ptm schema` reports every discovered command.
	env := newCLITestEnv(t)
	sEnv := env.mustJSON("schema")
	var schema struct {
		Commands []struct {
			Use string `json:"use"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(sEnv.Data, &schema); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}
	var schemaNames []string
	for _, sc := range schema.Commands {
		fields := strings.Fields(sc.Use)
		if len(fields) >= 2 && (fields[0] == "project" || fields[0] == "dep" || fields[0] == "ref" || fields[0] == "user" || fields[0] == "token" || fields[0] == "note" || fields[0] == "setup" || fields[0] == "feedback" || fields[0] == "stale-rule" || fields[0] == "dispatch") {
			schemaNames = append(schemaNames, fields[0]+" "+fields[1])
		} else if len(fields) >= 1 {
			schemaNames = append(schemaNames, fields[0])
		}
	}
	slices.Sort(schemaNames)
	if !slices.Equal(schemaNames, discovered) {
		t.Fatalf("schema commands mismatch:\nschema:     %v\ndiscovered: %v", schemaNames, discovered)
	}
}
