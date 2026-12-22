package dispatch_test

import (
	"strings"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

// Machines whose ptm-link is not connected (PTM-912, PTM-948).

// away makes the named machines offline since since, until the returned func brings them back.
func (e *env) away(since time.Time, machines ...string) (back func()) {
	gone := map[string]bool{}
	for _, m := range machines {
		gone[m] = true
	}
	e.o.Online = func(m string) (bool, time.Time) {
		if gone[m] {
			return false, since
		}
		return true, time.Time{}
	}
	return func() { clear(gone) }
}

func TestDispatchNeedsAMachineThatIsOnline(t *testing.T) {
	e := newEnv(t, "mac", "pi")
	tk := e.task("Away", model.DifficultyMedium)
	since := time.Date(2026, 12, 19, 8, 15, 0, 0, time.UTC)
	e.away(since, "mac", "pi")
	plan, err := e.o.Preview(e.ctx, "DSP", tk.Key, dispatch.Target{}, false)
	if err != nil || plan.DeferCode != dispatch.DeferOffline {
		t.Fatalf("preview: %+v %v", plan, err)
	}
	_, err = e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key})
	for _, want := range []string{"mac", "pi", "2026-12-19 08:15 UTC"} {
		if !strings.Contains(plan.DeferReason, want) || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q is missing in the plan's %q or the refusal %v", want, plan.DeferReason, err)
		}
	}
	if len(e.runs(tk.Key)) != 0 || len(e.userTasks()) != 0 {
		t.Fatalf("runs %+v, user tasks %+v", e.runs(tk.Key), e.userTasks())
	}
	// The connection counts, not what the store last heard of it.
	if err := e.st.SetMachineDisconnected(e.ctx, "pi", "2026-12-19T08:15:00Z"); err != nil {
		t.Fatal(err)
	}
	e.away(since, "mac")
	if r := e.dispatch(tk.Key); r.Machine != "pi" {
		t.Fatalf("it runs on %s, which is offline", r.Machine)
	}
}

// Without a connection to ask about (ptm serve), what the server stored about the machine counts.
func TestPreviewGoesByTheStoredDisconnect(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Away", model.DifficultyMedium)
	if err := e.st.SetMachineDisconnected(e.ctx, "mac", "2026-12-19T08:15:00Z"); err != nil {
		t.Fatal(err)
	}
	if plan, err := e.o.Preview(e.ctx, "DSP", tk.Key, dispatch.Target{}, false); err != nil || plan.DeferCode != dispatch.DeferOffline {
		t.Fatalf("offline: %+v %v", plan, err)
	}
	if err := e.st.SetMachineDisconnected(e.ctx, "mac", ""); err != nil {
		t.Fatal(err)
	}
	if plan, err := e.o.Preview(e.ctx, "DSP", tk.Key, dispatch.Target{}, false); err != nil || plan.Deferred {
		t.Fatalf("online: %+v %v", plan, err)
	}
}

// A rate-limited run whose machine is away waits for it: its work is only there.
func TestFailoverWaitsForItsMachine(t *testing.T) {
	e := newEnv(t, "mac", "pi")
	tk := e.task("Away", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	back := e.away(e.now, r.Machine)
	got, err := e.o.RateLimited(e.ctx, r.ID, "429 too many requests", "")
	if err != nil || got.State != model.RunPausedRateLimit || !strings.Contains(got.StatusNote, r.Machine) {
		t.Fatalf("run: %+v %v", got, err)
	}
	e.now = e.now.Add(time.Hour)
	e.tick()
	if got := e.run(r.ID); got.State != model.RunPausedRateLimit || len(e.userTasks()) != 0 {
		t.Fatalf("still away: %+v, user tasks %+v", got, e.userTasks())
	}
	back()
	e.tick()
	if runs := e.runs(tk.Key); len(runs) != 2 || runs[1].State != model.RunRunning || runs[1].Machine != r.Machine {
		t.Fatalf("back: %+v", runs)
	}
}

// openQuestions are the decisions that still wait on the user.
func (e *env) openQuestions() (out []model.Task) {
	for _, u := range e.userTasks() {
		if u.Status == model.StatusTodo {
			out = append(out, u)
		}
	}
	return out
}

func TestALongAbsenceAsksTheUserOnce(t *testing.T) {
	const day = 24 * time.Hour
	for _, state := range []string{model.RunQueued, model.RunRunning, model.RunVerifying, model.RunMerging, model.RunPausedRateLimit, model.RunEscalating, model.RunFailingOver} {
		// asked leaves a run in state on a machine that has been away for a bit over a day.
		asked := func(t *testing.T) (*env, model.DispatchRun, model.Task, func()) {
			e := newEnv(t)
			_, r := e.leftIn(state)
			since := e.now
			back := e.away(since, r.Machine)
			for _, after := range []time.Duration{time.Minute, 5 * time.Minute, time.Hour, day - time.Minute} {
				e.now = since.Add(after)
				e.tick()
			}
			if u := e.userTasks(); len(u) != 0 {
				t.Fatalf("asked too early: %+v", u)
			}
			for _, after := range []time.Duration{day + time.Minute, day + 2*time.Minute, 2 * day} {
				e.now = since.Add(after)
				e.tick()
			}
			u := e.userTasks()
			if len(u) != 1 || !strings.Contains(u[0].Title+u[0].Description, r.Machine) || !strings.Contains(u[0].Title+u[0].Description, r.TaskKey) {
				t.Fatalf("want one question about %s on %s: %+v", r.TaskKey, r.Machine, u)
			}
			before := e.run(r.ID)
			e.now = since.Add(3 * day)
			e.tick()
			if got := e.run(r.ID); got.UpdatedAt != before.UpdatedAt || got.State != before.State || len(e.runs(r.TaskKey)) != 1 {
				t.Fatalf("a run that waits for its machine was worked on: %+v, before %+v", got, before)
			}
			return e, before, u[0], back
		}
		t.Run(state+"/the machine comes back", func(t *testing.T) {
			e, r, _, back := asked(t)
			back()
			if err := e.o.Reconnected(e.ctx, r.Machine); err != nil {
				t.Fatal(err)
			}
			e.tick()
			if q := e.openQuestions(); len(q) != 0 {
				t.Fatalf("still asking: %+v", q)
			}
			// A new absence is a new question.
			if got := e.run(r.ID); model.RunStateTerminal(got.State) {
				return
			}
			since := e.now
			e.away(since, r.Machine)
			for _, after := range []time.Duration{5 * time.Minute, time.Hour, day + time.Minute, 2 * day} {
				e.now = since.Add(after)
				e.tick()
			}
			if q := e.openQuestions(); len(q) != 1 {
				t.Fatalf("after leaving again: %+v", q)
			}
		})
		t.Run(state+"/the run ends", func(t *testing.T) {
			e, r, _, _ := asked(t)
			if _, err := e.o.Cancel(e.ctx, r.ID, ""); err != nil {
				t.Fatal(err)
			}
			if q := e.openQuestions(); len(q) != 0 {
				t.Fatalf("still asking: %+v", q)
			}
		})
		t.Run(state+"/the user keeps waiting", func(t *testing.T) {
			e, r, q, _ := asked(t)
			if _, err := e.st.CompleteTask(e.ctx, "DSP", q.Key, "wait", true, false, true, model.OwnerUser, "user"); err != nil {
				t.Fatal(err)
			}
			e.now = e.now.Add(7 * day)
			e.tick()
			if got := e.run(r.ID); got.State != r.State || len(e.userTasks()) != 1 {
				t.Fatalf("run %+v, user tasks %+v", got, e.userTasks())
			}
		})
		t.Run(state+"/the user gives the run up", func(t *testing.T) {
			e, r, q, back := asked(t)
			if _, _, err := e.st.CancelTask(e.ctx, "DSP", q.Key, "", false, model.OwnerUser, "user"); err != nil {
				t.Fatal(err)
			}
			e.tick()
			if got := e.run(r.ID); got.State != model.RunCancelled || len(e.openQuestions()) != 0 {
				t.Fatalf("run %+v, open questions %+v", got, e.openQuestions())
			}
			back()
			e.dispatch(r.TaskKey) // nothing holds or blocks the task
		})
	}
}

// A server that starts after its machine has been away for days asks, and still takes the
// answer to the command the machine is working on.
func TestALongAbsenceKeepsTheCommandInFlight(t *testing.T) {
	e := newEnv(t)
	tk, r := e.leftIn(model.RunVerifying)
	cmd := e.sent(r, model.LinkCmdVerifyRun, "", "")
	back := e.away(e.now, r.Machine)
	e.now = e.now.Add(48 * time.Hour)
	e.tick()
	e.tick()
	if q := e.openQuestions(); len(q) != 1 {
		t.Fatalf("questions: %+v", q)
	}
	back()
	e.answer(cmd, model.CommandSucceeded, verifyPassed)
	if err := e.o.Reconnected(e.ctx, r.Machine); err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.tick()
	if n := e.count(model.LinkCmdVerifyRun); n != 0 {
		t.Errorf("verified again %d times", n)
	}
	if got := e.run(r.ID); got.State != model.RunSucceeded || len(e.openQuestions()) != 0 {
		t.Fatalf("run %+v, questions %+v", got, e.openQuestions())
	}
	if e.taskState(tk.Key).Status != model.StatusDone {
		t.Error("the task is not done")
	}
}
