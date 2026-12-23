package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func TestDispatchCommands(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Dispatch", "--key", "DSP", "--path", t.TempDir())
	addTask(t, env.store(), store.CreateTaskInput{ProjectKey: "DSP", Title: "Leaf", Difficulty: model.DifficultyMedium})
	addTask(t, env.store(), store.CreateTaskInput{ProjectKey: "DSP", Title: "Other"})

	// No machine has reported, so the plan explains why it cannot run.
	if out := env.mustRun("-p", "DSP", "dispatch", "plan", "DSP-1"); !strings.Contains(out, "cannot be dispatched now") {
		t.Fatalf("plan: %q", out)
	}
	var plan struct {
		Band     int  `json:"band"`
		Deferred bool `json:"deferred"`
	}
	if err := json.Unmarshal(env.mustJSON("-p", "DSP", "dispatch", "plan", "DSP-1", "--band", "3").Data, &plan); err != nil || plan.Band != 3 || !plan.Deferred {
		t.Fatalf("plan json: %+v %v", plan, err)
	}

	// Writes are the user's.
	code, e, _, _ := env.run("--json", "-p", "DSP", "dispatch", "run", "DSP-1")
	if code == model.ExitOK || e.Error == nil || e.Error.Code != model.ErrCodeForbidden {
		t.Fatalf("agent dispatch: code %d %+v", code, e.Error)
	}
	if out := env.mustRun("--actor", "user", "-p", "DSP", "dispatch", "run", "DSP-1", "--band", "3"); !strings.Contains(out, "Request 1: dispatch DSP-1 is pending") {
		t.Fatalf("run: %q", out)
	}
	var made struct {
		Requests []model.DispatchRequest `json:"requests"`
		Errors   []string                `json:"errors"`
	}
	if err := json.Unmarshal(env.mustJSON("--actor", "user", "-p", "DSP", "dispatch", "run", "DSP-1", "DSP-2",
		"--script", "make", "--script", "test").Data, &made); err != nil || len(made.Requests) != 1 || len(made.Errors) != 1 ||
		strings.Join(made.Requests[0].Payload.Script, " ") != "make test" {
		t.Fatalf("batch: %+v %v", made, err)
	}
	if out := env.mustRun("-p", "DSP", "dispatch", "requests", "--open"); !strings.Contains(out, "DSP-1") || !strings.Contains(out, "pending") {
		t.Fatalf("requests: %q", out)
	}
	if out := env.mustRun("-p", "DSP", "dispatch", "runs"); !strings.Contains(out, "No dispatch runs") {
		t.Fatalf("runs: %q", out)
	}

	// A run (the MCP server makes these) can be controlled.
	conn, err := db.Open(env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewLocal(conn)
	run, err := st.CreateDispatchRun(t.Context(), model.NewDispatchRun{ProjectKey: "DSP", TaskKey: "DSP-1", Provider: "claude", Model: "claude-haiku-5-5", Effort: "low", Machine: "mac"})
	if err != nil {
		t.Fatal(err)
	}
	reqs, _ := st.ListDispatchRequests(t.Context(), store.DispatchRequestFilter{OpenOnly: true})
	for _, q := range reqs {
		if q.TaskKey == "DSP-1" {
			_, _ = st.CompleteDispatchRequest(t.Context(), q.ID, &run.ID, "")
		}
	}
	_ = conn.Close()
	if out := env.mustRun("-p", "DSP", "dispatch", "runs", "--active"); !strings.Contains(out, "claude/claude-haiku-5-5@low") {
		t.Fatalf("runs: %q", out)
	}
	id := fmt.Sprint(run.ID)
	if out := env.mustRun("--actor", "user", "dispatch", "redirect", id, "--band", "5", "--reason", "too hard"); !strings.Contains(out, "redirect run "+id) {
		t.Fatalf("redirect: %q", out)
	}
	env.expectError(model.ExitConflict, model.ErrCodeConflict, "--json", "--actor", "user", "dispatch", "cancel", id)
	env.expectError(model.ExitConflict, model.ErrCodeConflict, "--json", "--actor", "user", "dispatch", "retry", id)
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "--actor", "user", "dispatch", "cancel", "x")

	// Settings: read by anyone, changed by the user.
	if out := env.mustRun("-p", "DSP", "dispatch", "settings"); !strings.Contains(out, "mode manual") {
		t.Fatalf("settings: %q", out)
	}
	code, e, _, _ = env.run("--json", "-p", "DSP", "dispatch", "settings", "--paused=true")
	if code == model.ExitOK || e.Error == nil || e.Error.Code != model.ErrCodeForbidden {
		t.Fatalf("agent settings: code %d %+v", code, e.Error)
	}
	var ds model.DispatchSettings
	if err := json.Unmarshal(env.mustJSON("--actor", "user", "-p", "DSP", "dispatch", "settings", "--paused=true", "--allow-training-free-tiers=false").Data, &ds); err != nil ||
		!ds.DispatchPaused || ds.AllowTrainingFreeTiers {
		t.Fatalf("settings json: %+v %v", ds, err)
	}

	if out := env.mustRun("dispatch", "machines"); !strings.Contains(out, "No ptm-link machine") {
		t.Fatalf("machines: %q", out)
	}
	if out := env.mustRun("dispatch", "models", "--band", "2"); !strings.Contains(out, "claude/claude-haiku-5-5") || strings.Contains(out, "opus") {
		t.Fatalf("models: %q", out)
	}
}

// PTM-851: scripts can tell from the exit code that nothing was dispatched.
func TestDispatchRunFailsWhenNoTaskCould(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Dispatch", "--key", "DSP", "--path", t.TempDir())
	addTask(t, env.store(), store.CreateTaskInput{ProjectKey: "DSP", Title: "Leaf"})
	code, _, _, stderr := env.run("--actor", "user", "-p", "DSP", "dispatch", "run", "DSP-8", "DSP-9")
	if code == model.ExitOK || !strings.Contains(stderr, "Not dispatched: DSP-8") || !strings.Contains(stderr, "Not dispatched: DSP-9") {
		t.Fatalf("code %d, stderr %q", code, stderr)
	}
	code, e, _, _ := env.run("--json", "--actor", "user", "-p", "DSP", "dispatch", "run", "DSP-8", "DSP-9")
	if code == model.ExitOK || e.OK || e.Error == nil || e.Error.Code != model.ErrCodeNotFound {
		t.Fatalf("json: code %d %+v", code, e)
	}
	if code, _, _, stderr := env.run("--actor", "user", "-p", "DSP", "dispatch", "run", "DSP-1", "DSP-9"); code != model.ExitOK || !strings.Contains(stderr, "Not dispatched: DSP-9") {
		t.Fatalf("one of two: code %d, stderr %q", code, stderr)
	}
}
