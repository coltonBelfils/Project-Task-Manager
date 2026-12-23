package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"ptm/internal/model"
	"ptm/internal/redact"
)

// Errors a WaitChecker wraps or returns to say why it has no answer. Any other error is a failed
// check: it is shown with the task and not repeated for waitRecheck.
var (
	// ErrWaitNotMine: this checker does not look at such waits; another one does.
	ErrWaitNotMine = errors.New("not checked here")
	// ErrWaitNobodyToAsk marks an error that cost nothing to find out, so the next evaluation
	// tries again. Its own text is empty; wrap it at the end of a message.
	ErrWaitNobodyToAsk = errors.New("")
)

const (
	waitParallel         = 4   // GitHub checks at once
	waitFailuresToReport = 3   // failed checks in a row before lint reports a wait
	waitErrorBytes       = 300 // of a checker's error
)

// checkWaits asks checker about the candidates and returns those that cleared or failed. Date
// waits come first and cost nothing. GitHub waits checked in the last waitRecheck are left out;
// the others run a few at a time, and together they may take waitDeadline: a check without an
// answer by then counts as failed, and the ones not begun go first next time.
func (s *Store) checkWaits(ctx context.Context, checker WaitChecker, candidates []waitCandidate) ([]waitResolution, error) {
	var out []waitResolution
	var external []waitCandidate
	recent := time.Now().UTC().Add(-s.waitRecheck)
	for _, c := range candidates {
		if c.waitKind == model.WaitDate {
			if outcome, note, err := checker.CheckWait(ctx, c.waitKind, c.waitTarget); err == nil {
				out = appendResolution(out, c, outcome, note)
			}
			continue
		}
		if at, err := time.Parse(time.RFC3339Nano, c.checkedAt); err == nil && c.asked && at.After(recent) {
			continue
		}
		external = append(external, c)
	}
	if len(external) == 0 {
		return out, nil
	}

	type answer struct {
		i       int
		outcome WaitOutcome
		note    string
		err     error
	}
	checkCtx, cancel := context.WithTimeout(ctx, s.waitDeadline)
	defer cancel()
	// Buffered: a check that ignores its context may still answer when nobody listens any more.
	answers := make(chan answer, len(external))
	var mu sync.Mutex
	begun := 0
	take := func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if begun == len(external) || checkCtx.Err() != nil {
			return 0, false
		}
		begun++
		return begun - 1, true
	}
	for range min(waitParallel, len(external)) {
		go func() {
			for i, ok := take(); ok; i, ok = take() {
				c := external[i]
				outcome, note, err := checker.CheckWait(checkCtx, c.waitKind, c.waitTarget)
				answers <- answer{i, outcome, note, err}
			}
		}()
	}
	got := make([]*answer, len(external))
collect:
	for range external {
		select {
		case a := <-answers:
			got[a.i] = &a
			continue
		case <-checkCtx.Done():
		}
		for { // what arrived together with the deadline still counts
			select {
			case a := <-answers:
				got[a.i] = &a
			default:
				break collect
			}
		}
	}
	if ctx.Err() != nil {
		return out, ctx.Err() // the caller is gone; that says nothing about the waits
	}
	mu.Lock()
	n := begun
	mu.Unlock()

	var checks []checkedWait
	for i, c := range external[:n] {
		a := got[i]
		switch {
		case a == nil || errors.Is(a.err, context.DeadlineExceeded):
			checks = append(checks, checkedWait{c, fmt.Errorf("no answer within %s", s.waitDeadline)})
		case errors.Is(a.err, ErrWaitNotMine):
		case a.err != nil:
			checks = append(checks, checkedWait{c, a.err})
		default:
			before := len(out)
			if out = appendResolution(out, c, a.outcome, a.note); len(out) == before {
				checks = append(checks, checkedWait{c, nil})
			}
		}
	}
	return out, s.recordWaitChecks(ctx, checks)
}

func appendResolution(out []waitResolution, c waitCandidate, outcome WaitOutcome, note string) []waitResolution {
	note = strings.TrimSpace(note)
	switch outcome {
	case WaitCleared:
		if note == "" {
			note = fmt.Sprintf("Wait cleared (%s: %s)", c.waitKind, c.waitTarget)
		}
	case WaitFailed:
		if note == "" {
			note = fmt.Sprintf("Wait ended without clearing (%s: %s)", c.waitKind, c.waitTarget)
		}
	default:
		return out
	}
	return append(out, waitResolution{waitCandidate: c, outcome: outcome, note: note})
}

// checkedWait is a wait still pending after a check, with what went wrong, if anything did.
type checkedWait struct {
	waitCandidate
	err error
}

// recordWaitChecks stores how the checks went. Failures are counted once per waitRecheck, so
// a busy session does not make one outage look like many.
func (s *Store) recordWaitChecks(ctx context.Context, checks []checkedWait) error {
	if len(checks) == 0 {
		return nil
	}
	return s.withTx(ctx, func(tx *Tx) error {
		now := nowUTC()
		recent := time.Now().UTC().Add(-s.waitRecheck)
		for _, c := range checks {
			msg, asked := "", true
			if c.err != nil {
				msg, asked = clipBytes(strings.TrimSpace(redact.Text(c.err.Error())), waitErrorBytes), !errors.Is(c.err, ErrWaitNobodyToAsk)
			}
			if at, err := time.Parse(time.RFC3339Nano, c.checkedAt); err == nil && !asked && !c.asked && at.After(recent) {
				continue
			}
			// The task may have stopped waiting, or wait for something else, by now.
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO wait_checks(task_id, checked_at, asked, error, failures, failing_since)
				SELECT id, ?1, ?2, ?3, ?3 != '', CASE WHEN ?3 != '' THEN ?1 ELSE '' END FROM tasks
				WHERE id = ?4 AND status = 'blocked' AND wait_kind = ?5 AND wait_target = ?6
				ON CONFLICT(task_id) DO UPDATE SET checked_at = ?1, asked = ?2, error = ?3,
					failures = CASE WHEN ?3 != '' THEN failures + 1 ELSE 0 END,
					failing_since = CASE WHEN ?3 = '' THEN '' WHEN failing_since = '' THEN ?1 ELSE failing_since END`,
				now, asked, msg, c.id, string(c.waitKind), c.waitTarget); err != nil {
				return err
			}
		}
		return nil
	})
}

// loadWaitChecksTx fills WaitCheck of the tasks that wait for something on GitHub.
func loadWaitChecksTx(ctx context.Context, tx *Tx, tasks []model.Task) error {
	at := map[int64]int{}
	var ids []int64
	for i, t := range tasks {
		if t.Status == model.StatusBlocked && t.WaitKind != "" && t.WaitKind != model.WaitDate {
			at[t.ID] = i
			ids = append(ids, t.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT task_id, checked_at, error, failures, failing_since FROM wait_checks
		WHERE task_id IN (SELECT value FROM json_each(?))`, idList(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var c model.WaitCheck
		if err := rows.Scan(&id, &c.LastCheckedAt, &c.LastError, &c.Failures, &c.FailingSince); err != nil {
			return err
		}
		tasks[at[id]].WaitCheck = &c
	}
	return rows.Err()
}
