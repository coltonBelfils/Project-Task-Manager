package dispatch_test

import (
	"testing"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

const tooLargeErr = "request_too_large (HTTP 413): Request too large for model"

// A consult whose packet overflows its model is retried on other models a few times, then the
// escalation goes on without advice (PTM-832).

// consultsTried checks that no consult model was tried twice and that they stopped at the cap,
// and returns how many there were.
func (e *env) consultsTried(key string) int {
	e.t.Helper()
	seen, n := map[string]bool{}, 0
	for _, r := range e.runs(key) {
		if r.Role != model.RoleConsult {
			continue
		}
		n++
		if id := r.Provider + "/" + r.Model; seen[id] {
			e.t.Errorf("consult model %s tried again", id)
		} else {
			seen[id] = true
		}
	}
	if n == 0 || n > dispatch.MaxConsultTries {
		e.t.Errorf("%d consults, want 1 to %d", n, dispatch.MaxConsultTries)
	}
	return n
}

func TestConsultTooLargeAtLaunchEndsInTheMove(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Hard", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	ps, err := e.o.Store.Profiles(e.ctx, "DSP")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.Band == model.DefaultConsultBand {
			e.link.launchErr[p.ModelSlug] = tooLargeErr
		}
	}
	launches := 0
	e.link.hook = func(c model.LinkCommand) {
		if c.Kind == model.LinkCmdRunnerLaunch {
			if launches++; launches == 15 { // the bug recursed without end
				t.Error("consults launch without end")
				clear(e.link.launchErr)
			}
		}
	}
	e.finished(r, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "the tests fail and I cannot see why"})
	e.consultsTried(tk.Key)
	if n := e.latest(tk.Key); n.Role != model.RoleWorker || n.State != model.RunRunning || n.Band <= r.Band {
		t.Fatalf("after the consults: %+v", n)
	}
}

func TestConsultFailingWhilePolledEndsInTheMove(t *testing.T) {
	for _, msg := range []string{tooLargeErr, "server_error (HTTP 500): oops"} {
		t.Run(msg, func(t *testing.T) {
			e := newEnv(t)
			e.freeMachine(false, "nvidia", "zai", "groq", "gemini")
			e.settings(model.DispatchSettingsPatch{ConsultBand: ptr(3)})
			tk := e.smallTask("Free work", model.DifficultyMedium)
			r := e.dispatchAt(tk.Key, 4)
			e.finished(r, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "the tests fail and I cannot see why"})
			if c := e.latest(tk.Key); c.Role != model.RoleConsult || c.Adapter != "openai_compat" {
				t.Fatalf("consult: %+v", c)
			}
			for i := 0; i < 10 && e.latest(tk.Key).Role == model.RoleConsult; i++ {
				c := e.latest(tk.Key)
				if c.Adapter != "openai_compat" { // no ticks for a T3 run: report its failure
					e.limited(c, msg, "")
					continue
				}
				e.link.inspect[c.ThreadID], e.link.inspectErr[c.ThreadID] = "failed", msg
				e.tick()
				want := dispatch.ErrCodeTooLarge
				if msg != tooLargeErr {
					want = dispatch.ErrCodeProviderError
				}
				if got := e.run(c.ID); got.State != model.RunFailed || got.ErrorCode != want {
					t.Fatalf("failed consult: %+v", got)
				}
			}
			e.consultsTried(tk.Key)
			if n := e.latest(tk.Key); n.Role != model.RoleWorker || n.State != model.RunRunning {
				t.Fatalf("after the consults: %+v", n)
			}
		})
	}
}

func TestNoConsultForAWorkerThatMovedOn(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Hard", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	e.finished(r, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "the tests fail and I cannot see why"})
	c := e.latest(tk.Key)
	if c.Role != model.RoleConsult {
		t.Fatalf("consult: %+v", c)
	}
	if _, err := e.st.UpdateDispatchRun(e.ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled)}); err != nil {
		t.Fatal(err)
	}
	e.limited(c, "limit", "")
	if n := e.latest(tk.Key); n.ID != c.ID || n.State != model.RunFailed {
		t.Fatalf("a run started for a cancelled worker: %+v", n)
	}
}
