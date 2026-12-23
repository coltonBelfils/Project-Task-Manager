package landing

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

type fakeRun struct {
	cmds    []model.GitLandPayload
	results map[string]string // task key -> JSON result
	errs    map[string]string // task key -> error code
}

func (f *fakeRun) run(_ context.Context, _ string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
	var p model.GitLandPayload
	_ = json.Unmarshal(cmd.Payload, &p)
	f.cmds = append(f.cmds, p)
	if code := f.errs[p.TaskKey]; code != "" {
		return model.LinkCommandResult{OK: false, ErrorCode: code, Error: "boom"}, nil
	}
	r := f.results[p.TaskKey]
	if r == "" {
		r = `{"status":"merged","short_sha":"abc1234","parent_branch":"main"}`
	}
	return model.LinkCommandResult{OK: true, Result: json.RawMessage(r)}, nil
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	st := store.NewLocal(conn)
	if _, err := st.CreateProject(context.Background(), store.CreateProjectInput{Key: "LD", Name: "Land", RootPath: "/repo"}); err != nil {
		t.Fatal(err)
	}
	return st
}

func mk(t *testing.T, st *store.Store, title, parent string) model.Task {
	t.Helper()
	tk, err := st.CreateTask(context.Background(), store.CreateTaskInput{ProjectKey: "LD", Title: title, ParentRef: parent})
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func done(t *testing.T, st *store.Store, key string) {
	t.Helper()
	if _, err := st.CompleteTask(context.Background(), "LD", key, "did it", false, false, false, model.OwnerAgent, "amber"); err != nil {
		t.Fatal(err)
	}
}

func status(t *testing.T, st *store.Store, key string) model.Status {
	t.Helper()
	d, err := st.GetTask(context.Background(), "LD", key)
	if err != nil {
		t.Fatal(err)
	}
	return d.Task.Status
}

func TestAfterDoneLandsAndCascades(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	mid := mk(t, st, "Middle", epic.Key)
	a := mk(t, st, "A", mid.Key)
	b := mk(t, st, "B", mid.Key)
	f := &fakeRun{}
	l := &Lander{Store: st, Run: f.run}

	// (d) a parent that is still open: nothing lands.
	done(t, st, a.Key)
	if out, err := l.AfterDone(ctx, Request{Project: "LD", Task: a.Key, Machine: "mac", Agent: "amber", RepoDir: "/repo"}); err != nil || len(out) != 0 || len(f.cmds) != 0 {
		t.Fatalf("open parent: %+v %v %+v", out, err, f.cmds)
	}

	// (a, b) the last child closes Middle and Epic: both land, nearest first, each with its chain.
	done(t, st, b.Key)
	out, err := l.AfterDone(ctx, Request{Project: "LD", Task: b.Key, Machine: "mac", Agent: "amber", RepoDir: "/repo"})
	if err != nil || len(out) != 2 || out[0].Task != mid.Key || out[1].Task != epic.Key {
		t.Fatalf("cascade: %+v %v", out, err)
	}
	if len(f.cmds) != 2 || f.cmds[0].TaskKey != mid.Key || len(f.cmds[0].Ancestors) != 1 || f.cmds[0].Ancestors[0].TaskKey != epic.Key ||
		f.cmds[1].TaskKey != epic.Key || len(f.cmds[1].Ancestors) != 0 || f.cmds[0].RepoDir != "/repo" {
		t.Fatalf("land commands: %+v", f.cmds)
	}
	d, _ := st.GetTask(ctx, "LD", mid.Key)
	if len(d.Comments) == 0 || !strings.Contains(d.Comments[len(d.Comments)-1].Body, "landed "+model.TaskBranchName(mid.Key)) {
		t.Fatalf("no landed comment on %s: %+v", mid.Key, d.Comments)
	}
	msgs, _ := st.TeamMessages(ctx, "LD", 0, 10)
	if len(msgs) == 0 || !strings.Contains(msgs[len(msgs)-1].Body, "ptm landed") {
		t.Fatalf("no landing notice: %+v", msgs)
	}
}

func TestAfterDoneFailureFilesBugAndReopens(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	mid := mk(t, st, "Middle", epic.Key)
	a := mk(t, st, "A", mid.Key)
	f := &fakeRun{results: map[string]string{
		mid.Key: `{"status":"verify_failed","parent_branch":"` + model.TaskBranchName(epic.Key) + `","verify":{"failed_cmd":"make test","excerpt":"FAIL x"},"cleanup_warning":"could not move ptm-x back"}`,
	}}
	l := &Lander{Store: st, Run: f.run}
	done(t, st, a.Key)
	out, err := l.AfterDone(ctx, Request{Project: "LD", Task: a.Key, Machine: "mac", Agent: "amber"})
	if err != nil || len(out) != 1 || out[0].Status != model.LandVerifyFailed || out[0].Bug == "" {
		t.Fatalf("verify failure: %+v %v", out, err)
	}
	if len(f.cmds) != 1 {
		t.Fatalf("cascaded past a failure: %+v", f.cmds)
	}
	bug, err := st.GetTask(ctx, "LD", out[0].Bug)
	if err != nil || bug.Task.Kind != model.KindBug || bug.Task.ParentKey != mid.Key || !strings.Contains(bug.Task.Description, "FAIL x") ||
		!strings.Contains(bug.Task.Description, "could not move ptm-x back") {
		t.Fatalf("bug: %+v %v", bug.Task, err)
	}
	if s := status(t, st, mid.Key); s == model.StatusDone {
		t.Fatalf("%s still done after a failed landing", mid.Key)
	}
	if s := status(t, st, epic.Key); s == model.StatusDone {
		t.Fatalf("%s still done after a failed landing", epic.Key)
	}

	// Finishing the bug lands Middle (and Epic) after all.
	f.results = nil
	done(t, st, bug.Task.Key)
	out, err = l.AfterDone(ctx, Request{Project: "LD", Task: bug.Task.Key, Machine: "mac", Agent: "amber"})
	if err != nil || len(out) != 2 || out[0].Status != model.LandMerged || out[1].Status != model.LandMerged {
		t.Fatalf("after the fix: %+v %v", out, err)
	}
}

func TestAfterDoneSkipsWithoutGitFlowOrMachine(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	a := mk(t, st, "A", epic.Key)
	done(t, st, a.Key)
	f := &fakeRun{}
	l := &Lander{Store: st, Run: f.run}
	if out, _ := l.AfterDone(ctx, Request{Project: "LD", Task: a.Key}); len(out) != 0 {
		t.Fatalf("no machine: %+v", out)
	}
	off := false
	if err := st.SetTeamSettings(ctx, "LD", nil, &off, nil, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if out, _ := l.AfterDone(ctx, Request{Project: "LD", Task: a.Key, Machine: "mac"}); len(out) != 0 || len(f.cmds) != 0 {
		t.Fatalf("git_flow off: %+v", out)
	}
	// An old ptm-link: a comment, no bug.
	on := true
	_ = st.SetTeamSettings(ctx, "LD", nil, &on, nil, model.OwnerUser, "")
	f.errs = map[string]string{epic.Key: "UNSUPPORTED_COMMAND"}
	out, _ := l.AfterDone(ctx, Request{Project: "LD", Task: a.Key, Machine: "mac"})
	if len(out) != 1 || out[0].Status != "unsupported" || out[0].Bug != "" || status(t, st, epic.Key) != model.StatusDone {
		t.Fatalf("old link: %+v", out)
	}
}

type clearAll struct{}

func (clearAll) CheckWait(context.Context, model.WaitKind, string) (store.WaitOutcome, string, error) {
	return store.WaitCleared, "PR merged", nil
}

// PTM-534: under the pr strategy a landing opens a pull request; the parent waits blocked on
// it, and when it merges the parent completes and the cascade goes on.
func TestPRLandingWaitsOnThePullRequestThenCascades(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	pr := model.MergePR
	if err := st.SetTeamSettings(ctx, "LD", nil, nil, &pr, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	epic := mk(t, st, "Epic", "")
	mid := mk(t, st, "Middle", epic.Key)
	a := mk(t, st, "A", mid.Key)
	f := &fakeRun{results: map[string]string{
		mid.Key:  `{"status":"pr_opened","parent_branch":"` + model.TaskBranchName(epic.Key) + `","pr_number":5,"pr_repo":"acme/w","pr_url":"https://github.com/acme/w/pull/5"}`,
		epic.Key: `{"status":"pr_opened","parent_branch":"main","pr_number":6,"pr_repo":"acme/w","pr_url":"https://github.com/acme/w/pull/6"}`,
	}}
	l := &Lander{Store: st, Run: f.run, Sync: true}
	var after []string
	st.SetWaitChecker(clearAll{})
	st.SetAfterWaitDone(func(project, task string) {
		after = append(after, task)
		l.Go(Request{Project: project, Task: task, Machine: "mac"})
	})

	summary := "What the middle did"
	if _, err := st.UpdateTask(ctx, "LD", mid.Key, store.UpdateTaskInput{Resolution: &summary}); err != nil {
		t.Fatal(err)
	}
	done(t, st, a.Key)
	out, err := l.AfterDone(ctx, Request{Project: "LD", Task: a.Key, Machine: "mac"})
	if err != nil || len(out) != 1 || out[0].Status != model.LandPROpened {
		t.Fatalf("landing: %+v %v", out, err)
	}
	if f.cmds[0].Strategy != model.MergePR || f.cmds[0].PRTitle == "" {
		t.Fatalf("land payload: %+v", f.cmds[0])
	}
	d, _ := st.GetTask(ctx, "LD", mid.Key)
	if d.Task.Status != model.StatusBlocked || d.Task.WaitKind != model.WaitGHPR || d.Task.WaitTarget != "acme/w#5" {
		t.Fatalf("%s should wait on its PR: %+v", mid.Key, d.Task)
	}
	if d.Task.Resolution != summary || slices.ContainsFunc(d.Comments, func(c model.Comment) bool { return strings.Contains(c.Body, summary) }) {
		t.Fatalf("resolution %q, comments %+v", d.Task.Resolution, d.Comments)
	}
	if status(t, st, epic.Key) == model.StatusDone {
		t.Fatalf("%s done while its child waits on a PR", epic.Key)
	}

	// The PR merges: Middle completes, which closes Epic and lands it (another PR).
	if _, err := st.EvaluateWaits(ctx, "LD", false); err != nil {
		t.Fatal(err)
	}
	if status(t, st, mid.Key) != model.StatusDone || len(after) != 1 || after[0] != mid.Key {
		t.Fatalf("after PR 5: %s %v", status(t, st, mid.Key), after)
	}
	if len(f.cmds) != 2 || f.cmds[1].TaskKey != epic.Key {
		t.Fatalf("epic not landed after PR 5: %+v", f.cmds)
	}
	if d, _ := st.GetTask(ctx, "LD", epic.Key); d.Task.Status != model.StatusBlocked || d.Task.WaitTarget != "acme/w#6" {
		t.Fatalf("epic should wait on PR 6: %+v", d.Task)
	}
	if _, err := st.EvaluateWaits(ctx, "LD", false); err != nil {
		t.Fatal(err)
	}
	if status(t, st, epic.Key) != model.StatusDone {
		t.Fatalf("epic not done after PR 6")
	}
}
