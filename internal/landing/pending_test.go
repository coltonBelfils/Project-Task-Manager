package landing

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"ptm/internal/model"
	"ptm/internal/store"
)

// branches has ptm-link on machine report the integration branches of parents.
func branches(t *testing.T, st *store.Store, machine string, parents ...model.Task) {
	t.Helper()
	var p model.GitEnsureBranchesPayload
	p.RepoDir = "/clone"
	for _, a := range parents {
		p.Ancestors = append(p.Ancestors, model.BranchAncestor{TaskKey: a.Key, Branch: model.TaskBranchName(a.Key)})
	}
	raw, _ := json.Marshal(p)
	c, err := st.EnqueueLinkCommand(t.Context(), model.LinkCommand{Machine: machine, Kind: model.LinkCmdGitEnsureBranches, Payload: raw})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompleteLinkCommand(t.Context(), c.ID, model.CommandSucceeded, nil, "", 1); err != nil {
		t.Fatal(err)
	}
}

func pending(t *testing.T, st *store.Store) []model.PendingLanding {
	t.Helper()
	l, err := st.PendingLandings(t.Context(), "LD", false)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func pendingRequest(task string) Request {
	return Request{Project: "LD", Task: task, Pending: true, Machine: "mac", RepoDir: "/clone"}
}

// The agent's own ptm_done and the server's tick both ask for the same landing.
func TestPendingAndCompletionLandOnce(t *testing.T) {
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	mid := mk(t, st, "Middle", epic.Key)
	a := mk(t, st, "A", mid.Key)
	branches(t, st, "mac", mid, epic)
	done(t, st, a.Key)
	g, tr := newGatedRun(t), &tracked{ctx: t.Context()}
	l := &Lander{Store: st, Run: g.run, Spawn: tr.spawn}

	l.Go(pendingRequest(mid.Key))
	g.next(mid.Key)
	l.Go(pendingRequest(mid.Key)) // the next tick
	if n := waiting(l); n != 0 {
		t.Errorf("%d cascades wait behind the one that does their work", n)
	}
	l.Go(request(a.Key))           // the completion, late: waits its turn
	l.Go(pendingRequest(epic.Key)) // already in line behind Middle
	g.finish()
	g.next(epic.Key)
	g.finish()
	tr.wait(t)
	if p := pending(t, st); len(p) != 0 {
		t.Fatalf("pending: %+v", p)
	}
	select {
	case k := <-g.started:
		t.Fatalf("%s landed twice", k)
	default:
	}
}

func waiting(l *Lander) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.queues["LD"].waiting)
}

// Ticks go on while another landing takes its minutes: they must not pile up in the line.
func TestTicksDoNotQueueWhatIsInLine(t *testing.T) {
	st := newStore(t)
	other := mk(t, st, "Other", "")
	b := mk(t, st, "B", other.Key)
	epic := mk(t, st, "Epic", "")
	mid := mk(t, st, "Middle", epic.Key)
	a := mk(t, st, "A", mid.Key)
	branches(t, st, "mac", other, mid, epic)
	done(t, st, b.Key)
	done(t, st, a.Key)
	g, tr := newGatedRun(t), &tracked{ctx: t.Context()}
	l := &Lander{Store: st, Run: g.run, Spawn: tr.spawn}
	l.Go(pendingRequest(other.Key))
	g.next(other.Key)
	l.Go(request(a.Key))
	for range 3 {
		l.Go(pendingRequest(mid.Key))
		l.Go(pendingRequest(epic.Key))
	}
	if n := waiting(l); n != 1 {
		t.Errorf("%d cascades in line, want 1", n)
	}
	g.finish()
	g.next(mid.Key)
	g.finish()
	g.next(epic.Key)
	g.finish()
	tr.wait(t)
}

// The tick's list may be older than the landing, and a parent between two that wait may have no
// branch that ptm knows of.
func TestPendingRequestLandsOnlyWhatIsMarked(t *testing.T) {
	st := newStore(t)
	top := mk(t, st, "Top", "")
	mid := mk(t, st, "Middle", top.Key)
	low := mk(t, st, "Low", mid.Key)
	a := mk(t, st, "A", low.Key)
	branches(t, st, "mac", low, top)
	done(t, st, a.Key)
	f := &fakeRun{}
	l := &Lander{Store: st, Run: f.run}
	for range 2 {
		if _, err := l.AfterDone(t.Context(), pendingRequest(low.Key)); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.cmds) != 2 || f.cmds[0].TaskKey != low.Key || f.cmds[1].TaskKey != top.Key {
		t.Fatalf("landed %+v", f.cmds)
	}
}

// A landing goes to the machine that has the branch, not to the one that closed the task.
func TestLandingGoesWhereTheBranchIs(t *testing.T) {
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	a := mk(t, st, "A", epic.Key)
	branches(t, st, "pi", epic)
	done(t, st, a.Key)
	var on []string
	var got model.GitLandPayload
	linked := false
	l := &Lander{Store: st, Linked: func(m string) bool { return m != "pi" || linked },
		Run: func(_ context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
			on = append(on, machine)
			_ = json.Unmarshal(cmd.Payload, &got)
			return model.LinkCommandResult{OK: true, Result: json.RawMessage(`{"status":"merged"}`)}, nil
		}}
	req := request(a.Key)
	req.Agent = "amber"
	if out, err := l.AfterDone(t.Context(), req); err != nil || len(out) != 0 || len(on) != 0 {
		t.Fatalf("pi is away: %+v %v %v", out, err, on)
	}
	if p := pending(t, st); len(p) != 1 || !strings.Contains(p[0].Note, "pi is not connected") || p[0].TriedAt != "" {
		t.Fatalf("pending: %+v", p)
	}
	linked = true
	if out, err := l.AfterDone(t.Context(), req); err != nil || len(out) != 1 || len(on) != 1 || on[0] != "pi" || got.RepoDir != "/clone" || got.Agent != "" {
		t.Fatalf("%+v %v %v %+v", out, err, on, got)
	}
}

// A failed landing files a bug, which reopens the parent: nothing is pending until it closes again.
func TestFailedLandingIsPendingAgainAfterItsBug(t *testing.T) {
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	a := mk(t, st, "A", epic.Key)
	branches(t, st, "mac", epic)
	done(t, st, a.Key)
	f := &fakeRun{results: map[string]string{epic.Key: `{"status":"conflict","parent_branch":"main"}`}}
	l := &Lander{Store: st, Run: f.run, Sync: true}
	out, err := l.AfterDone(t.Context(), pendingRequest(epic.Key))
	if err != nil || len(out) != 1 || out[0].Bug == "" || len(pending(t, st)) != 0 {
		t.Fatalf("%+v %v, pending %+v", out, err, pending(t, st))
	}
	done(t, st, out[0].Bug)
	if p := pending(t, st); len(p) != 1 || p[0].Task != epic.Key || p[0].Note != "" {
		t.Fatalf("pending: %+v", p)
	}
}

// An old ptm-link is asked again now and then, but the task says so once. A tick whose list is
// older than the last try does not ask at all.
func TestUnsupportedLandingStaysPending(t *testing.T) {
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	a := mk(t, st, "A", epic.Key)
	branches(t, st, "mac", epic)
	done(t, st, a.Key)
	f := &fakeRun{errs: map[string]string{epic.Key: "UNSUPPORTED_COMMAND"}}
	l := &Lander{Store: st, Run: f.run}
	req := pendingRequest(epic.Key)
	for i, want := range []int{1, 1, 2} {
		if i == 2 {
			req.TriedAt = pending(t, st)[0].TriedAt
		}
		if _, err := l.AfterDone(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if len(f.cmds) != want {
			t.Fatalf("after request %d: asked %d times, want %d", i+1, len(f.cmds), want)
		}
	}
	if p := pending(t, st); len(p) != 1 || !strings.Contains(p[0].Note, "too old") || p[0].TriedAt == "" {
		t.Fatalf("pending: %+v", p)
	}
	if d, _ := st.GetTask(t.Context(), "LD", epic.Key); len(d.Comments) != 1 {
		t.Fatalf("comments: %+v", d.Comments)
	}
}

// A branch left to its pull request is not landed again when that merges: after a squash merge
// it would look unmerged and open another one.
func TestMergedLandingPullRequestIsNotLandedAgain(t *testing.T) {
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	a := mk(t, st, "A", epic.Key)
	branches(t, st, "mac", epic)
	done(t, st, a.Key)
	f := &fakeRun{results: map[string]string{epic.Key: `{"status":"pr_opened","parent_branch":"main","pr_number":6,"pr_repo":"acme/w"}`}}
	l := &Lander{Store: st, Run: f.run}
	if _, err := l.AfterDone(t.Context(), pendingRequest(epic.Key)); err != nil {
		t.Fatal(err)
	}
	st.SetWaitChecker(clearAll{})
	if _, err := st.EvaluateWaits(t.Context(), "LD", false); err != nil {
		t.Fatal(err)
	}
	if s := status(t, st, epic.Key); s != model.StatusDone {
		t.Fatalf("epic is %s", s)
	}
	if p := pending(t, st); len(p) != 0 {
		t.Fatalf("pending: %+v", p)
	}
}

// Nothing waits to land in a project that does not use ptm's branches, or for a reopened parent.
func TestPendingLandingsThatDoNotCount(t *testing.T) {
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	a := mk(t, st, "A", epic.Key)
	other := mk(t, st, "No branch", "")
	b := mk(t, st, "B", other.Key)
	branches(t, st, "mac", epic)
	done(t, st, b.Key)
	if p := pending(t, st); len(p) != 0 {
		t.Fatalf("a parent without a branch: %+v", p)
	}
	done(t, st, a.Key)
	if p := pending(t, st); len(p) != 1 {
		t.Fatalf("pending: %+v", p)
	}
	for _, on := range []bool{false, true} {
		if err := st.SetTeamSettings(t.Context(), "LD", nil, &on, nil, model.OwnerUser, ""); err != nil {
			t.Fatal(err)
		}
		if p := pending(t, st); len(p) == 1 != on {
			t.Fatalf("git flow %v: %+v", on, p)
		}
	}
	mk(t, st, "Another child", epic.Key) // reopens Epic
	if p := pending(t, st); len(p) != 0 {
		t.Fatalf("a reopened parent: %+v", p)
	}
}
