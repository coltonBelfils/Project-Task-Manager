package store

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"ptm/internal/model"
)

var (
	ghWaitIDRe   = regexp.MustCompile(`^[0-9]+$`)
	ghWaitRepoRe = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*/[A-Za-z0-9_.-]+$`)
)

// WaitChecker evaluates whether a task's external wait condition has cleared.
type WaitChecker interface {
	CheckWait(ctx context.Context, kind model.WaitKind, target string) (cleared bool, note string, err error)
}

// DateOnlyWaitChecker evaluates date waits and leaves GitHub waits untouched (for hosted servers without `gh`).
type DateOnlyWaitChecker struct{}

func (DateOnlyWaitChecker) CheckWait(_ context.Context, kind model.WaitKind, target string) (bool, string, error) {
	if kind == model.WaitDate && target != "" && target <= Today() {
		return true, fmt.Sprintf("Wait date %s reached", target), nil
	}
	return false, "", nil
}

// LocalWaitChecker evaluates date waits and queries GitHub PR / Actions run status via `gh`.
type LocalWaitChecker struct {
	RunGH func(ctx context.Context, args ...string) ([]byte, error)
}

func (c LocalWaitChecker) CheckWait(ctx context.Context, kind model.WaitKind, target string) (bool, string, error) {
	switch kind {
	case model.WaitDate:
		return DateOnlyWaitChecker{}.CheckWait(ctx, kind, target)
	case model.WaitGHPR:
		repo, num, ok := ParseGHTarget(target)
		if !ok {
			return false, "", fmt.Errorf("invalid gh_pr target %q", target)
		}
		args := []string{"pr", "view", num}
		if repo != "" {
			args = append(args, "--repo", repo)
		}
		args = append(args, "--json", "state,mergedAt")
		out, err := c.execGH(ctx, args...)
		if err != nil {
			return false, "", err
		}
		var res struct {
			State    string `json:"state"`
			MergedAt string `json:"mergedAt"`
		}
		if err := json.Unmarshal(out, &res); err != nil {
			return false, "", err
		}
		if strings.EqualFold(res.State, "MERGED") || strings.TrimSpace(res.MergedAt) != "" {
			return true, fmt.Sprintf("GitHub PR %s merged", target), nil
		}
		return false, "", nil
	case model.WaitGHRun:
		repo, runID, ok := ParseGHTarget(target)
		if !ok {
			return false, "", fmt.Errorf("invalid gh_run target %q", target)
		}
		args := []string{"run", "view", runID}
		if repo != "" {
			args = append(args, "--repo", repo)
		}
		args = append(args, "--json", "status,conclusion")
		out, err := c.execGH(ctx, args...)
		if err != nil {
			return false, "", err
		}
		var res struct {
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		}
		if err := json.Unmarshal(out, &res); err != nil {
			return false, "", err
		}
		if strings.EqualFold(res.Status, "completed") && strings.EqualFold(res.Conclusion, "success") {
			return true, fmt.Sprintf("GitHub Actions run %s passed", target), nil
		}
		return false, "", nil
	default:
		return false, "", nil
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

// ParseGHTarget splits and strictly validates a GitHub PR/run wait target
// ("<num>", "#<num>", or "<owner>/<repo>#<num>") so neither argument can inject flags into `gh`.
func ParseGHTarget(target string) (repo, id string, ok bool) {
	t := strings.TrimSpace(target)
	if t == "" {
		return "", "", false
	}
	if idx := strings.IndexByte(t, '#'); idx >= 0 {
		repo = t[:idx]
		id = t[idx+1:]
	} else {
		id = t
	}
	if !ghWaitIDRe.MatchString(id) {
		return "", "", false
	}
	if repo != "" {
		if !ghWaitRepoRe.MatchString(repo) {
			return "", "", false
		}
		owner, name, _ := strings.Cut(repo, "/")
		if owner == "." || owner == ".." || name == "." || name == ".." {
			return "", "", false
		}
	}
	return repo, id, true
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

// SetWaitChecker overrides the WaitChecker used by EvaluateWaits (e.g. DateOnlyWaitChecker for hosted servers or mocks in tests).
func (s *Store) SetWaitChecker(c WaitChecker) {
	s.waitChecker = c
}

// EvaluateWaits checks active self-clearing waits in scope and unblocks any whose condition is met.
// Checker errors (e.g. offline, missing `gh`, rate limits) are skipped without failing the caller.
func (s *Store) EvaluateWaits(ctx context.Context, projectKey string, allProjects bool) ([]model.ClearedWait, error) {
	checker := s.waitChecker
	if checker == nil {
		checker = LocalWaitChecker{}
	}

	type waitCandidate struct {
		id         int64
		projectID  int64
		key        string
		title      string
		waitKind   model.WaitKind
		waitTarget string
	}
	var candidates []waitCandidate

	err := s.withReadTx(ctx, func(tx *Tx) error {
		where := []string{ownedBy, "t.status = 'blocked'", "t.wait_kind != ''"}
		args := []any{tx.userID}
		if !allProjects {
			if strings.TrimSpace(projectKey) == "" {
				return nil
			}
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			if p.Archived {
				return nil // archived projects are read-only: their waits stay as they are
			}
			where = append(where, "t.project_id = ?")
			args = append(args, p.ID)
		} else {
			where = append(where, "p.archived = 0")
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT t.id, t.project_id, t.key, t.title, t.wait_kind, t.wait_target
			FROM tasks t
			JOIN projects p ON p.id = t.project_id
			WHERE `+strings.Join(where, " AND ")+`
			ORDER BY t.id ASC
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c waitCandidate
			var wk string
			if err := rows.Scan(&c.id, &c.projectID, &c.key, &c.title, &wk, &c.waitTarget); err != nil {
				return err
			}
			c.waitKind = model.WaitKind(wk)
			candidates = append(candidates, c)
		}
		return rows.Err()
	})
	if err != nil || len(candidates) == 0 {
		return nil, err
	}

	type clearedCandidate struct {
		waitCandidate
		note string
	}
	var readyToClear []clearedCandidate
	for _, c := range candidates {
		cleared, note, err := checker.CheckWait(ctx, c.waitKind, c.waitTarget)
		if err != nil || !cleared {
			continue
		}
		if strings.TrimSpace(note) == "" {
			note = fmt.Sprintf("Wait cleared (%s: %s)", c.waitKind, c.waitTarget)
		}
		readyToClear = append(readyToClear, clearedCandidate{waitCandidate: c, note: note})
	}
	if len(readyToClear) == 0 {
		return nil, nil
	}

	var clearedOut []model.ClearedWait
	err = s.withTx(ctx, func(tx *Tx) error {
		now := nowUTC()
		for _, c := range readyToClear {
			res, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET status = 'todo', blocked_reason = '', review_after = '', wait_kind = '', wait_target = '',
				    version = version + 1, updated_at = ?
				WHERE id = ? AND status = 'blocked' AND wait_kind = ? AND wait_target = ?
			`, now, c.id, string(c.waitKind), c.waitTarget)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			if n == 0 {
				continue
			}
			if _, _, err := maybeAutoCompleteTaskTx(ctx, tx, c.id, string(model.OwnerAgent), "ptm-wait"); err != nil {
				return err
			}
			if err := restoreAfterUnblockTx(ctx, tx, c.id, string(model.OwnerAgent), "ptm-wait"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO task_comments(task_id, author_role, author_name, body, created_at)
				VALUES (?, 'agent', 'ptm-wait', ?, ?)
			`, c.id, c.note, now); err != nil {
				return err
			}
			if err := logActivityTx(ctx, tx, c.projectID, &c.id, string(model.OwnerAgent), "ptm-wait", "wait_cleared", map[string]any{
				"key":         c.key,
				"wait_kind":   c.waitKind,
				"wait_target": c.waitTarget,
				"note":        c.note,
			}); err != nil {
				return err
			}
			clearedOut = append(clearedOut, model.ClearedWait{
				Key:        c.key,
				Title:      c.title,
				WaitKind:   c.waitKind,
				WaitTarget: c.waitTarget,
				Note:       c.note,
			})
		}
		return nil
	})
	return clearedOut, err
}
