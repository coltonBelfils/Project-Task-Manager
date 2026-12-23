package dispatch_test

import (
	"slices"
	"testing"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// An interactive agent that took over a dispatched task keeps it, and its place on the team,
// whatever happens to the task's runs (PTM-834).

func (e *env) team() []string {
	e.t.Helper()
	as, err := e.o.Store.Agents(e.ctx, "DSP")
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, a := range as {
		out = append(out, a.Name)
	}
	return out
}

// sageTakes has the interactive agent sage take the task from whoever holds it.
func (e *env) sageTakes(key, from string) {
	e.t.Helper()
	if from != "" {
		if _, err := e.st.ReleaseTask(store.WithAgent(store.AsOrchestrator(e.ctx), from), "DSP", key, "handed over", model.OwnerAgent, from); err != nil {
			e.t.Fatal(err)
		}
	}
	if _, err := e.st.JoinTeam(e.ctx, model.JoinRequest{Project: "DSP", Name: "sage", Machine: "laptop"}); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.st.StartTask(store.WithAgent(e.ctx, "sage"), "DSP", key, true, model.OwnerAgent, "sage"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) sageKeeps(key string, gone ...string) {
	e.t.Helper()
	if got := e.taskState(key); got.Status != model.StatusInProgress || got.ClaimedBy != "sage" {
		e.t.Errorf("task: %s held by %q, want sage", got.Status, got.ClaimedBy)
	}
	team := e.team()
	if !slices.Contains(team, "sage") {
		e.t.Errorf("sage was taken off the team: %v", team)
	}
	for _, g := range gone {
		if slices.Contains(team, g) {
			e.t.Errorf("%s is still on the team: %v", g, team)
		}
	}
}

func TestApprovalAfterAnotherAgentTookTheTask(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(3)})
	tk := e.task("Costly", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	if r.State != model.RunAwaitingApproval {
		t.Fatalf("run: %+v", r)
	}
	if _, err := e.st.CompleteTask(e.ctx, "DSP", r.ApprovalTaskKey, "ok", true, false, false, model.OwnerUser, "user"); err != nil {
		t.Fatal(err)
	}
	e.sageTakes(tk.Key, "")
	e.tick()
	if got := e.run(r.ID); got.State != model.RunFailed || len(e.link.launched) != 0 {
		t.Fatalf("approved run: %+v", got)
	}
	e.sageKeeps(tk.Key, r.AgentName)
}

func TestRunEventsLeaveAnotherAgentsClaim(t *testing.T) {
	for name, event := range map[string]func(*env, model.DispatchRun) error{
		"failover": func(e *env, r model.DispatchRun) error {
			_, err := e.o.RateLimited(e.ctx, r.ID, "limit", "")
			return err
		},
		"give up": func(e *env, r model.DispatchRun) error {
			_, err := e.o.WorkerFinished(e.ctx, r.ID, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "the task is unclear: which file?"})
			return err
		},
		"relaunch": func(e *env, r model.DispatchRun) error {
			e.link.inspect[r.ThreadID] = "missing"
			_ = e.o.Reconnected(e.ctx, r.Machine) // the relaunch cannot claim the task
			return nil
		},
		"cancel": func(e *env, r model.DispatchRun) error {
			_, err := e.o.Cancel(e.ctx, r.ID, "")
			return err
		},
		"redirect": func(e *env, r model.DispatchRun) error {
			if _, err := e.o.Redirect(e.ctx, r.ID, dispatch.Target{Band: 5}, ""); err == nil {
				e.t.Error("redirect launched a second worker beside sage")
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tk := e.task("Work", model.DifficultyMedium)
			r := e.dispatch(tk.Key)
			e.sageTakes(tk.Key, r.AgentName)
			if err := event(e, r); err != nil {
				t.Fatal(err)
			}
			e.sageKeeps(tk.Key, r.AgentName)
		})
	}
}
