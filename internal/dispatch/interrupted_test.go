package dispatch_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

// Runs the server left in verifying or merging when it stopped in the middle of a step (PTM-911).

// leftIn dispatches a task and puts its run in state, as a server that stopped there leaves it.
func (e *env) leftIn(state string) (model.Task, model.DispatchRun) {
	e.t.Helper()
	tk := e.task("Interrupted", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	e.enter(r.ID, state)
	e.link.mu.Lock()
	e.link.cmds = nil // only what recovery sends counts
	e.link.mu.Unlock()
	return tk, e.run(r.ID)
}

func (e *env) enter(id int64, state string) {
	e.t.Helper()
	if _, err := e.st.UpdateDispatchRun(e.ctx, id, model.DispatchRunPatch{State: &state}); err != nil {
		e.t.Fatal(err)
	}
}

// sent records a link command the stopped server had sent for r; status "" leaves it unanswered.
func (e *env) sent(r model.DispatchRun, kind, status, result string) string {
	e.t.Helper()
	c, err := e.st.EnqueueLinkCommand(e.ctx, model.LinkCommand{Machine: r.Machine, Kind: kind, RunID: r.ID, TimeoutSec: 300})
	if err != nil {
		e.t.Fatal(err)
	}
	if status != "" {
		e.answer(c.ID, status, result)
	}
	return c.ID
}

func (e *env) answer(id, status, result string) {
	e.t.Helper()
	if _, err := e.st.CompleteLinkCommand(e.ctx, id, status, json.RawMessage(result), "", 5); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) count(kind string) (n int) {
	for _, k := range e.link.kinds() {
		if k == kind {
			n++
		}
	}
	return n
}

func (e *env) landedOnce(tk model.Task, r model.DispatchRun) {
	e.t.Helper()
	if got := e.run(r.ID); got.State != model.RunSucceeded {
		e.t.Fatalf("run: %s %s %q", got.State, got.ErrorCode, got.StatusNote)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusDone {
		e.t.Fatalf("task: %s", got.Status)
	}
	if u := e.userTasks(); len(u) != 0 {
		e.t.Fatalf("the user was asked: %+v", u)
	}
}

const (
	verifyPassed = `{"status":"passed","passed":true}`
	verifyFails  = `{"status":"failed","passed":false,"commands":[{"cmd":"go test ./...","status":"failed","exit_code":1,"excerpt":"--- FAIL: TestThing"}]}`
	mergeLanded  = `{"status":"merged","short_sha":"beef","pushed":true}`
)

func TestInterruptedVerifyIsRepeated(t *testing.T) {
	for name, status := range map[string]string{"never sent": "", "cancelled": model.CommandCancelled} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tk, r := e.leftIn(model.RunVerifying)
			if status != "" {
				e.sent(r, model.LinkCmdVerifyRun, status, "")
			}
			e.tick()
			e.landedOnce(tk, r)
			if e.count(model.LinkCmdVerifyRun) != 1 || e.count(model.LinkCmdGitMerge) != 1 {
				t.Fatalf("commands: %v", e.link.kinds())
			}
		})
	}
}

func TestInterruptedVerifyUsesItsStoredResult(t *testing.T) {
	e := newEnv(t)
	tk, r := e.leftIn(model.RunVerifying)
	id := e.sent(r, model.LinkCmdVerifyRun, "", "")
	e.tick()
	e.tick()
	if got := e.run(r.ID); got.State != model.RunVerifying || len(e.link.kinds()) != 0 {
		t.Fatalf("did not wait for the running verify: %+v %v", got, e.link.kinds())
	}
	e.answer(id, model.CommandSucceeded, verifyPassed)
	e.tick()
	e.landedOnce(tk, r)
	if e.count(model.LinkCmdVerifyRun) != 0 {
		t.Fatalf("verified again: %v", e.link.kinds())
	}
}

func TestInterruptedVerifyFailureGoesBackToTheWorker(t *testing.T) {
	e := newEnv(t)
	_, r := e.leftIn(model.RunVerifying)
	e.sent(r, model.LinkCmdVerifyRun, model.CommandSucceeded, verifyFails)
	e.tick()
	if got := e.run(r.ID); got.State != model.RunRunning || got.VerifyAttempts != 1 || len(e.link.delivered) != 1 {
		t.Fatalf("run: %+v delivered %v", got, e.link.delivered)
	}
}

// The failure had reached the worker when the server stopped: the worker is on it.
func TestInterruptedAfterDeliveringToTheWorker(t *testing.T) {
	for state, want := range map[string]string{model.RunVerifying: model.RunRunning, model.RunMerging: model.RunResolvingConflict} {
		t.Run(state, func(t *testing.T) {
			e := newEnv(t)
			_, r := e.leftIn(state)
			e.sent(r, model.LinkCmdRunnerDeliver, model.CommandSucceeded, `{"delivered":true}`)
			e.tick()
			if got := e.run(r.ID); got.State != want || len(e.link.kinds()) != 0 {
				t.Fatalf("run: %+v commands %v", got, e.link.kinds())
			}
		})
	}
}

// A delivery from before the run's last turn says nothing about the step that was interrupted.
func TestInterruptedAfterAnOlderDelivery(t *testing.T) {
	e := newEnv(t)
	tk, r := e.leftIn(model.RunRunning)
	e.sent(r, model.LinkCmdVerifyRun, model.CommandSucceeded, verifyFails)
	e.sent(r, model.LinkCmdRunnerDeliver, model.CommandSucceeded, `{"delivered":true}`)
	time.Sleep(2 * time.Millisecond)
	e.enter(r.ID, model.RunVerifying)
	e.tick()
	e.landedOnce(tk, r)
	if e.count(model.LinkCmdVerifyRun) != 1 {
		t.Fatalf("commands: %v", e.link.kinds())
	}
}

func TestLandedMergeIsNotRepeated(t *testing.T) {
	e := newEnv(t)
	tk, r := e.leftIn(model.RunMerging)
	id := e.sent(r, model.LinkCmdGitMerge, "", "")
	e.tick()
	if got := e.run(r.ID); got.State != model.RunMerging || len(e.link.kinds()) != 0 {
		t.Fatalf("did not wait for the running merge: %+v %v", got, e.link.kinds())
	}
	e.answer(id, model.CommandSucceeded, mergeLanded)
	e.tick()
	e.landedOnce(tk, r)
	if e.count(model.LinkCmdGitMerge) != 0 {
		t.Fatalf("merged again: %v", e.link.kinds())
	}
	if res := e.taskState(tk.Key).Resolution; !strings.Contains(res, "merged beef into main") {
		t.Fatalf("resolution %q", res)
	}
}

// The task was completed, and the server stopped before it marked the run.
func TestInterruptedAfterCompletingTheTask(t *testing.T) {
	e := newEnv(t)
	tk, r := e.leftIn(model.RunMerging)
	e.sent(r, model.LinkCmdGitMerge, model.CommandSucceeded, mergeLanded)
	if err := e.o.Store.Complete(e.ctx, "DSP", tk.Key, r.AgentName, "done"); err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.landedOnce(tk, r)
}

func TestLostMergeIsRepeated(t *testing.T) {
	for name, status := range map[string]string{"never sent": "", "cancelled": model.CommandCancelled, "failed": model.CommandFailed} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tk, r := e.leftIn(model.RunMerging)
			if status != "" {
				e.sent(r, model.LinkCmdGitMerge, status, "")
			}
			e.tick()
			e.landedOnce(tk, r)
			if e.count(model.LinkCmdGitMerge) != 1 {
				t.Fatalf("commands: %v", e.link.kinds())
			}
		})
	}
}

// The lost merge had stopped on conflicts: git refuses a second merge, so it is resumed.
func TestLostConflictedMergeIsResumed(t *testing.T) {
	e := newEnv(t)
	_, r := e.leftIn(model.RunMerging)
	e.link.merge = []string{"in_progress", "conflict"}
	e.tick()
	if got := e.run(r.ID); got.State != model.RunResolvingConflict || len(e.link.delivered) != 1 {
		t.Fatalf("run: %+v delivered %v", got, e.link.delivered)
	}
	if k := e.link.kinds(); !slices.Contains(k, model.LinkCmdGitResume) {
		t.Fatalf("commands: %v", k)
	}
}

// A repeated merge tells ptm-link what must have landed, so work already in the parent branch
// is recognized even after its worktree was removed.
func TestMergeNamesTheWorkItLands(t *testing.T) {
	e := newEnv(t)
	_, r := e.leftIn(model.RunMerging)
	e.sent(r, model.LinkCmdGitStatus, model.CommandSucceeded, `{"head_commit":"1111111111111111111111111111111111111111"}`)
	e.sent(r, model.LinkCmdGitCommit, model.CommandSucceeded, `{"commit_sha":"2222222222222222222222222222222222222222"}`)
	e.tick()
	for _, c := range e.link.cmds {
		if c.Kind == model.LinkCmdGitMerge {
			var p map[string]any
			_ = json.Unmarshal(c.Payload, &p)
			if p["head"] != "2222222222222222222222222222222222222222" || p["repo_dir"] != "/repo" {
				t.Fatalf("payload: %s", c.Payload)
			}
			return
		}
	}
	t.Fatalf("no merge: %v", e.link.kinds())
}

func TestInterruptedStepWaitsForItsMachine(t *testing.T) {
	e := newEnv(t)
	tk, r := e.leftIn(model.RunMerging)
	online := false
	e.o.Online = func(string) (bool, time.Time) { return online, e.now }
	e.now = e.now.Add(24 * time.Hour)
	e.tick()
	e.tick()
	if got := e.run(r.ID); got.State != model.RunMerging || !strings.Contains(got.StatusNote, r.Machine) {
		t.Fatalf("offline: %+v", got)
	}
	online = true
	e.tick()
	e.landedOnce(tk, r)
}

// After a restart the machine is away for a moment, and reports the result as it comes back.
func TestInterruptedStepUsesTheResultReportedOnReconnect(t *testing.T) {
	e := newEnv(t)
	tk, r := e.leftIn(model.RunMerging)
	online := false
	e.o.Online = func(string) (bool, time.Time) { return online, e.now }
	id := e.sent(r, model.LinkCmdGitMerge, "", "")
	time.Sleep(2 * time.Millisecond)
	e.tick()
	online = true
	e.answer(id, model.CommandSucceeded, mergeLanded)
	e.tick()
	e.landedOnce(tk, r)
	if e.count(model.LinkCmdGitMerge) != 0 {
		t.Fatalf("merged again: %v", e.link.kinds())
	}
}

// The merged result failed its checks and the worker already has the failure: it is fixing it.
func TestInterruptedAfterDeliveringAMergeVerifyFailure(t *testing.T) {
	e := newEnv(t)
	_, r := e.leftIn(model.RunMerging)
	e.sent(r, model.LinkCmdGitMerge, model.CommandSucceeded, `{"status":"verify_failed","verify":{"failed_cmd":"go test"}}`)
	e.enter(r.ID, model.RunVerifying) // as afterMerge does before it tells the worker (PTM-840)
	e.sent(r, model.LinkCmdRunnerDeliver, model.CommandSucceeded, `{"delivered":true}`)
	e.tick()
	if got := e.run(r.ID); got.State != model.RunRunning || len(e.link.kinds()) != 0 {
		t.Fatalf("run: %+v commands %v", got, e.link.kinds())
	}
}

// The task already waits on the pull request the interrupted merge opened.
func TestInterruptedAfterAwaitingThePullRequest(t *testing.T) {
	e := newEnv(t)
	tk, r := e.leftIn(model.RunMerging)
	pr := dispatch.PullRequest{Repo: "o/r", Number: 7, URL: "https://github.com/o/r/pull/7"}
	e.sent(r, model.LinkCmdGitMerge, model.CommandSucceeded, `{"status":"pr_opened","pr_number":7,"pr_repo":"o/r","pr_url":"https://github.com/o/r/pull/7"}`)
	if err := e.o.Store.AwaitPR(e.ctx, "DSP", tk.Key, r.AgentName, pr, "done"); err != nil {
		t.Fatal(err)
	}
	e.tick()
	if got := e.run(r.ID); got.State != model.RunSucceeded || len(e.userTasks()) != 0 {
		t.Fatalf("run: %+v, user tasks %+v", got, e.userTasks())
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusBlocked || got.WaitTarget != "o/r#7" {
		t.Fatalf("task: %s %s", got.Status, got.WaitTarget)
	}
}

// A run that ends takes its open step with it: ptm-link must not be sent the merge again.
func TestEndedRunDropsItsOpenStep(t *testing.T) {
	e := newEnv(t)
	_, r := e.leftIn(model.RunMerging)
	step, other := e.sent(r, model.LinkCmdGitMerge, "", ""), e.sent(r, model.LinkCmdRunnerCancel, "", "")
	e.enter(r.ID, model.RunCancelled)
	for id, want := range map[string]string{step: model.CommandCancelled, other: model.CommandQueued} {
		if c, err := e.st.GetLinkCommand(e.ctx, id); err != nil || c.Status != want {
			t.Fatalf("%s: %s, want %s (%v)", c.Kind, c.Status, want, err)
		}
	}
}

// ptm-link never answers: the user is told instead of the run waiting forever.
func TestInterruptedStepIsNotAwaitedForever(t *testing.T) {
	e := newEnv(t)
	tk, r := e.leftIn(model.RunMerging)
	e.sent(r, model.LinkCmdGitMerge, "", "")
	e.tick()
	e.now = e.now.Add(5*time.Minute + dispatch.StuckAfter - 10*time.Second)
	e.tick()
	if got := e.run(r.ID); got.State != model.RunMerging {
		t.Fatalf("gave up too early: %+v", got)
	}
	e.now = e.now.Add(time.Minute)
	e.tick()
	if got := e.run(r.ID); got.State != model.RunFailed || len(e.link.kinds()) != 0 {
		t.Fatalf("run: %+v %v", got, e.link.kinds())
	}
	u := e.userTasks()
	if len(u) != 1 || !strings.Contains(u[0].Description, "git.merge") || !strings.Contains(u[0].Title, tk.Key) {
		t.Fatalf("user tasks: %+v", u)
	}
}
