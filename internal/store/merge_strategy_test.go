package store

import (
	"context"
	"path/filepath"
	"testing"

	"ptm/internal/model"
)

func TestMergeStrategySetting(t *testing.T) {
	s, ctx := setupProject(t)
	if got, err := s.MergeStrategy(ctx, "RV"); err != nil || got != model.MergeDirect {
		t.Fatalf("default merge strategy = %q, %v; want direct", got, err)
	}
	pr, direct, bad := "PR", "direct", "squash"
	if err := s.SetTeamSettings(ctx, "RV", nil, nil, &pr, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	st, err := s.TeamStatus(ctx, "RV")
	if err != nil || st.MergeStrategy != model.MergePR || !st.GitFlow {
		t.Fatalf("after setting pr: %+v err=%v", st, err)
	}
	if err := s.SetTeamSettings(ctx, "RV", nil, nil, &bad, model.OwnerUser, ""); err == nil {
		t.Fatal("an unknown merge strategy should be refused")
	}
	if got, _ := s.MergeStrategy(ctx, "RV"); got != model.MergePR {
		t.Fatalf("refused change should keep pr, got %q", got)
	}
	yes := true
	if err := s.SetTeamSettings(ctx, "RV", &yes, nil, nil, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.MergeStrategy(ctx, "RV"); got != model.MergePR {
		t.Fatalf("changing wake_paused should keep merge strategy pr, got %q", got)
	}
	if err := s.SetTeamSettings(ctx, "RV", nil, nil, &direct, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.MergeStrategy(ctx, "RV"); got != model.MergeDirect {
		t.Fatalf("want direct, got %q", got)
	}
}

type fixedWaits map[string]WaitOutcome

func (f fixedWaits) CheckWait(_ context.Context, kind model.WaitKind, target string) (WaitOutcome, string, error) {
	o, ok := f[target]
	if !ok {
		return WaitPending, "", nil
	}
	return o, "GitHub PR " + target + " " + string(o), nil
}

func TestWaitThenDoneCompletesTaskWhenPRMerges(t *testing.T) {
	conn := openTestDB(t, filepath.Join(t.TempDir(), "wait_then.db"))
	s := NewLocal(conn)
	ctx := context.Background()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "WT", Name: "Waits"}); err != nil {
		t.Fatal(err)
	}
	mk := func(title string) model.Task {
		t.Helper()
		tk, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "WT", Title: title})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	merged, closed, plain, noRes := mk("merged PR"), mk("closed PR"), mk("plain wait"), mk("no resolution")
	dependent, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "WT", Title: "after merged", DependsOn: []string{merged.Key}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTask(ctx, "WT", merged.Key, false, model.OwnerAgent, "agent"); err != nil {
		t.Fatal(err)
	}
	res := "Added the thing in x.go; tests pass."
	if _, err := s.UpdateTask(ctx, "WT", merged.Key, UpdateTaskInput{Resolution: &res, ActorRole: model.OwnerAgent, ActorName: "agent"}); err != nil {
		t.Fatal(err)
	}
	block := func(tk model.Task, target, then string) {
		t.Helper()
		if _, err := s.BlockTaskWithOptions(ctx, "WT", tk.Key, BlockOptions{WaitKind: model.WaitGHPR, WaitTarget: target, WaitThen: then}, model.OwnerAgent, "agent"); err != nil {
			t.Fatal(err)
		}
	}
	block(merged, "o/r#1", model.WaitThenDone)
	block(closed, "o/r#2", model.WaitThenDone)
	block(plain, "o/r#3", "")
	block(noRes, "o/r#4", model.WaitThenDone)
	if _, err := s.BlockTaskWithOptions(ctx, "WT", plain.Key, BlockOptions{Reason: "x", WaitThen: "done"}, model.OwnerAgent, ""); err == nil {
		t.Fatal("wait_then without a wait_kind should be refused")
	}

	s.SetWaitChecker(fixedWaits{"o/r#1": WaitCleared, "o/r#2": WaitFailed, "o/r#3": WaitCleared, "o/r#4": WaitCleared})
	if _, err := s.EvaluateWaits(ctx, "WT", false); err != nil {
		t.Fatal(err)
	}
	get := func(tk model.Task) model.Task {
		t.Helper()
		d, err := s.GetTask(ctx, "WT", tk.Key)
		if err != nil {
			t.Fatal(err)
		}
		return d.Task
	}
	if g := get(merged); g.Status != model.StatusDone || g.Resolution != res+"\n\nGitHub PR o/r#1 cleared." {
		t.Fatalf("merged PR task: status %s resolution %q", g.Status, g.Resolution)
	}
	if g := get(noRes); g.Status != model.StatusDone || g.Resolution != "GitHub PR o/r#4 cleared" {
		t.Fatalf("no-resolution task: status %s resolution %q", g.Status, g.Resolution)
	}
	if g := get(plain); g.Status != model.StatusTodo {
		t.Fatalf("plain wait should only unblock, got %s", g.Status)
	}
	if g := get(closed); g.Status != model.StatusBlocked || g.WaitKind != "" {
		t.Fatalf("closed PR should stay blocked for review with its wait cleared: %+v", g)
	}
	var then string
	if err := s.db.QueryRowContext(ctx, `SELECT wait_then FROM tasks WHERE id = ?`, closed.ID).Scan(&then); err != nil || then != "" {
		t.Fatalf("closed PR wait_then = %q, %v; want cleared", then, err)
	}
	if g := get(dependent); g.EffectiveState != model.EffectiveReady {
		t.Fatalf("dependent of the merged task should be ready, got %s", g.EffectiveState)
	}
}
