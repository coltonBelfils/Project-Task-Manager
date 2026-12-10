package dispatch_test

import (
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

func TestReconnectKeepsLiveRunsAndRelaunchesLostOnesOnce(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Long job", model.DifficultyMedium)
	r := e.dispatch(tk.Key)

	// Still running after the drop: nothing changes.
	if err := e.o.Reconnected(e.ctx, "mac"); err != nil {
		t.Fatal(err)
	}
	if got := e.latest(tk.Key); got.ID != r.ID || got.State != model.RunRunning {
		t.Fatalf("live run after reconnect: %+v", got)
	}

	// The thread is gone: it is relaunched once, in place, with its WIP committed first.
	e.link.inspect[r.ThreadID] = "missing"
	if err := e.o.Reconnected(e.ctx, "mac"); err != nil {
		t.Fatal(err)
	}
	next := e.latest(tk.Key)
	if next.ID == r.ID || next.Move != model.MoveResume || *next.FailoverFromRunID != r.ID || next.Model != r.Model ||
		next.WorktreePath != r.WorktreePath || next.Machine != "mac" || next.State != model.RunRunning {
		t.Fatalf("relaunched run: %+v", next)
	}
	if !strings.Contains(strings.Join(e.link.kinds(), ","), "runner.inspect,git.status,git.commit") {
		t.Fatalf("WIP must be committed before the relaunch: %v", e.link.kinds())
	}
	if got := e.taskState(tk.Key); got.ClaimedBy != next.AgentName {
		t.Fatalf("claim: %q", got.ClaimedBy)
	}

	// Lost again: the user decides.
	e.link.inspect[next.ThreadID] = "failed"
	if err := e.o.Reconnected(e.ctx, "mac"); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.st.GetDispatchRun(e.ctx, next.ID); got.State != model.RunFailed || len(e.asks()) != 1 {
		t.Fatalf("second loss: %+v asks=%d", got, len(e.asks()))
	}
}

func TestReconnectFailsOverARateLimitedRun(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Quota while away", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	e.link.inspect[r.ThreadID] = "rate_limited"
	if err := e.o.Reconnected(e.ctx, "mac"); err != nil {
		t.Fatal(err)
	}
	if next := e.latest(tk.Key); next.Move != model.MoveFailover || model.QuotaPool(next.Provider, next.Model) == model.QuotaPool(r.Provider, r.Model) {
		t.Fatalf("failover after reconnect: %+v", next)
	}
}

func TestOfflineMachineIsOrphanedNotForked(t *testing.T) {
	e := newEnv(t, "mac", "pi")
	tk := e.task("Away", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	offlineSince := e.now
	online := true
	e.o.Online = func(m string) (bool, time.Time) {
		if m == r.Machine && !online {
			return false, offlineSince
		}
		return true, time.Time{}
	}
	online = false

	// Within the 90s grace nothing happens.
	e.now = offlineSince.Add(30 * time.Second)
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.st.GetDispatchRun(e.ctx, r.ID); got.State != model.RunRunning || got.StatusNote != "" {
		t.Fatalf("within grace: %+v", got)
	}
	// Past the grace the run says so; past 10 minutes it is orphaned and the task gets a note.
	e.now = offlineSince.Add(2 * time.Minute)
	_ = e.o.Tick(e.ctx)
	if got, _ := e.st.GetDispatchRun(e.ctx, r.ID); got.State != model.RunRunning || !strings.HasPrefix(got.StatusNote, "machine offline") {
		t.Fatalf("after grace: %+v", got)
	}
	e.now = offlineSince.Add(11 * time.Minute)
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := e.st.GetDispatchRun(e.ctx, r.ID)
	if got.State != model.RunOrphaned || len(e.link.launched) != 1 {
		t.Fatalf("orphaned: %+v launches=%d", got, len(e.link.launched))
	}
	d, _ := e.st.GetTask(e.ctx, "DSP", tk.Key)
	if len(d.Comments) == 0 || !strings.Contains(d.Comments[len(d.Comments)-1].Body, "orphaned") || d.Status != model.StatusInProgress {
		t.Fatalf("task after orphaning: %s comments=%+v", d.Status, d.Comments)
	}
	// It comes back when the machine does.
	online = true
	if err := e.o.Reconnected(e.ctx, r.Machine); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.st.GetDispatchRun(e.ctx, r.ID); got.State != model.RunRunning {
		t.Fatalf("after reconnect: %+v", got)
	}
}
