package dispatch_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

// Runs a server that stopped left queued or launching, with their machine online (PTM-975).

// stoppedLaunch dispatches a task while the server stops during link command kind, which leaves
// the run launching. The command itself is recorded as unanswered if it is runner.launch.
func (e *env) stoppedLaunch(during string, target dispatch.Target) (tk model.Task, r model.DispatchRun, cmd string) {
	e.t.Helper()
	tk = e.task("Launching", model.DifficultyMedium)
	ctx, stop := context.WithCancel(e.ctx)
	var payload json.RawMessage
	e.link.hook = func(c model.LinkCommand) {
		if c.Kind == during {
			payload = c.Payload
			stop()
		}
	}
	_, err := e.o.Dispatch(ctx, dispatch.Request{Project: "DSP", Task: tk.Key, Target: target})
	e.link.hook = nil
	r = e.latest(tk.Key)
	if err == nil || r.State != model.RunLaunching || r.ThreadID != "" || payload == nil {
		e.t.Fatalf("stopped launch: %+v %v", r, err)
	}
	c, err := e.st.EnqueueLinkCommand(e.ctx, model.LinkCommand{Machine: r.Machine, Kind: during, RunID: r.ID, TimeoutSec: 300, Payload: payload})
	if err != nil {
		e.t.Fatal(err)
	}
	e.link.mu.Lock()
	e.link.cmds, e.link.launched = nil, nil // only what recovery sends counts
	e.link.mu.Unlock()
	return tk, r, c.ID
}

func (e *env) sentLaunches() int {
	e.link.mu.Lock()
	defer e.link.mu.Unlock()
	return len(e.link.launched)
}

func TestALaunchThatEndedAfterTheServerStoppedKeepsItsWorker(t *testing.T) {
	e := newEnv(t)
	tk, r, cmd := e.stoppedLaunch(model.LinkCmdRunnerLaunch, dispatch.Target{})
	e.tick()
	e.tick()
	if got := e.run(r.ID); got.State != model.RunLaunching || e.sentLaunches() != 0 {
		t.Fatalf("did not wait for the launch: %+v", got)
	}
	e.answer(cmd, model.CommandSucceeded, `{"adapter":"t3","external_id":"th-late","thread_url":"https://t3/th-late","worktree_path":"/t3wt/late","branch":"late"}`)
	e.tick()
	got := e.run(r.ID)
	if got.State != model.RunRunning || got.ThreadID != "th-late" || got.WorktreePath != "/t3wt/late" || got.TaskBranch != "late" || got.ThreadURL == "" {
		t.Fatalf("after the launch ended: %+v", got)
	}
	if e.sentLaunches() != 0 || len(e.runs(tk.Key)) != 1 {
		t.Fatalf("%d more launches, %d runs", e.sentLaunches(), len(e.runs(tk.Key)))
	}
}

// The server records a T3 launch's thread on the run as soon as the result arrives.
func TestALostLaunchWithItsThreadRecordedIsRunning(t *testing.T) {
	for name, answered := range map[string]bool{"launch answered": true, "no launch command left": false} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tk := e.task("Launched", model.DifficultyMedium)
			r := e.dispatch(tk.Key)
			if answered {
				c, err := e.st.EnqueueLinkCommand(e.ctx, model.LinkCommand{Machine: r.Machine, Kind: model.LinkCmdRunnerLaunch, RunID: r.ID, Payload: json.RawMessage(`{"adapter":"t3","task_branch":"dsp-1"}`)})
				if err != nil {
					t.Fatal(err)
				}
				e.answer(c.ID, model.CommandSucceeded, `{"adapter":"t3","external_id":"`+r.ThreadID+`","worktree_path":"`+r.WorktreePath+`"}`)
			}
			e.enter(r.ID, model.RunLaunching)
			e.tick()
			if got := e.run(r.ID); got.State != model.RunRunning || got.ThreadID != r.ThreadID || got.WorktreePath != r.WorktreePath || e.sentLaunches() != 1 {
				t.Fatalf("run: %+v", got)
			}
		})
	}
}

// The worker the lost launch started is gone by the time ptm hears of it.
func TestALostLaunchWhoseWorkerIsGoneIsRelaunched(t *testing.T) {
	e := newEnv(t)
	tk, r, cmd := e.stoppedLaunch(model.LinkCmdRunnerLaunch, dispatch.Target{})
	e.link.inspect["th-late"] = "missing"
	e.answer(cmd, model.CommandSucceeded, `{"adapter":"t3","external_id":"th-late","worktree_path":"/t3wt/late","branch":"late"}`)
	e.tick()
	if n := e.latest(tk.Key); n.ID == r.ID || n.Move != model.MoveResume || n.State != model.RunRunning {
		t.Fatalf("relaunched: %+v", n)
	}
}

func TestALaunchThatFailedAfterTheServerStoppedGoesToTheUser(t *testing.T) {
	e := newEnv(t)
	_, r, cmd := e.stoppedLaunch(model.LinkCmdRunnerLaunch, dispatch.Target{})
	e.answer(cmd, model.CommandFailed, `{"error_code":"COMMAND_FAILED"}`)
	e.tick()
	if got := e.run(r.ID); got.State != model.RunFailed || got.ErrorCode != "LAUNCH_FAILED" || len(e.asks()) != 1 || e.sentLaunches() != 0 {
		t.Fatalf("run: %+v asks=%d launches=%d", got, len(e.asks()), e.sentLaunches())
	}
}

func TestALaunchRefusedByUpdatingLinkAfterTheServerStoppedIsRepeated(t *testing.T) {
	e := newEnv(t)
	_, r, cmd := e.stoppedLaunch(model.LinkCmdRunnerLaunch, dispatch.Target{})
	e.answer(cmd, model.CommandFailed, `{"error_code":"LINK_UPDATING"}`)
	e.tick()
	e.tick()
	if got := e.run(r.ID); got.State != model.RunRunning || e.sentLaunches() != 1 {
		t.Fatalf("run: %+v launches=%d", got, e.sentLaunches())
	}
}

func TestALaunchNobodyAnswersGoesToTheUser(t *testing.T) {
	e := newEnv(t)
	_, r, _ := e.stoppedLaunch(model.LinkCmdRunnerLaunch, dispatch.Target{})
	e.tick()
	e.now = time.Now().UTC().Add(300*time.Second + dispatch.StuckAfter + time.Minute)
	e.tick()
	if got := e.run(r.ID); got.State != model.RunFailed || len(e.asks()) != 1 || e.sentLaunches() != 0 {
		t.Fatalf("run: %+v asks=%d", got, len(e.asks()))
	}
}

// The server stopped before it sent runner.launch, so nothing was started.
func TestALaunchStoppedBeforeItsWorkerWasSentIsRepeated(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia")
	tk, r, cmd := e.stoppedLaunch(model.LinkCmdGitBranch, dispatch.Target{Band: 3})
	e.tick()
	if got := e.run(r.ID); got.State != model.RunLaunching || len(e.link.kinds()) != 0 {
		t.Fatalf("did not wait for git.branch: %+v %v", got, e.link.kinds())
	}
	e.answer(cmd, model.CommandSucceeded, `{"worktree_path":"/wt/x","branch":"x"}`)
	e.tick()
	if got := e.run(r.ID); got.State != model.RunRunning || got.ThreadID == "" || e.sentLaunches() != 1 || len(e.runs(tk.Key)) != 1 {
		t.Fatalf("run: %+v launches=%d", got, e.sentLaunches())
	}
}

func TestAQueuedRunNobodyLaunchesIsLaunched(t *testing.T) {
	for name, claimed := range map[string]bool{"claimed": true, "approved, not yet claimed": false} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tk := e.task("Queued", model.DifficultyMedium)
			r := e.dispatch(tk.Key)
			if _, err := e.st.UpdateDispatchRun(e.ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunQueued), ThreadID: ptr(""), WorktreePath: ptr("")}); err != nil {
				t.Fatal(err)
			}
			if !claimed {
				if err := e.o.Store.Release(e.ctx, "DSP", tk.Key, r.AgentName, ""); err != nil {
					t.Fatal(err)
				}
			}
			offline := true
			e.o.Online = func(string) (bool, time.Time) { return !offline, e.now }
			e.tick()
			if got := e.run(r.ID); got.State != model.RunQueued || e.sentLaunches() != 1 {
				t.Fatalf("launched on a machine that is away: %+v", got)
			}
			offline = false
			e.tick()
			if got := e.run(r.ID); got.State != model.RunRunning || got.ThreadID == "" || e.sentLaunches() != 2 || len(e.runs(tk.Key)) != 1 {
				t.Fatalf("run: %+v launches=%d", got, e.sentLaunches())
			}
			if got := e.taskState(tk.Key); got.Status != model.StatusInProgress || got.ClaimedBy != r.AgentName {
				t.Fatalf("task: %s %q", got.Status, got.ClaimedBy)
			}
		})
	}
}

// The machine went away during the launch and the run was orphaned; the launch had succeeded.
func TestReconnectedAdoptsAWorkerLaunchedWhileOrphaned(t *testing.T) {
	e := newEnv(t)
	tk, r, cmd := e.stoppedLaunch(model.LinkCmdRunnerLaunch, dispatch.Target{})
	e.enter(r.ID, model.RunOrphaned)
	if err := e.o.Reconnected(e.ctx, r.Machine); err != nil {
		t.Fatal(err)
	}
	if got := e.run(r.ID); got.State != model.RunOrphaned || len(e.runs(tk.Key)) != 1 {
		t.Fatalf("did not wait for the launch: %+v", got)
	}
	e.answer(cmd, model.CommandSucceeded, `{"adapter":"t3","external_id":"th-late","worktree_path":"/t3wt/late","branch":"late"}`)
	e.tick()
	if got := e.run(r.ID); got.State != model.RunRunning || got.ThreadID != "th-late" || len(e.runs(tk.Key)) != 1 {
		t.Fatalf("after the launch ended: %+v", got)
	}
}
