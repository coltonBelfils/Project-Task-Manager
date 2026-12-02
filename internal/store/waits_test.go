package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
)

func TestSelfClearingWaitsDateAndGH(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "waits.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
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
