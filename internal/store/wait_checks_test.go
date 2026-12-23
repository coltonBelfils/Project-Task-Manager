package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ptm/internal/model"
)

// checkFunc is a WaitChecker from a function.
type checkFunc func(ctx context.Context, target string) (WaitOutcome, string, error)

func (f checkFunc) CheckWait(ctx context.Context, _ model.WaitKind, target string) (WaitOutcome, string, error) {
	return f(ctx, target)
}

func waitOn(t *testing.T, s *Store, ctx context.Context, kind model.WaitKind, target string) string {
	t.Helper()
	tk := add(t, s, ctx, CreateTaskInput{Title: "Waits on " + target})
	if _, err := s.BlockTaskWithOptions(ctx, "", tk.Key, BlockOptions{WaitKind: kind, WaitTarget: target}, agent, ""); err != nil {
		t.Fatal(err)
	}
	return tk.Key
}

func waitCheckOf(t *testing.T, s *Store, key string) *model.WaitCheck {
	t.Helper()
	d, err := s.GetTask(t.Context(), "", key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.GetContext(t.Context(), "", key)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%+v", d.WaitCheck) != fmt.Sprintf("%+v", c.Task.WaitCheck) && (d.WaitCheck == nil || c.Task.WaitCheck == nil || *d.WaitCheck != *c.Task.WaitCheck) {
		t.Fatalf("task %+v, context %+v", d.WaitCheck, c.Task.WaitCheck)
	}
	return d.WaitCheck
}

// aMinuteLater makes the recorded checks a minute older.
func aMinuteLater(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE wait_checks SET checked_at = ?`, time.Now().UTC().Add(-61*time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
}

func lintCodes(t *testing.T, s *Store, code string) (out []model.LintIssue) {
	t.Helper()
	issues, err := s.Lint(t.Context(), "RV", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range issues {
		if i.Code == code {
			out = append(out, i)
		}
	}
	return out
}

func TestAWaitThatCannotBeCheckedShows(t *testing.T) {
	s, ctx := setupProject(t)
	key := waitOn(t, s, ctx, model.WaitGHPR, "o/r#1")
	broken, asked := true, 0
	s.SetWaitChecker(checkFunc(func(context.Context, string) (WaitOutcome, string, error) {
		asked++
		if broken {
			return WaitPending, "", errors.New("gh: not logged in; token=" + "ghp_" + "0123456789abcdefghijklmnopqrstuvwxyzAB")
		}
		return WaitPending, "", nil
	}))
	if waitCheckOf(t, s, key) != nil {
		t.Fatal("a check before any was made")
	}
	next := func() {
		t.Helper()
		if _, err := s.GetNext(ctx, "RV", false, 5); err != nil {
			t.Fatal(err)
		}
	}
	next()
	c := waitCheckOf(t, s, key)
	if c == nil || !strings.HasPrefix(c.LastError, "gh: not logged in") || c.Failures != 1 || c.LastCheckedAt == "" || c.FailingSince == "" {
		t.Fatalf("after one failure: %+v", c)
	}
	if strings.Contains(c.LastError, "ghp_") {
		t.Fatalf("a credential was stored: %s", c.LastError)
	}

	// Within the minute nothing is asked again.
	next()
	if asked != 1 {
		t.Fatalf("asked %d times within a minute", asked)
	}

	// Lint speaks up once it keeps failing.
	since := c.FailingSince
	for range 2 {
		if got := lintCodes(t, s, "WAIT_UNCHECKED"); len(got) != 0 {
			t.Fatalf("too early: %+v", got)
		}
		aMinuteLater(t, s)
		next()
	}
	if c = waitCheckOf(t, s, key); c.Failures != 3 || c.FailingSince != since {
		t.Fatalf("after three failures: %+v, want failing since %s", c, since)
	}
	got := lintCodes(t, s, "WAIT_UNCHECKED")
	if len(got) != 1 || got[0].TaskKey != key || !strings.Contains(got[0].Message, "o/r#1") || !strings.Contains(got[0].Message, "not logged in") {
		t.Fatalf("lint: %+v", got)
	}

	// A check that works again clears it.
	broken = false
	aMinuteLater(t, s)
	next()
	if c = waitCheckOf(t, s, key); c == nil || c.LastError != "" || c.Failures != 0 || c.FailingSince != "" || c.LastCheckedAt == "" {
		t.Fatalf("after a success: %+v", c)
	}
	if got := lintCodes(t, s, "WAIT_UNCHECKED"); len(got) != 0 {
		t.Fatalf("lint after a success: %+v", got)
	}
}

// A new wait of the same task starts afresh.
func TestAWaitCheckBelongsToItsWait(t *testing.T) {
	s, ctx := setupProject(t)
	key := waitOn(t, s, ctx, model.WaitGHPR, "1")
	s.SetWaitChecker(checkFunc(func(context.Context, string) (WaitOutcome, string, error) { return WaitPending, "", errors.New("no") }))
	if _, err := s.EvaluateWaits(ctx, "RV", false); err != nil || waitCheckOf(t, s, key) == nil {
		t.Fatalf("%v", err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "", key, BlockOptions{WaitKind: model.WaitGHPR, WaitTarget: "2"}, agent, ""); err != nil {
		t.Fatal(err)
	}
	if c := waitCheckOf(t, s, key); c != nil {
		t.Fatalf("another target kept %+v", c)
	}
	if _, err := s.EvaluateWaits(ctx, "RV", false); err != nil || waitCheckOf(t, s, key) == nil {
		t.Fatalf("%v", err)
	}
	if _, err := s.UnblockTask(ctx, "", key, agent, ""); err != nil {
		t.Fatal(err)
	}
	if c := waitCheckOf(t, s, key); c != nil {
		t.Fatalf("unblocked, but %+v", c)
	}
}

func TestSlowWaitChecksShareOneDeadline(t *testing.T) {
	s, ctx := setupProject(t)
	var keys []string
	for i := range 10 {
		keys = append(keys, waitOn(t, s, ctx, model.WaitGHPR, fmt.Sprint(i+1)))
	}
	dated := waitOn(t, s, ctx, model.WaitDate, "2020-01-01")
	var now, most atomic.Int32
	release := make(chan struct{})
	defer close(release)
	s.waitDeadline = 300 * time.Millisecond
	s.SetWaitChecker(checkFunc(func(_ context.Context, target string) (WaitOutcome, string, error) {
		if target == "2020-01-01" {
			return WaitCleared, "", nil
		}
		n := now.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		<-release // not even a cancelled context stops this one
		return WaitCleared, "", nil
	}))
	began := time.Now()
	if _, err := s.GetNext(ctx, "RV", false, 5); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("ptm_next took %s", took)
	}
	if most.Load() != waitParallel {
		t.Fatalf("%d checks at once, want %d", most.Load(), waitParallel)
	}
	if d, err := s.GetTask(ctx, "", dated); err != nil || d.Status != model.StatusTodo {
		t.Fatalf("the date wait was held up: %+v %v", d.Task, err)
	}
	timedOut, never := 0, 0
	for _, k := range keys {
		switch c := waitCheckOf(t, s, k); {
		case c == nil:
			never++
		case strings.Contains(c.LastError, "no answer within"):
			timedOut++
		default:
			t.Fatalf("%s: %+v", k, c)
		}
	}
	if timedOut != waitParallel || never != 10-waitParallel {
		t.Fatalf("%d timed out, %d not reached", timedOut, never)
	}

	// The ones not reached go first next time.
	asked := map[string]bool{}
	s.SetWaitChecker(checkFunc(func(_ context.Context, target string) (WaitOutcome, string, error) {
		return WaitPending, "", nil
	}))
	aMinuteLater(t, s)
	cs, err := loadWaits(s, ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs[:10-waitParallel] {
		asked[c.key] = true
	}
	for _, k := range keys[:waitParallel] {
		if asked[k] {
			t.Fatalf("%s goes before a wait never checked: %v", k, asked)
		}
	}
}

func loadWaits(s *Store, ctx context.Context) (out []waitCandidate, err error) {
	err = s.withReadTx(ctx, func(tx *Tx) error {
		out, err = loadWaitCandidatesTx(ctx, tx, "RV", false)
		return err
	})
	return out, err
}

// Nobody to ask is an error worth showing, but asking again costs nothing.
func TestAWaitWithNobodyToAskIsRetriedAtOnce(t *testing.T) {
	s, ctx := setupProject(t)
	key := waitOn(t, s, ctx, model.WaitGHRun, "7")
	linked := false
	s.SetWaitChecker(checkFunc(func(context.Context, string) (WaitOutcome, string, error) {
		if !linked {
			return WaitPending, "", fmt.Errorf("no ptm-link is connected%w", ErrWaitNobodyToAsk)
		}
		return WaitCleared, "", nil
	}))
	for range 5 {
		if _, err := s.EvaluateWaits(ctx, "RV", false); err != nil {
			t.Fatal(err)
		}
	}
	if c := waitCheckOf(t, s, key); c == nil || c.LastError != "no ptm-link is connected" || c.Failures != 1 {
		t.Fatalf("%+v", c) // five calls in a minute are one failure
	}
	linked = true
	if got, err := s.EvaluateWaits(ctx, "RV", false); err != nil || len(got) != 1 {
		t.Fatalf("after connecting: %+v %v", got, err)
	}
}

// The web server cannot check GitHub waits: it leaves alone what the MCP server recorded.
func TestDateOnlyCheckerRecordsNothing(t *testing.T) {
	s, ctx := setupProject(t)
	key := waitOn(t, s, ctx, model.WaitGHPR, "1")
	s.SetWaitChecker(checkFunc(func(context.Context, string) (WaitOutcome, string, error) {
		return WaitPending, "", errors.New("no gh")
	}))
	if _, err := s.EvaluateWaits(ctx, "RV", false); err != nil {
		t.Fatal(err)
	}
	aMinuteLater(t, s)
	before := *waitCheckOf(t, s, key)
	s.SetWaitChecker(DateOnlyWaitChecker{})
	if _, err := s.EvaluateWaits(ctx, "RV", false); err != nil {
		t.Fatal(err)
	}
	if after := *waitCheckOf(t, s, key); after != before {
		t.Fatalf("%+v, was %+v", after, before)
	}
}

// A caller that went away says nothing about the wait.
func TestACancelledCallerRecordsNoFailure(t *testing.T) {
	s, ctx := setupProject(t)
	key := waitOn(t, s, ctx, model.WaitGHPR, "1")
	callCtx, cancel := context.WithCancel(ctx)
	s.SetWaitChecker(checkFunc(func(ctx context.Context, _ string) (WaitOutcome, string, error) {
		cancel()
		<-ctx.Done()
		return WaitPending, "", ctx.Err()
	}))
	_, _ = s.EvaluateWaits(callCtx, "RV", false)
	if c := waitCheckOf(t, s, key); c != nil {
		t.Fatalf("%+v", c)
	}
}

// gh writes why it failed to stderr; "exit status 1" alone says nothing.
func TestLocalCheckerReportsWhatGHSaid(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho 'GraphQL: Could not resolve to a PullRequest' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, _, err := (LocalWaitChecker{}).CheckWait(t.Context(), model.WaitGHPR, "o/r#1"); err == nil || !strings.Contains(err.Error(), "Could not resolve to a PullRequest") {
		t.Fatalf("%v", err)
	}
}

// A wait changed while its old target was being checked keeps nothing of that check.
func TestACheckOfAWaitThatChangedMeanwhileIsDropped(t *testing.T) {
	s, ctx := setupProject(t)
	key := waitOn(t, s, ctx, model.WaitGHPR, "o/r#1")
	s.SetWaitChecker(checkFunc(func(context.Context, string) (WaitOutcome, string, error) {
		if _, err := s.db.Exec(`UPDATE tasks SET wait_target = 'o/r#2' WHERE wait_target = 'o/r#1'`); err != nil {
			t.Error(err)
		}
		return WaitPending, "", errors.New("no such pull request")
	}))
	if _, err := s.EvaluateWaits(ctx, "RV", false); err != nil {
		t.Fatal(err)
	}
	if c := waitCheckOf(t, s, key); c != nil {
		t.Fatalf("the check of o/r#1 is shown for o/r#2: %+v", c)
	}
}
