package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"ptm/internal/model"
)

func TestSelfClearingWaitsDateAndGH(t *testing.T) {
	conn := openTestDB(t, filepath.Join(t.TempDir(), "waits.db"))
	s := NewLocal(conn)
	ctx := context.Background()

	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "WT", Name: "Waits"}); err != nil {
		t.Fatal(err)
	}
	pastTask, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "WT", Title: "Past date"})
	if err != nil {
		t.Fatal(err)
	}
	futureTask, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "WT", Title: "Future date"})
	if err != nil {
		t.Fatal(err)
	}
	prTask, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "WT", Title: "Wait on PR"})
	if err != nil {
		t.Fatal(err)
	}
	runTask, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "WT", Title: "Wait on CI"})
	if err != nil {
		t.Fatal(err)
	}
	errTask, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "WT", Title: "Wait with error"})
	if err != nil {
		t.Fatal(err)
	}

	// Validation checks.
	if _, err := s.BlockTaskWithOptions(ctx, "WT", pastTask.Key, BlockOptions{WaitKind: "bogus", WaitTarget: "1"}, model.OwnerAgent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("expected validation error for bogus wait_kind, got %v", err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", pastTask.Key, BlockOptions{WaitKind: model.WaitGHPR}, model.OwnerAgent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("expected validation error for empty wait_target, got %v", err)
	}

	if _, err := s.BlockTaskWithOptions(ctx, "WT", pastTask.Key, BlockOptions{WaitKind: model.WaitDate, WaitTarget: "2020-01-01"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", futureTask.Key, BlockOptions{WaitKind: model.WaitDate, WaitTarget: "2099-01-01"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", prTask.Key, BlockOptions{WaitKind: model.WaitGHPR, WaitTarget: "owner/repo#42"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", runTask.Key, BlockOptions{WaitKind: model.WaitGHRun, WaitTarget: "999"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", errTask.Key, BlockOptions{WaitKind: model.WaitGHPR, WaitTarget: "404"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	// Initially simulate pending PR/CI and an error for #404 via LocalWaitChecker.RunGH.
	prMerged := false
	runPassed := false
	s.SetWaitChecker(LocalWaitChecker{
		RunGH: func(_ context.Context, args ...string) ([]byte, error) {
			if slices.Contains(args, "404") {
				return nil, errors.New("gh: network error")
			}
			if args[0] == "pr" {
				if prMerged {
					return []byte(`{"state":"MERGED","mergedAt":"2026-12-02T00:00:00Z"}`), nil
				}
				return []byte(`{"state":"OPEN","mergedAt":""}`), nil
			}
			if args[0] == "run" {
				if runPassed {
					return []byte(`{"status":"completed","conclusion":"success"}`), nil
				}
				return []byte(`{"status":"in_progress","conclusion":""}`), nil
			}
			return nil, errors.New("unexpected gh args")
		},
	})

	// First GetNext: only pastTask clears; futureTask, prTask, runTask, errTask stay blocked.
	next1, err := s.GetNext(ctx, "WT", false, 10)
	if err != nil {
		t.Fatalf("GetNext failed despite gh error: %v", err)
	}
	if len(next1.ReadyAgent) != 1 || next1.ReadyAgent[0].Key != pastTask.Key {
		t.Fatalf("expected only %s ready, got %+v", pastTask.Key, next1.ReadyAgent)
	}
	dPast, _ := s.GetTask(ctx, "WT", pastTask.Key)
	if dPast.Status != model.StatusTodo || dPast.WaitKind != "" || dPast.WaitTarget != "" || len(dPast.Comments) != 1 {
		t.Fatalf("expected cleared wait state + comment on %s, got %+v (comments=%+v)", pastTask.Key, dPast.Task, dPast.Comments)
	}

	// Now merge PR and pass CI run -> next GetNext clears both.
	prMerged = true
	runPassed = true
	next2, err := s.GetNext(ctx, "WT", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	var readyKeys []string
	for _, r := range next2.ReadyAgent {
		readyKeys = append(readyKeys, r.Key)
	}
	for _, want := range []string{pastTask.Key, prTask.Key, runTask.Key} {
		if !slices.Contains(readyKeys, want) {
			t.Fatalf("expected %s in ready keys %v", want, readyKeys)
		}
	}
	for _, stayed := range []string{futureTask.Key, errTask.Key} {
		if slices.Contains(readyKeys, stayed) {
			t.Fatalf("expected %s to stay blocked, got ready keys %v", stayed, readyKeys)
		}
	}

	// DateOnlyWaitChecker ignores gh waits.
	s.SetWaitChecker(DateOnlyWaitChecker{})
	cleared, err := s.EvaluateWaits(ctx, "WT", false)
	if err != nil || len(cleared) != 0 {
		t.Fatalf("DateOnlyWaitChecker should not clear gh waits or future dates, got cleared=%+v err=%v", cleared, err)
	}
}

func TestGHWaitTargetValidation(t *testing.T) {
	conn := openTestDB(t, filepath.Join(t.TempDir(), "waits_val.db"))
	s := NewLocal(conn)
	ctx := context.Background()

	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "WT", Name: "Waits"}); err != nil {
		t.Fatal(err)
	}
	task, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "WT", Title: "Validate target"})
	if err != nil {
		t.Fatal(err)
	}

	invalid := []string{
		"--web",
		"o/r#--help",
		"-1",
		"evil repo#1",
		"--repo/x#1",
		"-o/r#1",
		"onlyowner#1",
		"a/b/c#1",
		"owner/#1",
		"/repo#1",
		"owner/repo#",
		"#",
		"owner/repo #1",
		"owner/repo# 1",
		"./repo#1",
		"../repo#1",
		"owner/..#1",
		"123#456",
	}
	valid := []struct {
		raw  string
		want string
	}{
		{raw: "123", want: "123"},
		{raw: "#123", want: "123"},
		{raw: "owner/repo#123", want: "owner/repo#123"},
		{raw: "my-org/my.repo_1#42", want: "my-org/my.repo_1#42"},
		{raw: "org/.github#7", want: "org/.github#7"},
	}

	for _, kind := range []model.WaitKind{model.WaitGHPR, model.WaitGHRun} {
		for _, target := range invalid {
			_, err := s.BlockTaskWithOptions(ctx, "WT", task.Key, BlockOptions{
				WaitKind:   kind,
				WaitTarget: target,
			}, model.OwnerAgent, "")
			if appCode(err) != model.ErrCodeValidation {
				t.Fatalf("kind=%s target=%q: expected ErrCodeValidation, got %v", kind, target, err)
			}
		}
		for _, tc := range valid {
			got, err := s.BlockTaskWithOptions(ctx, "WT", task.Key, BlockOptions{
				WaitKind:   kind,
				WaitTarget: tc.raw,
			}, model.OwnerAgent, "")
			if err != nil {
				t.Fatalf("kind=%s target=%q: unexpected error: %v", kind, tc.raw, err)
			}
			if got.WaitKind != kind || got.WaitTarget != tc.want {
				t.Fatalf("kind=%s target=%q: got (%q, %q), want (%q, %q)", kind, tc.raw, got.WaitKind, got.WaitTarget, kind, tc.want)
			}
			if _, err := s.UnblockTask(ctx, "WT", task.Key, model.OwnerAgent, ""); err != nil {
				t.Fatalf("unblock %s: %v", task.Key, err)
			}
		}
	}
}

func TestCheckWaitRefusesInvalidStoredTargetWithoutRunningGH(t *testing.T) {
	ctx := context.Background()
	checker := LocalWaitChecker{
		RunGH: func(_ context.Context, args ...string) ([]byte, error) {
			t.Fatalf("gh must not be called, got args %v", args)
			return nil, nil
		},
	}

	invalid := []string{"--web", "o/r#--help", "-1", "evil repo#1", "--repo/x#1", ""}
	for _, kind := range []model.WaitKind{model.WaitGHPR, model.WaitGHRun} {
		for _, target := range invalid {
			cleared, _, err := checker.CheckWait(ctx, kind, target)
			if cleared || err == nil {
				t.Fatalf("CheckWait(%s, %q): got cleared=%v err=%v, want cleared=false non-nil err", kind, target, cleared, err)
			}
		}
	}

	// Simulate pre-fix invalid rows already stored in SQLite.
	conn := openTestDB(t, filepath.Join(t.TempDir(), "waits_stored.db"))
	s := NewLocal(conn)
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "WT", Name: "Waits"}); err != nil {
		t.Fatal(err)
	}
	t1, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "WT", Title: "Stored PR injection"})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "WT", Title: "Stored run injection"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE tasks SET status = 'blocked', wait_kind = 'gh_pr', wait_target = '--web' WHERE key = ?`, t1.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE tasks SET status = 'blocked', wait_kind = 'gh_run', wait_target = 'o/r#--help' WHERE key = ?`, t2.Key); err != nil {
		t.Fatal(err)
	}

	ghCalls := 0
	s.SetWaitChecker(LocalWaitChecker{
		RunGH: func(_ context.Context, args ...string) ([]byte, error) {
			ghCalls++
			return nil, errors.New("should not run gh")
		},
	})

	cleared, err := s.EvaluateWaits(ctx, "WT", false)
	if err != nil {
		t.Fatalf("EvaluateWaits failed: %v", err)
	}
	if len(cleared) != 0 {
		t.Fatalf("expected 0 cleared waits, got %+v", cleared)
	}
	if ghCalls != 0 {
		t.Fatalf("expected 0 gh invocations for invalid stored targets, got %d", ghCalls)
	}
	for _, key := range []string{t1.Key, t2.Key} {
		d, err := s.GetTask(ctx, "WT", key)
		if err != nil {
			t.Fatal(err)
		}
		if d.Status != model.StatusBlocked {
			t.Fatalf("expected %s to remain blocked, got %s", key, d.Status)
		}
	}
}
