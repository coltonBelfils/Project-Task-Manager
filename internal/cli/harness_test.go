package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"

	"ptm/internal/db"
	"ptm/internal/feedback"
	"ptm/internal/model"
	"ptm/internal/store"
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

// store opens the test database directly, to set up what no command does.
func (e *cliTestEnv) store() *store.Store { e.t.Helper(); return openStore(e.t, e.dbPath) }

func openStore(t *testing.T, path string) *store.Store {
	t.Helper()
	conn, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return store.NewLocal(conn)
}

func addTask(t *testing.T, s *store.Store, in store.CreateTaskInput) model.Task {
	t.Helper()
	tk, err := s.CreateTask(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// addFeedback stores feedback as ptm_feedback would.
func (e *cliTestEnv) addFeedback(in feedback.Input) {
	e.t.Helper()
	fb, err := feedback.Open(filepath.Join(filepath.Dir(e.dbPath), "ptm-feedback.db"))
	if err != nil {
		e.t.Fatal(err)
	}
	defer fb.Close()
	in.UserID, in.UserHandle, in.AuthorRole = e.store().UserID(), "local", "agent"
	if _, _, err := fb.Add(e.t.Context(), in); err != nil {
		e.t.Fatal(err)
	}
}
