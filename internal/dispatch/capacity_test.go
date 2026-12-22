package dispatch_test

import (
	"encoding/json"
	"strings"
	"testing"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// oneSlot limits the env's machine to one run at a time and offers it to project OTH too.
func (e *env) oneSlot() {
	e.t.Helper()
	ms, err := e.st.ListMachineCapabilities(e.ctx)
	if err != nil || len(ms) != 1 {
		e.t.Fatalf("machines: %+v %v", ms, err)
	}
	ms[0].MaxConcurrency = 1
	ms[0].Repos = json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"},{"root_path":"/oth","project_key":"OTH","default_branch":"main"}]`)
	if _, err := e.st.UpsertMachineCapabilities(e.ctx, ms[0]); err != nil {
		e.t.Fatal(err)
	}
}

// A run that follows another on its machine takes over that run's slot (PTM-831).
func TestFollowUpRunsFitOnAFullMachine(t *testing.T) {
	follow := func(t *testing.T, e *env, key string, old model.DispatchRun) model.DispatchRun {
		t.Helper()
		next := e.latest(key)
		if next.ID == old.ID || next.State != model.RunRunning || next.Machine != old.Machine || len(e.asks()) != 0 {
			t.Fatalf("follow-up of %+v: %+v asks=%d", old, next, len(e.asks()))
		}
		return next
	}
	t.Run("failover", func(t *testing.T) {
		e := newEnv(t)
		e.oneSlot()
		tk := e.task("Work", model.DifficultyMedium)
		r := e.dispatch(tk.Key)
		if _, err := e.o.RateLimited(e.ctx, r.ID, "limit", ""); err != nil {
			t.Fatal(err)
		}
		if n := follow(t, e, tk.Key, r); n.Move != model.MoveFailover {
			t.Fatalf("move %q", n.Move)
		}
	})
	t.Run("consult and move", func(t *testing.T) {
		e := newEnv(t)
		e.oneSlot()
		tk := e.task("Work", model.DifficultyMedium)
		r := e.dispatch(tk.Key)
		e.finished(r, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "the tests fail and I cannot see why"})
		c := follow(t, e, tk.Key, r)
		if c.Role != model.RoleConsult {
			t.Fatalf("consult: %+v", c)
		}
		e.finished(c, model.WorkerReport{Summary: "Use a mutex in a.go."})
		if n := follow(t, e, tk.Key, c); n.Role != model.RoleWorker {
			t.Fatalf("after the consult: %+v", n)
		}
	})
	t.Run("reviewer", func(t *testing.T) {
		e := newEnv(t)
		e.oneSlot()
		tk := e.unverifiedTask("Reword the README")
		w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
		if w.Phase != model.PhaseReviewing || e.reviewerOf(w).State != model.RunRunning {
			t.Fatalf("worker: %+v", w)
		}
	})
	t.Run("relaunch", func(t *testing.T) {
		e := newEnv(t)
		e.oneSlot()
		tk := e.task("Work", model.DifficultyMedium)
		r := e.dispatch(tk.Key)
		e.link.inspect[r.ThreadID] = "missing"
		if err := e.o.Reconnected(e.ctx, r.Machine); err != nil {
			t.Fatal(err)
		}
		if n := follow(t, e, tk.Key, r); n.Move != model.MoveResume {
			t.Fatalf("move %q", n.Move)
		}
	})
	t.Run("redirect", func(t *testing.T) {
		e := newEnv(t)
		e.oneSlot()
		tk := e.task("Work", model.DifficultyMedium)
		r := e.dispatch(tk.Key)
		if _, err := e.o.Redirect(e.ctx, r.ID, dispatch.Target{Band: 5}, ""); err != nil {
			t.Fatal(err)
		}
		follow(t, e, tk.Key, r)
	})
}

// A machine's runs count whichever project they belong to, and only while they use it.
func TestMachineLoadCountsExecutingRunsOfEveryProject(t *testing.T) {
	e := newEnv(t)
	e.oneSlot()
	if _, err := e.st.CreateProject(e.ctx, store.CreateProjectInput{Key: "OTH", Name: "Other", RootPath: "/oth"}); err != nil {
		t.Fatal(err)
	}
	other, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "OTH", Title: "Elsewhere", Difficulty: model.DifficultyMedium,
		AcceptanceCriteria: "go test ./... passes for the thing", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{"a.go"}})
	if err != nil {
		t.Fatal(err)
	}
	r := e.dispatch(e.task("Work", model.DifficultyMedium).Key)
	preview := func() dispatch.Plan {
		t.Helper()
		p, err := e.o.Preview(e.ctx, "OTH", other.Key, dispatch.Target{}, false)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := preview(); !p.Deferred || p.DeferCode != dispatch.DeferNoMachine || !strings.Contains(strings.Join(p.Reasons, "|"), "full (1/1") {
		t.Fatalf("another project's run is not counted: %+v", p)
	}

	set := func(from, to string, phase model.RunPhase) {
		t.Helper()
		if _, err := e.st.UpdateDispatchRun(e.ctx, r.ID, model.DispatchRunPatch{State: &to, Phase: &phase, ExpectState: from}); err != nil {
			t.Fatal(err)
		}
	}
	state := r.State
	for _, tc := range []struct {
		state string
		phase model.RunPhase
		busy  bool
	}{
		{model.RunVerifying, "", true},
		{model.RunVerifying, model.PhaseReviewing, false},
		{model.RunVerifying, model.PhaseAwaitingReview, false},
		{model.RunMerging, "", true},
		{model.RunMerging, model.PhaseMergeQueued, false},
		{model.RunResolvingConflict, "", true},
		{model.RunOrphaned, "", true},
		{model.RunPausedRateLimit, "", false},
		{model.RunEscalating, "", false},
		{model.RunFailingOver, "", false},
		{model.RunAwaitingApproval, "", false},
		{model.RunQueued, "", true},
		{model.RunCancelling, "", true},
	} {
		set(state, tc.state, tc.phase)
		state = tc.state
		// The same file in another project is no overlap, so a free machine means a plan.
		if p := preview(); p.Deferred != tc.busy {
			t.Errorf("%s %s: busy=%v, want %v (%s %v)", tc.state, tc.phase, p.Deferred, tc.busy, p.DeferCode, p.Reasons)
		}
	}
}
