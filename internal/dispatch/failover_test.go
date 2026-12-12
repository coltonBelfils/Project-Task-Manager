package dispatch_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

func (e *env) rateLimited(r model.DispatchRun, resumeIn time.Duration) model.DispatchRun {
	e.t.Helper()
	out, err := e.o.RateLimited(e.ctx, r.ID, "429 rate limit", e.now.Add(resumeIn).Format(time.RFC3339))
	if err != nil {
		e.t.Fatalf("rate limited run %d: %v", r.ID, err)
	}
	return out
}

func TestRateLimitFailsOverOnTheSameWorktree(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Quota", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	next := e.rateLimited(first, time.Hour)
	if next.Move != model.MoveFailover || next.FailoverFromRunID == nil || *next.FailoverFromRunID != first.ID || next.ParentRunID != nil ||
		next.Band != first.Band || !e.continues(next, first) ||
		model.QuotaPool(next.Provider, next.Model) == model.QuotaPool(first.Provider, first.Model) || next.State != model.RunRunning {
		t.Fatalf("failover: %+v (from %s/%s)", next, first.Provider, first.Model)
	}
	if f, _ := e.st.GetDispatchRun(e.ctx, first.ID); f.State != model.RunFailed || f.ErrorCode != "RATE_LIMITED" {
		t.Fatalf("rate-limited run: %+v", f)
	}
	health, _ := e.st.ListProviderHealth(e.ctx)
	if len(health) != 1 || health[0].Provider != model.QuotaPool(first.Provider, first.Model) || health[0].State != model.ProviderRateLimited {
		t.Fatalf("health: %+v", health)
	}
	if len(e.link.cancelled) != 1 || e.link.cancelled[0] != first.ThreadID {
		t.Fatalf("the old thread must be stopped: %v", e.link.cancelled)
	}
	if e.link.cancelWhy[0] != model.StopRateLimit { // not "cancelled by the user" (PTM-427)
		t.Fatalf("stop reason = %q", e.link.cancelWhy[0])
	}
	kinds := strings.Join(e.link.kinds(), ",")
	if !strings.Contains(kinds, "runner.cancel,git.status,git.commit,runner.launch") || strings.Contains(kinds, "git.branch") {
		t.Fatalf("WIP checkpoint and worktree reuse: %s", kinds)
	}
	if p := e.link.launched[1].Prompt; !strings.Contains(p, "Continue earlier work") || !strings.Contains(p, "429 rate limit") {
		t.Fatalf("handoff: %s", p)
	}
	if got := e.taskState(tk.Key); got.ClaimedBy != next.AgentName {
		t.Fatalf("claim: %q", got.ClaimedBy)
	}
	// A failover is not an escalation: when the new worker fails, escalation starts at triage.
	consult := e.exhaust(next)
	if consult.Role != model.RoleConsult || consult.Band != 6 {
		t.Fatalf("escalation after a failover: %+v", consult)
	}
}

func TestMaxFailoversStopsAndAsks(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{MaxFailovers: ptr(1)})
	tk := e.task("Quota", model.DifficultyMedium)
	next := e.rateLimited(e.dispatch(tk.Key), time.Hour)
	if next.Move != model.MoveFailover {
		t.Fatalf("first failover: %+v", next)
	}
	last := e.rateLimited(next, time.Hour)
	if last.ID != next.ID || last.State != model.RunFailed {
		t.Fatalf("second rate limit: %+v", last)
	}
	if a := e.asks(); len(a) != 1 || !strings.Contains(a[0].Description, "max_failovers") {
		t.Fatalf("asks: %+v", a)
	}
}

func TestAllPoolsCooledPausesThenResumes(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Quota", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	pools := map[string]bool{}
	for i := 0; i < 10 && r.State == model.RunRunning; i++ {
		pools[model.QuotaPool(r.Provider, r.Model)] = true
		r = e.rateLimited(r, time.Hour)
	}
	if r.State != model.RunPausedRateLimit || len(pools) < 2 || !strings.Contains(r.StatusNote, "resumes after") {
		t.Fatalf("paused run after cooling %v: %+v", pools, r)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusInProgress {
		t.Fatalf("a paused task keeps its claim: %s", got.Status)
	}
	launched := len(e.link.launched)
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	if p, _ := e.st.GetDispatchRun(e.ctx, r.ID); p.State != model.RunPausedRateLimit || len(e.link.launched) != launched {
		t.Fatalf("resumed before the cooldown ended: %+v", p)
	}
	e.now = e.now.Add(2 * time.Hour)
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	next := e.latest(tk.Key)
	if next.ID == r.ID || next.State != model.RunRunning || *next.FailoverFromRunID != r.ID || next.WorktreePath == "" || next.WorktreePath == r.WorktreePath ||
		(next.Move != model.MoveResume && next.Move != model.MoveFailover) {
		t.Fatalf("resumed run: %+v", next)
	}
	if p, _ := e.st.GetDispatchRun(e.ctx, r.ID); p.State != model.RunFailed {
		t.Fatalf("paused run after resume: %+v", p)
	}
	if next = e.finished(next, dispatch.Report{Summary: "finished after the pause"}); next.State != model.RunSucceeded {
		t.Fatalf("finish: %+v", next)
	}
}

func TestLaunchRateLimitFailsOver(t *testing.T) {
	e := newEnv(t)
	e.link.launchErr["claude-sonnet-5-5"] = "rate_limit: 429 Too Many Requests"
	tk := e.task("Quota at launch", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	if r.Move != model.MoveFailover || r.State != model.RunRunning || (r.Provider == "claude" && r.Model == "claude-sonnet-5-5") {
		t.Fatalf("launch failover: %+v", r)
	}
}

// A T3 successor works in its own worktree (PTM-413); once its branch, which holds the
// predecessor's committed WIP, merges, the predecessor's worktree and branch are torn down.
func TestFailoverMergesTheSuccessorBranchAndTearsDownThePredecessor(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Quota", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	next := e.rateLimited(first, time.Hour)
	if !e.continues(next, first) {
		t.Fatalf("failover: %+v (from %+v)", next, first)
	}
	done := e.finished(next, dispatch.Report{Summary: "Finished after the failover."})
	if done.State != model.RunSucceeded {
		t.Fatalf("run after finish: %+v", done)
	}
	var mp model.GitMergePayload
	for _, c := range e.link.cmds {
		if c.Kind == model.LinkCmdGitMerge {
			_ = json.Unmarshal(c.Payload, &mp)
		}
	}
	if mp.Branch != next.TaskBranch || mp.WorktreeDir != next.WorktreePath || mp.ParentBranch != "main" || !mp.RemoveUnmanaged {
		t.Fatalf("merge payload: %+v", mp)
	}
	if want := first.TaskBranch + "@" + first.WorktreePath; len(e.link.tornDown) != 1 || e.link.tornDown[0] != want {
		t.Fatalf("torn down %v, want [%s]", e.link.tornDown, want)
	}
}
