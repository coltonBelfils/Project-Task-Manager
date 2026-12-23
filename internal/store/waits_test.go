package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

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

	// Now merge PR and pass CI run -> GetNext clears both when the checks are due again.
	aMinuteLater(t, s)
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
			outcome, _, err := checker.CheckWait(ctx, kind, target)
			if outcome != WaitPending || err == nil {
				t.Fatalf("CheckWait(%s, %q): got outcome=%q err=%v, want WaitPending + non-nil err", kind, target, outcome, err)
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

func TestGHWaitTerminalFailureSurfacesForReview(t *testing.T) {
	conn := openTestDB(t, filepath.Join(t.TempDir(), "waits_fail.db"))
	s := NewLocal(conn)
	ctx := context.Background()

	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "WT", Name: "Waits"}); err != nil {
		t.Fatal(err)
	}
	mustCreate := func(title string) model.Task {
		t.Helper()
		tk, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "WT", Title: title})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}

	closedPR := mustCreate("Closed PR default reason")
	closedCustomPR := mustCreate("Closed PR custom reason")
	failedRun := mustCreate("Failed Actions run")
	cancelledRun := mustCreate("Cancelled Actions run")
	mergedPR := mustCreate("Merged PR")
	closedButMergedPR := mustCreate("Closed+merged payload PR")
	passedRun := mustCreate("Passed Actions run")
	inProgPR := mustCreate("In-progress closed PR")

	if _, err := s.StartTask(ctx, "WT", inProgPR.Key, false, model.OwnerAgent, "agent"); err != nil {
		t.Fatal(err)
	}

	if _, err := s.BlockTaskWithOptions(ctx, "WT", closedPR.Key, BlockOptions{WaitKind: model.WaitGHPR, WaitTarget: "owner/repo#42"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", closedCustomPR.Key, BlockOptions{
		Reason:      "Upstream fix needed",
		ReviewAfter: "2099-01-01",
		WaitKind:    model.WaitGHPR,
		WaitTarget:  "owner/repo#43",
	}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", failedRun.Key, BlockOptions{WaitKind: model.WaitGHRun, WaitTarget: "999"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", cancelledRun.Key, BlockOptions{WaitKind: model.WaitGHRun, WaitTarget: "1000"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", mergedPR.Key, BlockOptions{WaitKind: model.WaitGHPR, WaitTarget: "owner/repo#44"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", closedButMergedPR.Key, BlockOptions{WaitKind: model.WaitGHPR, WaitTarget: "owner/repo#45"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", passedRun.Key, BlockOptions{WaitKind: model.WaitGHRun, WaitTarget: "1001"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", inProgPR.Key, BlockOptions{WaitKind: model.WaitGHPR, WaitTarget: "owner/repo#46"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	var ghMu sync.Mutex // waits are checked a few at a time
	ghCalls := map[string]int{}
	s.SetWaitChecker(LocalWaitChecker{
		RunGH: func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) < 3 {
				return nil, errors.New("unexpected gh args")
			}
			id := args[2]
			ghMu.Lock()
			ghCalls[id]++
			ghMu.Unlock()
			switch args[0] {
			case "pr":
				switch id {
				case "42", "43", "46", "47":
					return []byte(`{"state":"CLOSED","mergedAt":""}`), nil
				case "44", "48":
					return []byte(`{"state":"MERGED","mergedAt":"2026-12-02T00:00:00Z"}`), nil
				case "45":
					return []byte(`{"state":"CLOSED","mergedAt":"2026-12-02T00:00:00Z"}`), nil
				}
			case "run":
				switch id {
				case "999":
					return []byte(`{"status":"completed","conclusion":"failure"}`), nil
				case "1000":
					return []byte(`{"status":"completed","conclusion":"cancelled"}`), nil
				case "1001":
					return []byte(`{"status":"completed","conclusion":"success"}`), nil
				}
			}
			return nil, errors.New("unexpected gh target")
		},
	})

	today := Today()
	next1, err := s.GetNext(ctx, "WT", false, 20)
	if err != nil {
		t.Fatal(err)
	}

	var readyKeys []string
	for _, r := range next1.ReadyAgent {
		readyKeys = append(readyKeys, r.Key)
	}
	for _, want := range []string{mergedPR.Key, closedButMergedPR.Key, passedRun.Key} {
		if !slices.Contains(readyKeys, want) {
			t.Fatalf("expected %s in ready keys %v", want, readyKeys)
		}
	}
	for _, notReady := range []string{closedPR.Key, closedCustomPR.Key, failedRun.Key, cancelledRun.Key, inProgPR.Key} {
		if slices.Contains(readyKeys, notReady) {
			t.Fatalf("expected %s to stay out of ready keys %v", notReady, readyKeys)
		}
	}

	var dueKeys []string
	for _, d := range next1.DueForReview {
		dueKeys = append(dueKeys, d.Key)
	}
	failedKeys := []string{closedPR.Key, closedCustomPR.Key, failedRun.Key, cancelledRun.Key, inProgPR.Key}
	for _, want := range failedKeys {
		if !slices.Contains(dueKeys, want) {
			t.Fatalf("expected %s in due_for_review %v", want, dueKeys)
		}
	}
	if next1.Summary == nil || next1.Summary.DueForReview != len(failedKeys) {
		t.Fatalf("expected Summary.DueForReview=%d, got %+v", len(failedKeys), next1.Summary)
	}

	wantReasons := map[string]string{
		closedPR.Key:       "GitHub PR owner/repo#42 closed without merging",
		closedCustomPR.Key: "GitHub PR owner/repo#43 closed without merging (was: Upstream fix needed)",
		failedRun.Key:      "GitHub Actions run 999 completed with conclusion failure",
		cancelledRun.Key:   "GitHub Actions run 1000 completed with conclusion cancelled",
		inProgPR.Key:       "GitHub PR owner/repo#46 closed without merging",
	}
	for key, wantReason := range wantReasons {
		d, err := s.GetTask(ctx, "WT", key)
		if err != nil {
			t.Fatal(err)
		}
		if d.Status != model.StatusBlocked {
			t.Fatalf("%s: expected blocked, got %s", key, d.Status)
		}
		if d.WaitKind != "" || d.WaitTarget != "" {
			t.Fatalf("%s: expected cleared wait_kind/wait_target, got (%q, %q)", key, d.WaitKind, d.WaitTarget)
		}
		if d.BlockedReason != wantReason {
			t.Fatalf("%s: got blocked_reason=%q, want %q", key, d.BlockedReason, wantReason)
		}
		if d.ReviewAfter != today {
			t.Fatalf("%s: got review_after=%q, want %q", key, d.ReviewAfter, today)
		}
		if len(d.Comments) != 1 || d.Comments[0].AuthorName != "ptm-wait" {
			t.Fatalf("%s: expected 1 ptm-wait comment, got %+v", key, d.Comments)
		}
	}

	// Repeated evaluations do not re-run gh or add duplicate comments.
	if cleared, err := s.EvaluateWaits(ctx, "WT", false); err != nil || len(cleared) != 0 {
		t.Fatalf("expected 0 cleared waits on repeat, got %+v err=%v", cleared, err)
	}
	if _, err := s.GetNext(ctx, "WT", false, 20); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"42", "43", "44", "45", "46", "999", "1000", "1001"} {
		if ghCalls[id] != 1 {
			t.Fatalf("expected 1 gh call for id %s, got %d", id, ghCalls[id])
		}
	}
	for _, key := range failedKeys {
		d, err := s.GetTask(ctx, "WT", key)
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Comments) != 1 {
			t.Fatalf("%s: expected 1 comment after repeated evaluations, got %d", key, len(d.Comments))
		}
	}

	// Direct EvaluateWaits returns only cleared waits in ClearedWait slice (never failed waits).
	directFail := mustCreate("Direct eval fail")
	directMerge := mustCreate("Direct eval merge")
	if _, err := s.BlockTaskWithOptions(ctx, "WT", directFail.Key, BlockOptions{WaitKind: model.WaitGHPR, WaitTarget: "owner/repo#47"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "WT", directMerge.Key, BlockOptions{WaitKind: model.WaitGHPR, WaitTarget: "owner/repo#48"}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	directCleared, err := s.EvaluateWaits(ctx, "WT", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(directCleared) != 1 || directCleared[0].Key != directMerge.Key {
		t.Fatalf("expected only %s in EvaluateWaits return, got %+v", directMerge.Key, directCleared)
	}

	// Manual unblock of a previously in_progress task still restores in_progress.
	unblocked, err := s.UnblockTask(ctx, "WT", inProgPR.Key, model.OwnerAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	if unblocked.Status != model.StatusInProgress {
		t.Fatalf("expected %s to restore to in_progress after manual unblock, got %s", inProgPR.Key, unblocked.Status)
	}

	// Pushing review_after into the future removes the task from due_for_review and stays future.
	future := "2099-01-01"
	if _, err := s.UpdateTask(ctx, "WT", closedPR.Key, UpdateTaskInput{ReviewAfter: &future}); err != nil {
		t.Fatal(err)
	}
	next3, err := s.GetNext(ctx, "WT", false, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range next3.DueForReview {
		if d.Key == closedPR.Key {
			t.Fatalf("expected %s to leave due_for_review after pushing review_after", closedPR.Key)
		}
	}
	dClosed, err := s.GetTask(ctx, "WT", closedPR.Key)
	if err != nil {
		t.Fatal(err)
	}
	if dClosed.ReviewAfter != future {
		t.Fatalf("expected %s review_after to remain %s, got %s", closedPR.Key, future, dClosed.ReviewAfter)
	}
}

// A self-clearing wait that restores an in_progress task gives it back to the agent that
// held it when it was blocked, not to an unnamed holder (PTM-501).
func TestWaitRestoreKeepsAgentClaim(t *testing.T) {
	s, ctx := setupProject(t)
	agent := model.OwnerAgent
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "falcon", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	tk := add(t, s, ctx, CreateTaskInput{Title: "wait on CI"})
	actx := WithAgent(ctx, "falcon")
	if _, err := s.StartTask(actx, "RV", tk.Key, false, agent, "falcon"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(actx, "RV", tk.Key, BlockOptions{WaitKind: model.WaitDate, WaitTarget: "2020-01-01"}, agent, "falcon"); err != nil {
		t.Fatal(err)
	}
	// The wait clears outside any agent's call.
	s.SetWaitChecker(DateOnlyWaitChecker{})
	cleared, err := s.EvaluateWaits(ctx, "RV", false)
	if err != nil || len(cleared) != 1 {
		t.Fatalf("expected one cleared wait, got %+v err=%v", cleared, err)
	}
	d, err := s.GetTask(ctx, "RV", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != model.StatusInProgress || d.ClaimedBy != "falcon" {
		t.Fatalf("want in_progress claimed by falcon, got status=%s claimed_by=%q", d.Status, d.ClaimedBy)
	}
}

func TestDateUTCIgnoresServerZone(t *testing.T) {
	// 23:30 on Jan 14 in New York is already Jan 15 in UTC; 00:30 on Jan 15 in Tokyo is
	// still Jan 14 in UTC.
	ny := time.FixedZone("EST", -5*3600)
	tokyo := time.FixedZone("JST", 9*3600)
	if got := dateUTC(time.Date(2027, 1, 14, 23, 30, 0, 0, ny)); got != "2027-01-15" {
		t.Fatalf("New York evening: got %s", got)
	}
	if got := dateUTC(time.Date(2027, 1, 15, 0, 30, 0, 0, tokyo)); got != "2027-01-14" {
		t.Fatalf("Tokyo morning: got %s", got)
	}
}

// PTM-849: a task that leaves its wait by hand keeps nothing of it, or a later wait would
// complete the task when it was only meant to unblock it.
func TestLeavingAWaitByHandClearsAllOfIt(t *testing.T) {
	for name, leave := range map[string]func(s *Store, parent, key string) error{
		"complete": func(s *Store, parent, key string) error {
			_, err := s.db.Exec(`UPDATE tasks SET status = 'todo' WHERE key = ?`, key) // left by an old version
			if err == nil {
				_, err = s.CompleteTask(t.Context(), "", key, "x", false, false, false, agent, "")
			}
			return err
		},
		"complete_children": func(s *Store, parent, key string) error {
			_, err := s.db.Exec(`UPDATE tasks SET status = 'todo' WHERE key = ?`, key)
			if err == nil {
				_, err = s.CompleteTask(t.Context(), "", parent, "x", false, true, false, agent, "")
			}
			return err
		},
		"unblock": func(s *Store, parent, key string) error {
			_, err := s.UnblockTask(t.Context(), "", key, agent, "")
			return err
		},
		"cancel": func(s *Store, parent, key string) error {
			_, _, err := s.CancelTask(t.Context(), "", key, "x", false, agent, "")
			return err
		},
		"cancel the parent": func(s *Store, parent, key string) error {
			_, _, err := s.CancelTask(t.Context(), "", parent, "x", false, agent, "")
			return err
		},
		"reopen": func(s *Store, parent, key string) error {
			_, err := s.db.Exec(`UPDATE tasks SET status = 'done' WHERE key = ?`, key)
			if err == nil {
				_, err = s.ReopenTask(t.Context(), "", key, agent, "")
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, ctx := setupProject(t)
			parent := add(t, s, ctx, CreateTaskInput{Title: "Parent"})
			tk := add(t, s, ctx, CreateTaskInput{Title: "Child", ParentRef: parent.Key})
			if _, err := s.AwaitPullRequest(ctx, "", tk.Key, "o/r", 1, "", "x", agent, ""); err != nil {
				t.Fatal(err)
			}
			if err := leave(s, parent.Key, tk.Key); err != nil {
				t.Fatal(err)
			}
			var kind, target, then string
			if err := s.db.QueryRow(`SELECT wait_kind, wait_target, wait_then FROM tasks WHERE key = ?`, tk.Key).Scan(&kind, &target, &then); err != nil {
				t.Fatal(err)
			}
			if kind != "" || target != "" || then != "" {
				t.Fatalf("left behind: kind %q target %q then %q", kind, target, then)
			}
		})
	}
}

// PTM-850: a pull request the task cannot wait for leaves the task as it was.
func TestAwaitPullRequestChangesNothingWhenItIsRefused(t *testing.T) {
	s, ctx := setupProject(t)
	tk := add(t, s, ctx, CreateTaskInput{Title: "One"})
	completeWith(t, s, tk.Key, "Shipped")
	if _, err := s.AwaitPullRequest(ctx, "", tk.Key, "o/r", 1, "", "Something else", agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("err = %v", err)
	}
	if got := status(t, s, ctx, tk.Key); got.Resolution != "Shipped" {
		t.Fatalf("resolution = %q", got.Resolution)
	}
}

// PTM-851: a block says why.
func TestBlockNeedsAReason(t *testing.T) {
	s, ctx := setupProject(t)
	tk := add(t, s, ctx, CreateTaskInput{Title: "One"})
	if _, err := s.BlockTaskWithOptions(ctx, "", tk.Key, BlockOptions{Reason: "  "}, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("err = %v", err)
	}
	if got := status(t, s, ctx, tk.Key); got.Status != model.StatusTodo {
		t.Fatalf("status = %s", got.Status)
	}
}
