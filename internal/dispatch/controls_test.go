package dispatch_test

import (
	"strings"
	"testing"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

func TestPreviewRoutesWithoutStartingAnything(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Preview me", model.DifficultyMedium)
	p, err := e.o.Preview(e.ctx, "DSP", tk.Key, dispatch.Target{}, false)
	if err != nil || p.Deferred || p.Band != 4 || len(p.Candidates) == 0 {
		t.Fatalf("plan = %+v, %v", p, err)
	}
	p, err = e.o.Preview(e.ctx, "DSP", tk.Key, dispatch.Target{Provider: "antigravity", Model: "gemini-4-hydrogen", Effort: "high"}, false)
	if err != nil || p.Deferred || p.Band != 4 || p.Candidates[0].Profile.Provider != "antigravity" || len(p.Candidates) != 1 {
		t.Fatalf("pinned plan = %+v, %v", p, err)
	}
	if p, err = e.o.Preview(e.ctx, "DSP", tk.Key, dispatch.Target{Band: 2}, false); err != nil || p.Band != 2 {
		t.Fatalf("band 2 plan = %+v, %v", p, err)
	}
	if p, err = e.o.Preview(e.ctx, "DSP", tk.Key, dispatch.Target{Band: 2, Provider: "claude", Model: "claude-opus-5-5"}, false); err != nil || !p.Deferred || p.DeferCode != dispatch.DeferNoMatch {
		t.Fatalf("opus is not in band 2: %+v, %v", p, err)
	}
	if _, err := e.o.Preview(e.ctx, "DSP", tk.Key, dispatch.Target{Provider: "nope", Model: "nope"}, false); err == nil {
		t.Fatal("unknown model previewed")
	}
	if len(e.link.cmds) != 0 || len(e.runs(tk.Key)) != 0 {
		t.Fatalf("preview ran commands %v or made runs", e.link.kinds())
	}
}

func TestDispatchWithTarget(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Pinned", model.DifficultyMedium)
	r, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key, Target: dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "high"}})
	if err != nil || r.Band != 2 || r.Model != "claude-haiku-5-5" || r.Effort != "high" || r.State != model.RunRunning {
		t.Fatalf("pinned run = %+v, %v", r, err)
	}
}

func TestCancelStopsTheWorkerKeepsItsWorkAndFreesTheTask(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Cancel me", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	got, err := e.o.Cancel(e.ctx, r.ID, "wrong approach")
	if err != nil || got.State != model.RunCancelled || !strings.Contains(got.StatusNote, "wrong approach") {
		t.Fatalf("cancelled = %+v, %v", got, err)
	}
	if len(e.link.cancelled) != 1 || e.link.cancelled[0] != r.ThreadID || e.link.cancelWhy[0] != model.StopUser {
		t.Fatalf("runner.cancel = %v %v", e.link.cancelled, e.link.cancelWhy)
	}
	if k := strings.Join(e.link.kinds(), ","); !strings.HasSuffix(k, "runner.cancel,git.status,git.commit") {
		t.Fatalf("commands %s", k)
	}
	if st := e.taskState(tk.Key); st.Status != model.StatusTodo || st.ClaimedBy != "" {
		t.Fatalf("task after cancel: %s %s", st.Status, st.ClaimedBy)
	}
	if as, _ := e.st.ListAgents(e.ctx, "DSP"); len(as) != 0 {
		t.Fatalf("the run's agent should have left: %+v", as)
	}
	if _, err := e.o.Cancel(e.ctx, r.ID, ""); err == nil {
		t.Fatal("cancelled twice")
	}
	// A cancelled run's late report changes nothing.
	if after := e.finished(got, model.WorkerReport{Summary: "done anyway"}); after.State != model.RunCancelled {
		t.Fatalf("late report revived the run: %+v", after)
	}
}

func TestCancelAwaitingApprovalWithdrawsTheApproval(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(3)})
	tk := e.task("Costly", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	got, err := e.o.Cancel(e.ctx, r.ID, "")
	if err != nil || got.State != model.RunCancelled {
		t.Fatalf("cancelled = %+v, %v", got, err)
	}
	if ap := e.taskState(r.ApprovalTaskKey); ap.Status != model.StatusCancelled {
		t.Fatalf("approval decision is %s", ap.Status)
	}
	if len(e.link.cmds) != 0 {
		t.Fatalf("commands for an unlaunched run: %v", e.link.kinds())
	}
}

// A decision the user's own control withdrew no longer holds the task up (PTM-945).
func TestAWithdrawnDecisionStopsBlockingTheTask(t *testing.T) {
	parked := func(e *env) (model.Task, model.DispatchRun) {
		e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(3)})
		tk := e.task("Costly", model.DifficultyMedium)
		r := e.dispatch(tk.Key)
		if r.State != model.RunAwaitingApproval {
			t.Fatalf("parked: %+v", r)
		}
		e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(6)})
		return tk, r
	}
	t.Run("redirect a parked run", func(t *testing.T) {
		e := newEnv(t)
		tk, r := parked(e)
		next, err := e.o.Redirect(e.ctx, r.ID, dispatch.Target{Band: 5}, "")
		if err != nil || next.State != model.RunRunning || next.Band != 5 || e.taskState(tk.Key).ClaimedBy != next.AgentName {
			t.Fatalf("redirected: %+v %v", next, err)
		}
	})
	t.Run("dispatch after cancelling a parked run", func(t *testing.T) {
		e := newEnv(t)
		tk, r := parked(e)
		e.cancel(r)
		if next := e.dispatch(tk.Key); next.State != model.RunRunning {
			t.Fatalf("dispatched again: %+v", next)
		}
	})
	t.Run("redirect a run the user was to review", func(t *testing.T) {
		e := newEnv(t)
		tk := e.unverifiedTask("Reword the README")
		w := e.reviewDefers(e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."}))
		e.reviewDecision(w)
		next, err := e.o.Redirect(e.ctx, w.ID, dispatch.Target{Band: 6}, "")
		if err != nil || next.State != model.RunRunning {
			t.Fatalf("redirected: %+v %v", next, err)
		}
	})
	t.Run("a decision the user rejected still blocks", func(t *testing.T) {
		e := newEnv(t)
		tk, r := parked(e)
		if _, _, err := e.st.CancelTask(e.ctx, "DSP", r.ApprovalTaskKey, "no", false, model.OwnerUser, "me"); err != nil {
			t.Fatal(err)
		}
		e.tick()
		if got := e.run(r.ID); got.State != model.RunCancelled {
			t.Fatalf("rejected run: %+v", got)
		}
		if _, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key}); err == nil {
			t.Fatal("dispatched a task whose approval the user rejected")
		}
	})
	t.Run("other cancelled decisions still block", func(t *testing.T) {
		e := newEnv(t)
		tk, r := parked(e)
		other, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Which colour?", Kind: model.KindDecision, OwnerRole: model.OwnerUser})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.st.AddDependency(e.ctx, "DSP", tk.Key, other.Key, model.OwnerAgent, "x"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.st.CancelTask(e.ctx, "DSP", other.Key, "no", false, model.OwnerUser, "me"); err != nil {
			t.Fatal(err)
		}
		e.cancel(r)
		if _, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key}); err == nil || !strings.Contains(err.Error(), other.Key) {
			t.Fatalf("dispatch: %v", err)
		}
	})
}

func TestRetryStartsAFinishedRunsTaskAgain(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Retry me", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	if _, err := e.o.Retry(e.ctx, r.ID, dispatch.Target{}); err == nil {
		t.Fatal("retried an active run")
	}
	if _, err := e.o.Cancel(e.ctx, r.ID, ""); err != nil {
		t.Fatal(err)
	}
	next, err := e.o.Retry(e.ctx, r.ID, dispatch.Target{Band: 5})
	if err != nil || next.ID == r.ID || next.State != model.RunRunning || next.Band != 5 || next.ParentBranch != r.ParentBranch {
		t.Fatalf("retry = %+v, %v", next, err)
	}
	if st := e.taskState(tk.Key); st.ClaimedBy != next.AgentName {
		t.Fatalf("task claimed by %q, want %q", st.ClaimedBy, next.AgentName)
	}
}

func TestRetryOfARunThatGaveUpAnswersItsQuestionAndKeepsItsModel(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Gave up", model.DifficultyMedium)
	r, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key, Target: dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "high"}})
	if err != nil {
		t.Fatal(err)
	}
	failed := e.finished(r, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "The spec is ambiguous about which file format to use"})
	asks := e.asks()
	if failed.State != model.RunFailed || len(asks) != 1 {
		t.Fatalf("run did not give up: %+v, asks %+v", failed, asks)
	}
	next, err := e.o.Retry(e.ctx, failed.ID, dispatch.Target{})
	if err != nil {
		t.Fatalf("retry refused: %v", err)
	}
	if next.ID == failed.ID || next.State != model.RunRunning || next.Provider != "claude" || next.Model != "claude-haiku-5-5" || next.Effort != "high" || next.Band != failed.Band {
		t.Fatalf("retry lost the run's pin: %+v", next)
	}
	if a := e.taskState(asks[0].Key); a.Status != model.StatusDone || !strings.Contains(a.Resolution, "Dispatch it again") {
		t.Fatalf("question after retry: %s %q", a.Status, a.Resolution)
	}
	if st := e.taskState(tk.Key); st.ClaimedBy != next.AgentName {
		t.Fatalf("task claimed by %q, want %q", st.ClaimedBy, next.AgentName)
	}
}

func TestRetryTargetOverridesTheRunsModel(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Override", model.DifficultyMedium)
	r, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key, Target: dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "high"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.Cancel(e.ctx, r.ID, ""); err != nil {
		t.Fatal(err)
	}
	next, err := e.o.Retry(e.ctx, r.ID, dispatch.Target{Provider: "antigravity", Model: "gemini-4-hydrogen", Effort: "high"})
	if err != nil || next.Provider != "antigravity" || next.Model != "gemini-4-hydrogen" {
		t.Fatalf("override = %+v, %v", next, err)
	}
}

func TestRedirectMovesTheWorkToAnotherModelInTheSameWorktree(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Redirect me", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	if _, err := e.o.Redirect(e.ctx, r.ID, dispatch.Target{}, ""); err == nil {
		t.Fatal("redirect without a target")
	}
	next, err := e.o.Redirect(e.ctx, r.ID, dispatch.Target{Provider: "antigravity", Model: "gemini-4-hydrogen", Effort: "high"}, "try gemini")
	if err != nil {
		t.Fatal(err)
	}
	if next.ID == r.ID || next.Move != model.MoveResume || next.ParentRunID == nil || *next.ParentRunID != r.ID ||
		next.Provider != "antigravity" || !e.continues(next, r) || next.State != model.RunRunning {
		t.Fatalf("redirected run = %+v (old %+v)", next, r)
	}
	if n := len(e.link.cancelWhy); n == 0 || e.link.cancelWhy[n-1] != model.StopRedirect {
		t.Fatalf("redirect stop reasons = %v", e.link.cancelWhy)
	}
	old, _ := e.st.GetDispatchRun(e.ctx, r.ID)
	if old.State != model.RunCancelled || !strings.Contains(old.StatusNote, "redirected") {
		t.Fatalf("old run = %+v", old)
	}
	if st := e.taskState(tk.Key); st.Status != model.StatusInProgress || st.ClaimedBy != next.AgentName {
		t.Fatalf("task claimed by %q, want %q", st.ClaimedBy, next.AgentName)
	}
	if !strings.Contains(e.link.launched[len(e.link.launched)-1].Prompt, "Continue earlier work") {
		t.Fatalf("the redirected worker was not told where the work stands: %q", e.link.launched[len(e.link.launched)-1].Prompt)
	}
}
