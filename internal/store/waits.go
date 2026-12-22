package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"ptm/internal/model"
)

// WaitOutcome classifies the result of checking an external wait condition.
type WaitOutcome string

const (
	WaitPending WaitOutcome = ""        // condition has not reached a terminal state yet
	WaitCleared WaitOutcome = "cleared" // condition succeeded; unblock the task
	WaitFailed  WaitOutcome = "failed"  // terminal non-success; keep blocked, record once, surface for review
)

// WaitChecker evaluates whether a task's external wait condition has cleared or terminally failed.
type WaitChecker interface {
	CheckWait(ctx context.Context, kind model.WaitKind, target string) (outcome WaitOutcome, note string, err error)
}

// DateOnlyWaitChecker evaluates date waits and leaves GitHub waits untouched (for hosted servers without `gh`).
type DateOnlyWaitChecker struct{}

func (DateOnlyWaitChecker) CheckWait(_ context.Context, kind model.WaitKind, target string) (WaitOutcome, string, error) {
	if kind == model.WaitDate && target != "" && target <= Today() {
		return WaitCleared, fmt.Sprintf("Wait date %s reached", target), nil
	}
	return WaitPending, "", nil
}

// LocalWaitChecker evaluates date waits and queries GitHub PR / Actions run status via `gh`.
type LocalWaitChecker struct {
	RunGH func(ctx context.Context, args ...string) ([]byte, error)
}

func (c LocalWaitChecker) CheckWait(ctx context.Context, kind model.WaitKind, target string) (WaitOutcome, string, error) {
	switch kind {
	case model.WaitDate:
		return DateOnlyWaitChecker{}.CheckWait(ctx, kind, target)
	case model.WaitGHPR:
		args, err := model.GHWaitArgs(kind, target)
		if err != nil {
			return WaitPending, "", err
		}
		out, err := c.execGH(ctx, args...)
		if err != nil {
			return WaitPending, "", err
		}
		var res struct {
			State    string `json:"state"`
			MergedAt string `json:"mergedAt"`
		}
		if err := json.Unmarshal(out, &res); err != nil {
			return WaitPending, "", err
		}
		if strings.EqualFold(strings.TrimSpace(res.State), "MERGED") || strings.TrimSpace(res.MergedAt) != "" {
			return WaitCleared, fmt.Sprintf("GitHub PR %s merged", target), nil
		}
		if strings.EqualFold(strings.TrimSpace(res.State), "CLOSED") {
			return WaitFailed, fmt.Sprintf("GitHub PR %s closed without merging", target), nil
		}
		return WaitPending, "", nil
	case model.WaitGHRun:
		args, err := model.GHWaitArgs(kind, target)
		if err != nil {
			return WaitPending, "", err
		}
		out, err := c.execGH(ctx, args...)
		if err != nil {
			return WaitPending, "", err
		}
		var res struct {
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		}
		if err := json.Unmarshal(out, &res); err != nil {
			return WaitPending, "", err
		}
		if strings.EqualFold(strings.TrimSpace(res.Status), "completed") {
			if strings.EqualFold(strings.TrimSpace(res.Conclusion), "success") {
				return WaitCleared, fmt.Sprintf("GitHub Actions run %s passed", target), nil
			}
			conclusion := strings.ToLower(strings.TrimSpace(res.Conclusion))
			if conclusion == "" {
				return WaitFailed, fmt.Sprintf("GitHub Actions run %s completed without success", target), nil
			}
			return WaitFailed, fmt.Sprintf("GitHub Actions run %s completed with conclusion %s", target, conclusion), nil
		}
		return WaitPending, "", nil
	default:
		return WaitPending, "", nil
	}
}

func (c LocalWaitChecker) execGH(ctx context.Context, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if c.RunGH != nil {
		return c.RunGH(runCtx, args...)
	}
	return exec.CommandContext(runCtx, "gh", args...).Output()
}

// ParseGHTarget splits and strictly validates a GitHub PR/run wait target; see model.ParseGHTarget.
func ParseGHTarget(target string) (repo, id string, ok bool) {
	return model.ParseGHTarget(target)
}

func normalizeWait(kind model.WaitKind, target string) (model.WaitKind, string, error) {
	k := model.WaitKind(strings.ToLower(strings.TrimSpace(string(kind))))
	t := strings.TrimSpace(target)
	if k == "" {
		if t != "" {
			return "", "", model.NewAppError(model.ErrCodeValidation, "wait_target requires wait_kind", "Pass wait_kind: date, gh_pr or gh_run.")
		}
		return "", "", nil
	}
	if !k.Valid() {
		return "", "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid wait_kind %q", kind), "Valid wait_kind values: date, gh_pr, gh_run.")
	}
	if t == "" {
		return "", "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("wait_kind %q requires wait_target", k), "Provide YYYY-MM-DD for date, PR number (or owner/repo#num) for gh_pr, or run id for gh_run.")
	}
	switch k {
	case model.WaitDate:
		norm, err := NormalizeReviewDate(t)
		if err != nil {
			return "", "", err
		}
		return k, norm, nil
	case model.WaitGHPR, model.WaitGHRun:
		repo, id, ok := ParseGHTarget(t)
		if !ok {
			return "", "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid %s target %q", k, target), "Use a numeric ID or owner/repo#<id>.")
		}
		if repo != "" {
			return k, repo + "#" + id, nil
		}
		return k, id, nil
	}
	return k, t, nil
}

func defaultWaitReason(kind model.WaitKind, target string) string {
	switch kind {
	case model.WaitDate:
		return fmt.Sprintf("Waiting until %s", target)
	case model.WaitGHPR:
		return fmt.Sprintf("Waiting for GitHub PR %s to merge", target)
	case model.WaitGHRun:
		return fmt.Sprintf("Waiting for GitHub Actions run %s to pass", target)
	default:
		return ""
	}
}

func failedWaitReason(existing string, kind model.WaitKind, target, note string) string {
	cur := strings.TrimSpace(existing)
	if cur == "" || cur == note || cur == defaultWaitReason(kind, target) {
		return note
	}
	return fmt.Sprintf("%s (was: %s)", note, cur)
}

// SetAfterWaitDone sets f to be told of each task EvaluateWaits completes because its wait
// cleared, such as a task whose pull request merged: the hosted server lands the parent
// branches it closed (PTM-534).
func (s *Store) SetAfterWaitDone(f func(project, task string)) {
	s.afterWaitDone = f
}

// SetWaitChecker overrides the WaitChecker used by EvaluateWaits (e.g. DateOnlyWaitChecker for hosted servers or mocks in tests).
func (s *Store) SetWaitChecker(c WaitChecker) {
	s.waitChecker = c
}

// waitCandidate is a blocked task with an active self-clearing wait.
type waitCandidate struct {
	id            int64
	projectID     int64
	key           string
	title         string
	blockedReason string
	reviewAfter   string
	waitKind      model.WaitKind
	waitTarget    string
	waitThen      string
	projectKey    string
	resolution    string
}

// waitResolution is a candidate whose wait cleared or failed, with the note to record.
type waitResolution struct {
	waitCandidate
	outcome WaitOutcome
	note    string
}

// loadWaitCandidatesTx lists the blocked tasks with an active wait in scope. Archived
// projects are skipped.
func loadWaitCandidatesTx(ctx context.Context, tx *Tx, projectKey string, allProjects bool) ([]waitCandidate, error) {
	var candidates []waitCandidate
	where := []string{ownedBy, "t.status = 'blocked'", "t.wait_kind != ''"}
	args := []any{tx.userID}
	if !allProjects {
		if strings.TrimSpace(projectKey) == "" {
			return nil, nil
		}
		p, err := resolveProjectTx(ctx, tx, projectKey)
		if err != nil {
			return nil, err
		}
		if p.Archived {
			return nil, nil // archived projects are read-only: their waits stay as they are
		}
		where = append(where, "t.project_id = ?")
		args = append(args, p.ID)
	} else {
		where = append(where, "p.archived = 0")
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT t.id, t.project_id, t.key, t.title, t.blocked_reason, t.review_after, t.wait_kind, t.wait_target,
		       t.wait_then, p.key, t.resolution
		FROM tasks t
		JOIN projects p ON p.id = t.project_id
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY t.id ASC
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c waitCandidate
		var wk string
		if err := rows.Scan(&c.id, &c.projectID, &c.key, &c.title, &c.blockedReason, &c.reviewAfter, &wk, &c.waitTarget,
			&c.waitThen, &c.projectKey, &c.resolution); err != nil {
			return nil, err
		}
		c.waitKind = model.WaitKind(wk)
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}

// checkWaits asks checker about each candidate and keeps those that cleared or failed.
// Checker errors (offline, missing `gh`, rate limits) leave the wait as it is.
func checkWaits(ctx context.Context, checker WaitChecker, candidates []waitCandidate) []waitResolution {
	var toApply []waitResolution
	for _, c := range candidates {
		outcome, note, err := checker.CheckWait(ctx, c.waitKind, c.waitTarget)
		if err != nil {
			continue
		}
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
			continue
		}
		toApply = append(toApply, waitResolution{waitCandidate: c, outcome: outcome, note: note})
	}
	return toApply
}

// applyClearedWaitTx unblocks a task whose wait cleared. It reports false when the task
// changed since it was read (no longer blocked on that wait).
func applyClearedWaitTx(ctx context.Context, tx *Tx, c waitResolution, now string) (bool, error) {
	res, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET status = 'todo', blocked_reason = '', review_after = '', wait_kind = '', wait_target = '', wait_then = '',
		    version = version + 1, updated_at = ?
		WHERE id = ? AND status = 'blocked' AND wait_kind = ? AND wait_target = ?
	`, now, c.id, string(c.waitKind), c.waitTarget)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	if _, _, err := maybeAutoCompleteTaskTx(ctx, tx, c.id, string(model.OwnerAgent), "ptm-wait"); err != nil {
		return false, err
	}
	if err := restoreAfterUnblockTx(ctx, tx, c.id, string(model.OwnerAgent), "ptm-wait"); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO task_comments(task_id, author_role, author_name, body, created_at)
		VALUES (?, 'agent', 'ptm-wait', ?, ?)
	`, c.id, c.note, now); err != nil {
		return false, err
	}
	if err := logActivityTx(ctx, tx, c.projectID, &c.id, string(model.OwnerAgent), "ptm-wait", "wait_cleared", map[string]any{
		"key":         c.key,
		"wait_kind":   c.waitKind,
		"wait_target": c.waitTarget,
		"note":        c.note,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// applyFailedWaitTx keeps a task whose wait failed blocked, says why in its reason, and
// brings its review date forward to today.
func applyFailedWaitTx(ctx context.Context, tx *Tx, c waitResolution, now, today string) error {
	newReason := failedWaitReason(c.blockedReason, c.waitKind, c.waitTarget, c.note)
	reviewAfter := today
	if c.reviewAfter != "" && c.reviewAfter < today {
		reviewAfter = c.reviewAfter
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET blocked_reason = ?,
		    review_after = CASE WHEN review_after = '' OR review_after > ? THEN ? ELSE review_after END,
		    wait_kind = '', wait_target = '', wait_then = '',
		    version = version + 1, updated_at = ?
		WHERE id = ? AND status = 'blocked' AND wait_kind = ? AND wait_target = ?
	`, newReason, today, today, now, c.id, string(c.waitKind), c.waitTarget)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO task_comments(task_id, author_role, author_name, body, created_at)
		VALUES (?, 'agent', 'ptm-wait', ?, ?)
	`, c.id, c.note, now); err != nil {
		return err
	}
	if err := logActivityTx(ctx, tx, c.projectID, &c.id, string(model.OwnerAgent), "ptm-wait", "wait_failed", map[string]any{
		"key":          c.key,
		"wait_kind":    c.waitKind,
		"wait_target":  c.waitTarget,
		"note":         c.note,
		"review_after": reviewAfter,
	}); err != nil {
		return err
	}
	return nil
}

// completeClearedWaitTx completes a task whose cleared wait had wait_then done: the work is in
// (for a gh_pr wait set by git_merge's PR mode, the merged PR is the work landing). Completion
// runs the normal done path (parents, dependents, staleness). A task that may not be completed
// now (an open child, unfinished dependency) stays unblocked and says why; any other error
// undoes the clearing too, so the next evaluation tries both again (PTM-924). It reports
// whether the task is done.
func (s *Store) completeClearedWaitTx(ctx context.Context, tx *Tx, c waitResolution) (bool, error) {
	var status model.Status
	if err := tx.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id = ?`, c.id).Scan(&status); err != nil {
		return false, err
	}
	if status == model.StatusDone {
		return true, nil // a parent whose children were all done completes with the unblock
	}
	resolution := strings.TrimSpace(c.resolution)
	if resolution == "" {
		resolution = c.note
	} else if !strings.Contains(resolution, c.note) {
		resolution += "\n\n" + c.note + "."
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT complete_wait`); err != nil {
		return false, err
	}
	txCtx := context.WithValue(asSystem(ctx), sharedTxKey{}, tx)
	_, refused := s.CompleteTask(txCtx, c.projectKey, c.key, resolution, false, false, true, model.OwnerAgent, "ptm-wait")
	var app *model.AppError
	if refused != nil && !errors.As(refused, &app) {
		return false, refused
	}
	if refused != nil {
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO complete_wait`); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `RELEASE complete_wait`); err != nil {
		return false, err
	}
	if refused == nil {
		return true, nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_comments(task_id, author_role, author_name, body, created_at)
		VALUES (?, 'agent', 'ptm-wait', ?, ?)
	`, c.id, "Could not mark the task done after the wait cleared: "+refused.Error(), nowUTC())
	return false, err
}

// applyWait records what became of one wait, in one transaction. It reports whether the wait
// cleared, and whether that completed its task.
func (s *Store) applyWait(ctx context.Context, c waitResolution) (cleared, done bool, err error) {
	err = s.withTx(ctx, func(tx *Tx) error {
		if c.outcome == WaitFailed {
			return applyFailedWaitTx(ctx, tx, c, nowUTC(), Today())
		}
		var err error
		if cleared, err = applyClearedWaitTx(ctx, tx, c, nowUTC()); err != nil || !cleared || c.waitThen != model.WaitThenDone {
			return err
		}
		done, err = s.completeClearedWaitTx(ctx, tx, c)
		return err
	})
	if err != nil {
		return false, false, fmt.Errorf("wait of %s: %w", c.key, err)
	}
	return cleared, done, nil
}

// EvaluateWaits checks active self-clearing waits in scope, unblocking any whose condition cleared
// and surfacing any whose wait reached a terminal non-success state (e.g., closed PR, failed CI run).
// Checker errors (e.g. offline, missing `gh`, rate limits) are skipped without failing the caller.
// A wait that could not be recorded stays for the next evaluation and does not hold up the others.
func (s *Store) EvaluateWaits(ctx context.Context, projectKey string, allProjects bool) ([]model.ClearedWait, error) {
	checker := s.waitChecker
	if checker == nil {
		checker = LocalWaitChecker{}
	}

	var candidates []waitCandidate
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		candidates, err = loadWaitCandidatesTx(ctx, tx, projectKey, allProjects)
		return err
	})
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	var clearedOut []model.ClearedWait
	var errs []error
	for _, c := range checkWaits(ctx, checker, candidates) {
		cleared, done, err := s.applyWait(ctx, c)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !cleared {
			continue
		}
		clearedOut = append(clearedOut, model.ClearedWait{
			Key:        c.key,
			Title:      c.title,
			WaitKind:   c.waitKind,
			WaitTarget: c.waitTarget,
			Note:       c.note,
		})
		if done && s.afterWaitDone != nil {
			s.afterWaitDone(c.projectKey, c.key)
		}
	}
	return clearedOut, errors.Join(errs...)
}

// AwaitPullRequest blocks a task until its pull request merges, then ptm completes it
// (PTM-472): the git_merge PR strategy opened repo#number for the task's branch. A non-empty
// resolution is stored now, so the completion later has it. Calling it again for the same PR
// (review fixes pushed) keeps the task waiting on it.
func (s *Store) AwaitPullRequest(ctx context.Context, project, task, repo string, number int, url, resolution string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	if strings.TrimSpace(repo) == "" || number <= 0 {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, "a pull request needs owner/repo and a number", "")
	}
	reason := fmt.Sprintf("Waiting for pull request %s to merge; ptm marks the task done when it does", strings.TrimSpace(url))
	if strings.TrimSpace(url) == "" {
		reason = fmt.Sprintf("Waiting for pull request %s#%d to merge; ptm marks the task done when it does", repo, number)
	}
	var out model.Task
	err := s.RunInTx(ctx, func(ctx context.Context) error {
		if r := strings.TrimSpace(resolution); r != "" {
			if _, err := s.UpdateTask(ctx, project, task, UpdateTaskInput{Resolution: &r, ActorRole: actorRole, ActorName: actorName}); err != nil {
				return err
			}
		}
		var err error
		out, err = s.BlockTaskWithOptions(ctx, project, task, BlockOptions{
			Reason:     reason,
			WaitKind:   model.WaitGHPR,
			WaitTarget: fmt.Sprintf("%s#%d", strings.TrimSpace(repo), number),
			WaitThen:   model.WaitThenDone,
		}, actorRole, actorName)
		return err
	})
	if err != nil {
		return model.Task{}, err
	}
	return out, nil
}
