package store

import (
	"context"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// Completion-triggered staleness: a rule says "when task W is done, flag task T (and its open
// subtasks) needs_update". Rules stay in place, so they fire again if W is reopened and redone.

// RuleInput describes a rule to add. Adding a rule for an existing pair replaces its settings.
type RuleInput struct {
	WhenRef           string
	Reason            string
	IncludeDone       bool
	CascadeDependents bool
}

const ruleSelect = `
	SELECT r.id, w.id, w.key, w.title, w.status, t.id, t.key, t.title, t.status,
	       r.reason, r.include_done, r.cascade_dependents, r.created_at
	FROM task_invalidation_rules r
	JOIN tasks w ON w.id = r.when_task_id
	JOIN tasks t ON t.id = r.target_task_id
	JOIN projects p ON p.id = t.project_id
`

func queryRulesTx(ctx context.Context, tx *Tx, where string, args ...any) ([]model.InvalidationRule, error) {
	rows, err := tx.QueryContext(ctx, ruleSelect+where+` ORDER BY r.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.InvalidationRule{}
	for rows.Next() {
		var r model.InvalidationRule
		if err := rows.Scan(&r.ID, &r.WhenTaskID, &r.WhenKey, &r.WhenTitle, &r.WhenStatus,
			&r.TargetTaskID, &r.TargetKey, &r.TargetTitle, &r.TargetStatus,
			&r.Reason, &r.IncludeDone, &r.CascadeDependents, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// loadRulesForTaskTx returns the rules that flag the task, and the rules it triggers.
func loadRulesForTaskTx(ctx context.Context, tx *Tx, taskID int64) (staleWhen, makesStale []model.InvalidationRule, err error) {
	if staleWhen, err = queryRulesTx(ctx, tx, `WHERE r.target_task_id = ?`, taskID); err != nil {
		return nil, nil, err
	}
	makesStale, err = queryRulesTx(ctx, tx, `WHERE r.when_task_id = ?`, taskID)
	return staleWhen, makesStale, err
}

// AddInvalidationRule makes targetRef go needs_update when in.WhenRef is completed.
func (s *Store) AddInvalidationRule(ctx context.Context, projectKey, targetRef string, in RuleInput, actorRole model.OwnerRole, actorName string) (model.InvalidationRule, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var out model.InvalidationRule
	err := s.withTx(ctx, func(tx *Tx) error {
		target, err := resolveWritableTaskTx(ctx, tx, projectKey, targetRef)
		if err != nil {
			return err
		}
		when, err := resolveTaskTx(ctx, tx, projectKey, in.WhenRef)
		if err != nil {
			return err
		}
		if when.ID == target.ID {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s cannot make itself stale", target.Key), "")
		}
		if when.Status.IsTerminal() {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is already %s, so the rule would not fire", when.Key, when.Status),
				fmt.Sprintf("Flag %s now with ptm_update {task: %q, flag_stale: \"what changed\"} if its plan is out of date.", target.Key, target.Key))
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_invalidation_rules(when_task_id, target_task_id, reason, include_done, cascade_dependents, created_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(when_task_id, target_task_id) DO UPDATE SET
			  reason = excluded.reason, include_done = excluded.include_done, cascade_dependents = excluded.cascade_dependents
		`, when.ID, target.ID, strings.TrimSpace(in.Reason), in.IncludeDone, in.CascadeDependents, nowUTC()); err != nil {
			return err
		}
		rules, err := queryRulesTx(ctx, tx, `WHERE r.when_task_id = ? AND r.target_task_id = ?`, when.ID, target.ID)
		if err != nil {
			return err
		}
		out = rules[0]
		return logActivityTx(ctx, tx, target.ProjectID, &target.ID, roleStr, nameStr, "stale_rule_added", map[string]any{
			"key": target.Key, "when": when.Key, "reason": out.Reason,
		})
	})
	return out, err
}

// RemoveInvalidationRule deletes the rule between two tasks and returns their canonical keys.
func (s *Store) RemoveInvalidationRule(ctx context.Context, projectKey, targetRef, whenRef string, actorRole model.OwnerRole, actorName string) (targetKey, whenKey string, err error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	err = s.withTx(ctx, func(tx *Tx) error {
		target, err := resolveWritableTaskTx(ctx, tx, projectKey, targetRef)
		if err != nil {
			return err
		}
		when, err := resolveTaskTx(ctx, tx, projectKey, whenRef)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM task_invalidation_rules WHERE when_task_id = ? AND target_task_id = ?`, when.ID, target.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return model.NewAppError(model.ErrCodeNotFound, fmt.Sprintf("no rule flags %s when %s is done", target.Key, when.Key), "")
		}
		targetKey, whenKey = target.Key, when.Key
		return logActivityTx(ctx, tx, target.ProjectID, &target.ID, roleStr, nameStr, "stale_rule_removed", map[string]any{
			"key": target.Key, "when": when.Key,
		})
	})
	return targetKey, whenKey, err
}

// ListInvalidationRules lists the rules whose target is in the project (or any active project).
func (s *Store) ListInvalidationRules(ctx context.Context, projectKey string, allProjects bool) ([]model.InvalidationRule, error) {
	var out []model.InvalidationRule
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where, args := `WHERE`+ownedBy+`AND p.archived = 0`, []any{tx.userID}
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			where, args = `WHERE p.id = ?`, []any{p.ID}
		}
		var err error
		out, err = queryRulesTx(ctx, tx, where, args...)
		return err
	})
	return out, err
}

// fireInvalidationRulesTx applies the rules triggered by tasks that were just completed and
// appends what it flagged to tx.ruleFlagged. Targets that are cancelled, done (unless the rule
// includes done tasks), archived, or already flagged directly are left as they are.
func fireInvalidationRulesTx(ctx context.Context, tx *Tx, completedIDs []int64, actorRole, actorName string) error {
	for _, id := range completedIDs {
		rules, err := queryRulesTx(ctx, tx, `
			WHERE r.when_task_id = ? AND p.archived = 0 AND t.status != 'cancelled'
			  AND (t.status != 'done' OR r.include_done = 1)
			  AND NOT (t.needs_update = 1 AND t.needs_update_source = 'direct')
		`, id)
		if err != nil {
			return err
		}
		for _, r := range rules {
			reason := fmt.Sprintf("%s (%s) was completed", r.WhenKey, r.WhenTitle)
			if r.Reason != "" {
				reason = fmt.Sprintf("%s was completed: %s", r.WhenKey, r.Reason)
			}
			res, err := flagWithDependentsTx(ctx, tx, r.TargetTaskID, reason, r.IncludeDone, r.CascadeDependents, actorRole, actorName)
			if err != nil {
				return err
			}
			for _, k := range res.FlaggedKeys {
				if !containsString(tx.ruleFlagged, k) {
					tx.ruleFlagged = append(tx.ruleFlagged, k)
				}
			}
		}
	}
	return nil
}
