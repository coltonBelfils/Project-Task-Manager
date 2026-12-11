package dispatch_test

import (
	"strings"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// Scripts and OpenAI-compatible workers run inside ptm-link with no agent hooks: Tick asks
// ptm-link how they are doing (runner.inspect) and finishes them (PTM-405).

func (e *env) script(key string) model.DispatchRun {
	e.t.Helper()
	r, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: key, Script: []string{"make", "generate"}})
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) tick() {
	e.t.Helper()
	if err := e.o.Tick(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) run(id int64) model.DispatchRun {
	e.t.Helper()
	r, err := e.st.GetDispatchRun(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func TestTickCompletesAFinishedScript(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Regenerate", model.DifficultyTrivial)
	r := e.script(tk.Key)

	e.tick() // still running: nothing changes
	if got := e.run(r.ID); got.State != model.RunRunning {
		t.Fatalf("running script after tick: %+v", got)
	}

	e.link.inspect[r.ThreadID] = "succeeded"
	e.link.inspectOut[r.ThreadID] = "generated 3 files"
	e.tick()
	if got := e.run(r.ID); got.State != model.RunSucceeded {
		t.Fatalf("finished script: %+v", got)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusDone || !strings.Contains(got.Resolution, "generated 3 files") {
		t.Fatalf("task after script: %s %q", got.Status, got.Resolution)
	}
}

func TestTickFailsAScriptToTheUser(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Regenerate", model.DifficultyTrivial)
	r := e.script(tk.Key)
	e.link.inspect[r.ThreadID] = "failed"
	e.link.inspectOut[r.ThreadID] = "make: *** [generate] Error 2"
	e.tick()
	got := e.run(r.ID)
	if got.State != model.RunFailed || got.ErrorCode != "SCRIPT_FAILED" || !strings.Contains(got.StatusNote, "exit status 2") {
		t.Fatalf("failed script: %+v", got)
	}
	asks := e.asks()
	if len(asks) != 1 || !strings.Contains(asks[0].Description, "Error 2") {
		t.Fatalf("the user decides, with the output: %+v", asks)
	}
	if len(e.runs(tk.Key)) != 1 {
		t.Fatal("a failed script is not retried on a model")
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusTodo || got.ClaimedBy != "" {
		t.Fatalf("task after failed script: %+v", got)
	}
}

func TestTickVerifiesAFinishedAPIWorker(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia")
	tk := e.smallTask("Free work", model.DifficultyEasy)
	r := e.dispatch(tk.Key)
	if r.Adapter != "openai_compat" || r.State != model.RunRunning {
		t.Fatalf("free run: %+v", r)
	}
	e.link.inspect[r.ThreadID] = "succeeded"
	e.link.inspectOut[r.ThreadID] = "added the thing"
	e.tick()
	if got := e.run(r.ID); got.State != model.RunSucceeded {
		t.Fatalf("API worker after tick: %+v (%v)", got, e.link.kinds())
	}
	if k := strings.Join(e.link.kinds(), ","); !strings.Contains(k, "runner.inspect,git.status,git.commit,verify.run,git.merge") {
		t.Fatalf("it must be checkpointed, verified and merged: %s", k)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusDone {
		t.Fatalf("task: %s", got.Status)
	}
}

func TestTickFailsOverARateLimitedAPIWorker(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia", "zai")
	tk := e.smallTask("Free work", model.DifficultyEasy)
	r := e.dispatch(tk.Key)
	e.link.inspect[r.ThreadID] = "rate_limited"
	e.tick()
	next := e.latest(tk.Key)
	if next.ID == r.ID || next.Move != model.MoveFailover || next.Provider == r.Provider || next.State != model.RunRunning {
		t.Fatalf("failover: %+v from %+v", next, r)
	}
}

func TestTickEscalatesAnAPIWorkerThatStoppedWithoutFinishing(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia")
	tk := e.smallTask("Free work", model.DifficultyEasy)
	r := e.dispatch(tk.Key)
	e.link.inspect[r.ThreadID] = "failed"
	e.tick()
	if got := e.run(r.ID); got.State == model.RunRunning || !strings.Contains(got.Summary+got.StatusNote, "the model stopped") {
		t.Fatalf("stopped API worker: %+v", got)
	}
}

// A provider-side API error says nothing about the task (PTM-411): the run fails over to
// another provider in its band, cools the failed pool briefly, and spends no consult.
func TestTickFailsOverAnAPIWorkerStoppedByAProviderError(t *testing.T) {
	for _, msg := range []string{
		"bad_request (HTTP 400): Function call is missing a thought_signature in functionCall parts.",
		"server_error (HTTP 500): internal error",
	} {
		e := newEnv(t)
		e.freeMachine(true, "nvidia", "zai")
		tk := e.smallTask("Free work", model.DifficultyEasy)
		r := e.dispatch(tk.Key)
		e.link.inspect[r.ThreadID] = "failed"
		e.link.inspectErr[r.ThreadID] = msg
		e.tick()
		next := e.latest(tk.Key)
		if next.ID == r.ID || next.Move != model.MoveFailover || next.Role != model.RoleWorker ||
			next.Provider == r.Provider || next.Band != r.Band || next.State != model.RunRunning {
			t.Fatalf("%s: failover %+v from %+v", msg, next, r)
		}
		if old := e.run(r.ID); old.ErrorCode != dispatch.ErrCodeProviderError {
			t.Fatalf("%s: failed run %+v", msg, old)
		}
		runs, err := e.st.ListDispatchRuns(e.ctx, store.DispatchRunFilter{ProjectKey: "DSP", TaskKey: tk.Key})
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range runs {
			if x.Role == model.RoleConsult {
				t.Fatalf("%s: a provider error spent a consult: %+v", msg, x)
			}
		}
		h, ok := e.health()[model.QuotaPool(r.Provider, r.Model)]
		if !ok {
			t.Fatalf("%s: pool not cooled: %+v", msg, e.health())
		}
		if until, _ := time.Parse(time.RFC3339Nano, h.CooldownUntil); time.Until(until) > dispatch.ProviderErrorCooldown+time.Minute {
			t.Fatalf("%s: cooled until %s", msg, h.CooldownUntil)
		}
	}
}

func TestIsProviderAPIError(t *testing.T) {
	for msg, want := range map[string]bool{
		"bad_request (HTTP 400): bad":         true,
		"server_error (HTTP 502)":             true,
		"network_error: connection reset":     true,
		"exit status 2":                       false,
		"the model gave up":                   false,
		"rate_limit (HTTP 429)":               false,
		"bad_requests are fine":               false,
		"request_too_large (HTTP 413): Limit": false,
	} {
		if got := dispatch.IsProviderAPIError(msg); got != want {
			t.Errorf("IsProviderAPIError(%q) = %v, want %v", msg, got, want)
		}
	}
}

func TestReconnectCompletesAScriptThatFinishedWhileAway(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Regenerate", model.DifficultyTrivial)
	r := e.script(tk.Key)
	e.link.inspect[r.ThreadID] = "succeeded"
	if err := e.o.Reconnected(e.ctx, "mac"); err != nil {
		t.Fatal(err)
	}
	if got := e.run(r.ID); got.State != model.RunSucceeded || len(e.runs(tk.Key)) != 1 {
		t.Fatalf("a finished script is completed, not relaunched: %+v runs=%d", got, len(e.runs(tk.Key)))
	}
}

func TestTickLeavesHookedRunsToTheirHooks(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Agent work", model.DifficultyMedium)
	r := e.dispatch(tk.Key) // a T3 thread
	e.tick()
	for _, k := range e.link.kinds() {
		if k == model.LinkCmdRunnerInspect {
			t.Fatalf("T3 runs report through hooks; Tick must not inspect them (run %d)", r.ID)
		}
	}
}

// An API worker has no hooks: the usage runner.inspect reports (its running total) goes on
// the run's attempt and into model_usage, and inspecting the same run again never counts it
// twice (PTM-438).
func TestTickRecordsAnAPIWorkersUsageOnce(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia")
	tk := e.smallTask("Free work", model.DifficultyEasy)
	r := e.dispatch(tk.Key)
	if r.Adapter != "openai_compat" {
		t.Fatalf("free run: %+v", r)
	}
	usage := func(in, out, cached, reqs int64) *model.UsageDelta {
		return &model.UsageDelta{Provider: r.Provider, Model: r.Model, Effort: r.Effort,
			InputTokens: in, OutputTokens: out, CachedTokens: cached, Requests: reqs}
	}
	e.link.inspectUsage[r.ThreadID] = usage(1000, 50, 100, 2)
	e.tick()
	e.tick() // the same total again adds nothing
	e.link.inspectUsage[r.ThreadID] = usage(5489, 216, 300, 5)
	e.link.inspect[r.ThreadID] = "succeeded"
	e.tick()
	if got := e.run(r.ID); got.State != model.RunSucceeded {
		t.Fatalf("API worker after tick: %+v", got)
	}
	e.tick() // a finished run is no longer polled; nothing more is added

	atts, err := e.st.ListTaskAttempts(e.ctx, "DSP", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, a := range atts {
		if a.DispatchRunID == nil || *a.DispatchRunID != r.ID {
			continue
		}
		found = true
		if a.Provider != r.Provider || a.Model != r.Model || a.Band == nil || *a.Band != r.Band ||
			a.InputTokens != 5489 || a.OutputTokens != 216 || a.CachedTokens != 300 {
			t.Fatalf("attempt: %+v (run %+v)", a, r)
		}
	}
	if !found {
		t.Fatalf("no attempt for run %d: %+v", r.ID, atts)
	}
	rep, err := e.st.EfficiencyReport(e.ctx, "DSP", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Usage) != 1 {
		t.Fatalf("model_usage: %+v", rep.Usage)
	}
	if u := rep.Usage[0]; u.Provider != r.Provider || u.Model != r.Model ||
		u.InputTokens != 5489 || u.OutputTokens != 216 || u.CachedTokens != 300 || u.Requests != 5 {
		t.Fatalf("model_usage: %+v", u)
	}
}
