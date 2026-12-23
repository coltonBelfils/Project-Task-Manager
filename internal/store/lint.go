package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ptm/internal/model"
)

// inheritedBlocks groups leaves blocked only by a dependency of an ancestor, one group per
// ancestor dependency, so an intended epic-level dependency is one lint line.
type inheritedBlocks struct {
	titleByKey map[string]string
	groups     map[string]*inheritedGroup
	order      []string
}

type inheritedGroup struct {
	via, viaTitle, dep string
	leaves             []string
}

func newInheritedBlocks(tasks []model.Task) *inheritedBlocks {
	c := &inheritedBlocks{titleByKey: make(map[string]string, len(tasks)), groups: map[string]*inheritedGroup{}}
	for _, t := range tasks {
		c.titleByKey[t.Key] = t.Title
	}
	return c
}

// add records t when every one of its blocking dependencies is inherited.
func (c *inheritedBlocks) add(t model.Task) {
	if !t.IsLeaf || len(t.BlockingDeps) == 0 {
		return
	}
	for _, b := range t.BlockingDeps {
		if !b.Inherited {
			return
		}
	}
	for _, b := range t.BlockingDeps {
		gk := b.ViaKey + "->" + b.Key
		g, ok := c.groups[gk]
		if !ok {
			g = &inheritedGroup{via: b.ViaKey, viaTitle: c.titleByKey[b.ViaKey], dep: b.Key}
			c.groups[gk] = g
			c.order = append(c.order, gk)
		}
		g.leaves = append(g.leaves, t.Key)
	}
}

// issues returns one INHERITED_BLOCK issue per group, in first-seen order.
func (c *inheritedBlocks) issues() []model.LintIssue {
	var issues []model.LintIssue
	for _, gk := range c.order {
		g := c.groups[gk]
		sample := g.leaves
		more := ""
		if len(sample) > 8 {
			more = fmt.Sprintf(" and %d more", len(sample)-8)
			sample = sample[:8]
		}
		issues = append(issues, model.LintIssue{
			Severity: "info",
			Code:     "INHERITED_BLOCK",
			TaskKey:  g.via,
			Title:    g.viaTitle,
			Message: fmt.Sprintf("%s depends on %s, so %d leaf task(s) under it are blocked only by where they sit: %s%s",
				g.via, g.dep, len(g.leaves), strings.Join(sample, ", "), more),
			Hint: fmt.Sprintf("Fine if intended. Otherwise move unrelated leaves out from under %s (ptm_update {task, parent}), or put the dependency on the specific subtasks that need %s. ptm_show {task, detail: \"full\"} shows the chain.", g.via, g.dep),
		})
	}
	return issues
}

// loadLintScopeTx loads the tasks Lint checks, with their effective states.
func loadLintScopeTx(ctx context.Context, tx *Tx, projectKey string, allProjects bool) ([]model.Task, error) {
	where := "WHERE" + ownedBy
	args := []any{tx.userID}
	if !allProjects {
		p, err := resolveProjectTx(ctx, tx, projectKey)
		if err != nil {
			return nil, err
		}
		where += " AND t.project_id = ?"
		args = append(args, p.ID)
	} else {
		where += " AND p.archived = 0"
	}
	tasks, err := queryTasksTx(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+where+` ORDER BY t.task_num ASC`, args...)
	if err != nil {
		return nil, err
	}
	if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
		return nil, err
	}
	return tasks, loadWaitChecksTx(ctx, tx, tasks)
}

// AbandonedClaimAfter is how long a started task may rest, with nobody known to work on it, before
// lint reports ABANDONED_CLAIM.
const AbandonedClaimAfter = 3 * 24 * time.Hour

// abandonedClaimsTx returns the last activity of those of tasks (with their effective states) that
// an agent started and forgot: in progress, so in no ready list, but held by no agent that is still
// on the team (PTM-902).
func abandonedClaimsTx(ctx context.Context, tx *Tx, tasks []model.Task, now time.Time) (map[int64]time.Time, error) {
	out := map[int64]time.Time{}
	for _, t := range tasks {
		if t.Status != model.StatusInProgress || !t.IsLeaf || t.OwnerRole != model.OwnerAgent || t.ClaimLive || t.ClaimedBy == userHolder {
			continue
		}
		var logged string // comments, among others, leave the task's updated_at alone
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(created_at), '') FROM activity_log WHERE project_id = ? AND task_id = ?`,
			t.ProjectID, t.ID).Scan(&logged); err != nil {
			return nil, err
		}
		var last time.Time
		for _, at := range []string{t.UpdatedAt, t.ClaimedLastActive, logged} {
			if ts, err := time.Parse(time.RFC3339Nano, at); err == nil && ts.After(last) {
				last = ts
			}
		}
		if now.Sub(last) > AbandonedClaimAfter {
			out[t.ID] = last
		}
	}
	return out, nil
}

// lintTask returns the issues of one open task.
func lintTask(t model.Task, now time.Time) []model.LintIssue {
	var issues []model.LintIssue
	// 0b. Externally blocked with no review date: easy to forget.
	if t.Status == model.StatusBlocked && t.ReviewAfter == "" {
		issues = append(issues, model.LintIssue{
			Severity: "info",
			Code:     "BLOCKED_NO_REVIEW_DATE",
			TaskKey:  t.Key,
			Title:    t.Title,
			Message:  fmt.Sprintf("Blocked (%s) with no review date, so nothing will bring it back up", t.BlockedReason),
			Hint:     fmt.Sprintf("Set one (ptm_update {task: %q, review_after: \"YYYY-MM-DD\"}), or replace the block with a dependency on the work it waits for.", t.Key),
		})
	}
	if t.Status == model.StatusBlocked && t.ReviewAfter != "" && t.ReviewAfter <= Today() {
		issues = append(issues, model.LintIssue{
			Severity: "warning",
			Code:     "BLOCK_DUE_FOR_REVIEW",
			TaskKey:  t.Key,
			Title:    t.Title,
			Message:  fmt.Sprintf("Review date %s has passed (blocked: %s)", t.ReviewAfter, t.BlockedReason),
			Hint:     fmt.Sprintf("Unblock it (ptm_update {task: %q, action: \"unblock\"}), push the date (ptm_update {task: %q, review_after: \"YYYY-MM-DD\"}), or cancel it.", t.Key, t.Key),
		})
	}
	// 0c. An external wait nobody can check: it would stay blocked in silence.
	if w := t.WaitCheck; w != nil && w.Failures >= waitFailuresToReport {
		issues = append(issues, model.LintIssue{
			Severity: "warning",
			Code:     "WAIT_UNCHECKED",
			TaskKey:  t.Key,
			Title:    t.Title,
			Message:  fmt.Sprintf("Its wait for %s %s could not be checked %d times in a row since %s: %s", t.WaitKind, t.WaitTarget, w.Failures, w.FailingSince, w.LastError),
			Hint:     "Check that gh is installed and logged in on a computer with ptm-link and that the target exists. To wait for something else, block it again with another wait_target.",
		})
	}

	// 1. Depending on a cancelled task.
	for _, b := range t.BlockingDeps {
		if !b.Inherited && b.Status == model.StatusCancelled {
			issues = append(issues, model.LintIssue{
				Severity: "warning",
				Code:     "DEPENDENCY_CANCELLED",
				TaskKey:  t.Key,
				Title:    t.Title,
				Message:  fmt.Sprintf("Depends on cancelled task %s (%s)", b.Key, b.Title),
				Hint:     fmt.Sprintf("Remove the dependency (ptm_update {task: %q, remove_deps: [%q]}) or reopen %s.", t.Key, b.Key, b.Key),
			})
		}
	}

	// 2. Active in_progress task flagged as needs_update.
	if t.Status == model.StatusInProgress && t.NeedsUpdate {
		issues = append(issues, model.LintIssue{
			Severity: "warning",
			Code:     "IN_PROGRESS_STALE",
			TaskKey:  t.Key,
			Title:    t.Title,
			Message:  fmt.Sprintf("Task is in_progress while flagged needs_update: %s", t.NeedsUpdateReason),
			Hint:     fmt.Sprintf("Review and refresh spec (ptm_update {task: %q, clear_stale: true}).", t.Key),
		})
	}

	// 3. Potentially non-atomic leaf task.
	if t.IsLeaf && (len(t.Description) > 800 || len(t.FileRefs) > 5) {
		issues = append(issues, model.LintIssue{
			Severity: "info",
			Code:     "POSSIBLE_NON_ATOMIC",
			TaskKey:  t.Key,
			Title:    t.Title,
			Message:  fmt.Sprintf("Leaf task has large scope (%d description chars, %d file refs)", len(t.Description), len(t.FileRefs)),
			Hint:     fmt.Sprintf("Consider breaking into smaller subtasks with ptm_add {split: %q, tasks}.", t.Key),
		})
	}

	// 3b. Small-model-eligible leaf missing worker scaffolding.
	if gaps := model.ReadinessGaps(t); len(gaps) > 0 {
		issues = append(issues, model.LintIssue{
			Severity: "info",
			Code:     "NOT_WORKER_READY",
			TaskKey:  t.Key,
			Title:    t.Title,
			Message:  fmt.Sprintf("%s leaf is not ready for a small worker model: missing %s", t.Difficulty, strings.Join(gaps, ", ")),
			Hint:     fmt.Sprintf("Add %s to %s (ptm_update), or raise its difficulty if it needs a stronger model.", model.ReadinessHint(gaps), t.Key),
		})
	}

	// 4. User decision/question missing details.
	if t.OwnerRole == model.OwnerUser && (t.Kind == model.KindDecision || t.Kind == model.KindQuestion) && strings.TrimSpace(t.Description) == "" {
		issues = append(issues, model.LintIssue{
			Severity: "info",
			Code:     "USER_DECISION_EMPTY_DESC",
			TaskKey:  t.Key,
			Title:    t.Title,
			Message:  "User decision/question has no description context or options",
			Hint:     fmt.Sprintf("Add options or context with ptm_update {task: %q, description} so the user can decide quickly.", t.Key),
		})
	}

	// 5. Ready agent work nobody has touched in a long time: the plan may have drifted.
	if t.EffectiveState == model.EffectiveReady && t.OwnerRole == model.OwnerAgent && t.IsLeaf {
		if ts, err := time.Parse(time.RFC3339Nano, t.UpdatedAt); err == nil && now.Sub(ts) > StaleReadyAfter {
			issues = append(issues, model.LintIssue{
				Severity: "info",
				Code:     "STALE_READY",
				TaskKey:  t.Key,
				Title:    t.Title,
				Message:  fmt.Sprintf("Ready task untouched for %d days; its plan may no longer match the code", int(now.Sub(ts).Hours()/24)),
				Hint:     "Check it against the code, then update it, flag it needs_update, or cancel it.",
			})
		}
	}

	// 6. Long-standing stale task (>7 days).
	if t.NeedsUpdate && t.NeedsUpdateAt != "" {
		if ts, err := time.Parse(time.RFC3339Nano, t.NeedsUpdateAt); err == nil {
			if now.Sub(ts) > 7*24*time.Hour {
				issues = append(issues, model.LintIssue{
					Severity: "warning",
					Code:     "STALE_OVER_7_DAYS",
					TaskKey:  t.Key,
					Title:    t.Title,
					Message:  "Task has been flagged needs_update for over 7 days",
					Hint:     fmt.Sprintf("Update or cancel %s.", t.Key),
				})
			}
		}
	}
	return issues
}

// Lint audits a project (or all projects) for structural or atomicity issues.
func (s *Store) Lint(ctx context.Context, projectKey string, allProjects bool) ([]model.LintIssue, error) {
	issues := []model.LintIssue{}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		tasks, err := loadLintScopeTx(ctx, tx, projectKey, allProjects)
		if err != nil {
			return err
		}

		scope := make([]int64, 0, len(tasks))
		for _, t := range tasks {
			scope = append(scope, t.ID)
		}
		if cycle, err := findAnyCycleTx(ctx, tx, scope); err != nil {
			return err
		} else if cycle != nil {
			issues = append(issues, model.LintIssue{
				Severity: "warning",
				Code:     "DEPENDENCY_CYCLE",
				TaskKey:  cycle[0],
				Message:  "Tasks wait on each other in a cycle: " + strings.Join(cycle, " -> "),
				Hint:     "Remove one dependency in the cycle with ptm_update {task, remove_deps}.",
			})
		}

		now := time.Now().UTC()
		abandoned, err := abandonedClaimsTx(ctx, tx, tasks, now)
		if err != nil {
			return err
		}
		inherited := newInheritedBlocks(tasks)
		for _, t := range tasks {
			if t.Status.IsTerminal() {
				continue
			}
			inherited.add(t)
			issues = append(issues, lintTask(t, now)...)
			if last, ok := abandoned[t.ID]; ok {
				issues = append(issues, model.LintIssue{
					Severity: "warning",
					Code:     "ABANDONED_CLAIM",
					TaskKey:  t.Key,
					Title:    t.Title,
					Message:  fmt.Sprintf("In progress, held by %s, who is not on the team, with no activity for %d days", t.ClaimedBy, int(now.Sub(last).Hours()/24)),
					Hint:     fmt.Sprintf("If nobody works on it, give it back with ptm_update {task: %q, action: \"release\"}; if it is finished, complete it.", t.Key),
				})
			}
		}
		issues = append(issues, inherited.issues()...)
		return nil
	})
	return issues, err
}
