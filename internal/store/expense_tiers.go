package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"ptm/internal/calibrate"
	"ptm/internal/model"
)

// Expense tier recalibration (PTM-332, spec §5.4 "Expense ladder"). Tiers start from list
// price and move to follow observed cost per attempt (calibrate.ProposeTierMoves). Every move
// is logged in expense_tier_changes with its evidence. A move that would stop a model needing
// approval under any approval line waits for the user (DecideExpenseTierChange).

// ExpenseRecalibrateEvery is how many newly finished attempts make finishing a task re-run the
// recalibration.
const ExpenseRecalibrateEvery = 5

// attemptSlot names the profile slot an attempt ran in. Agents report model names with a
// context window ("[1m]"), a date or an effort suffix; the effort suffix fills in a missing effort.
func attemptSlot(provider, name, effort string) model.SlotKey {
	name = strings.ToLower(strings.TrimSpace(name))
	name, _, _ = strings.Cut(name, "[")
	name = modelDateSuffix.ReplaceAllString(name, "")
	if m := modelEffortSuffix.FindStringSubmatch(name); m != nil {
		name = strings.TrimSuffix(name, "-"+m[1])
		if effort == "" {
			effort = m[1]
		}
	}
	return model.SlotKey{Provider: cleanProvider(provider), Model: name, Effort: cleanEffort(effort)}
}

const finishedAttemptsWhere = `FROM task_attempts ta JOIN projects p ON p.id = ta.project_id
	LEFT JOIN tasks t ON t.id = ta.task_id
	WHERE ` + ownedBy + ` AND ta.ended_at IS NOT NULL AND ta.model != ''`

// expenseSamplesTx prices the user's finished attempts that name a model.
func expenseSamplesTx(ctx context.Context, tx *Tx) (attempts, priced int, out []calibrate.CostSample, err error) {
	atts, err := queryTaskAttemptsTx(ctx, tx, `SELECT `+taskAttemptSelectCols+` `+finishedAttemptsWhere, tx.userID)
	if err != nil {
		return 0, 0, nil, err
	}
	if err := priceAttemptsTx(ctx, tx, atts); err != nil {
		return 0, 0, nil, err
	}
	for _, a := range atts {
		if a.CostUSD == nil {
			continue
		}
		out = append(out, calibrate.CostSample{Slot: attemptSlot(a.Provider, a.Model, a.Effort),
			Difficulty: string(a.TaskDifficulty), CostUSD: *a.CostUSD})
	}
	return len(atts), len(out), out, nil
}

// approvalLinesTx returns the approval lines that apply to a global profile (one per active
// project) and to each project's own profiles.
func approvalLinesTx(ctx context.Context, tx *Tx) (global []int, byProject map[int64]int, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.id, p.archived, COALESCE(ds.approve_from_expense, ?)
		FROM projects p LEFT JOIN dispatch_settings ds ON ds.project_id = p.id WHERE `+ownedBy,
		model.DefaultApproveFromExpense, tx.userID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	byProject = map[int64]int{}
	seen := map[int]bool{}
	for rows.Next() {
		var id int64
		var archived, line int
		if err := rows.Scan(&id, &archived, &line); err != nil {
			return nil, nil, err
		}
		byProject[id] = line
		if archived == 0 && !seen[line] {
			seen[line] = true
			global = append(global, line)
		}
	}
	if len(global) == 0 {
		global = []int{model.DefaultApproveFromExpense}
	}
	return global, byProject, rows.Err()
}

type tierProfile struct {
	slot      calibrate.TierSlot
	projectID *int64
}

func tierProfilesTx(ctx context.Context, tx *Tx) (map[int64]tierProfile, []calibrate.TierSlot, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, project_id, provider, model_slug, effort, cost_weight, expense_tier
		FROM model_profiles WHERE owner_id = ? ORDER BY id`, tx.userID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	byID := map[int64]tierProfile{}
	var slots []calibrate.TierSlot
	for rows.Next() {
		var p tierProfile
		var s calibrate.TierSlot
		if err := rows.Scan(&s.ID, &p.projectID, &s.Slot.Provider, &s.Slot.Model, &s.Slot.Effort, &s.CostWeight, &s.Tier); err != nil {
			return nil, nil, err
		}
		s.Slot = attemptSlot(s.Slot.Provider, s.Slot.Model, s.Slot.Effort)
		p.slot = s
		byID[s.ID] = p
		slots = append(slots, s)
	}
	return byID, slots, rows.Err()
}

// pendingTierChangesTx maps profile id → its pending change (id, to_tier).
func pendingTierChangesTx(ctx context.Context, tx *Tx) (map[int64][2]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT profile_id, id, to_tier FROM expense_tier_changes
		WHERE owner_id = ? AND status = 'pending' AND profile_id IS NOT NULL`, tx.userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][2]int64{}
	for rows.Next() {
		var pid, id, to int64
		if err := rows.Scan(&pid, &id, &to); err != nil {
			return nil, err
		}
		out[pid] = [2]int64{id, to}
	}
	return out, rows.Err()
}

// rejectedBeforeTx reports whether the user rejected this same move for the profile and there
// is not yet twice the evidence they turned down.
func rejectedBeforeTx(ctx context.Context, tx *Tx, mv calibrate.TierMove) (bool, error) {
	var ev string
	err := tx.QueryRowContext(ctx, `SELECT evidence_json FROM expense_tier_changes
		WHERE owner_id = ? AND profile_id = ? AND status = 'rejected' AND to_tier = ? AND from_tier IS ?
		ORDER BY id DESC LIMIT 1`, tx.userID, mv.ID, mv.To, mv.From).Scan(&ev)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var old calibrate.TierEvidence
	_ = json.Unmarshal([]byte(ev), &old)
	return mv.Evidence.Samples < 2*old.Samples, nil
}

func setTierChangeStatusTx(ctx context.Context, tx *Tx, id int64, status, now string) error {
	_, err := tx.ExecContext(ctx, `UPDATE expense_tier_changes SET status = ?, decided_at = ? WHERE id = ?`, status, now, id)
	return err
}

// recalibrateExpenseTiersTx moves every profile whose observed cost puts it in another tier.
func recalibrateExpenseTiersTx(ctx context.Context, tx *Tx) (model.ExpenseRecalibration, error) {
	var rep model.ExpenseRecalibration
	now := nowUTC()
	attempts, priced, samples, err := expenseSamplesTx(ctx, tx)
	if err != nil {
		return rep, err
	}
	rep.Attempts, rep.Priced = attempts, priced
	profiles, slots, err := tierProfilesTx(ctx, tx)
	if err != nil {
		return rep, err
	}
	globalLines, projectLines, err := approvalLinesTx(ctx, tx)
	if err != nil {
		return rep, err
	}
	pending, err := pendingTierChangesTx(ctx, tx)
	if err != nil {
		return rep, err
	}
	var changeIDs []int64
	for _, mv := range calibrate.ProposeTierMoves(slots, samples) {
		p := profiles[mv.ID]
		lines := globalLines
		if p.projectID != nil {
			line, ok := projectLines[*p.projectID]
			if !ok {
				line = model.DefaultApproveFromExpense
			}
			lines = []int{line}
		}
		evidence, err := json.Marshal(mv.Evidence)
		if err != nil {
			return rep, err
		}
		status := model.TierChangeApplied
		if calibrate.RemovesApproval(mv.From, mv.To, lines) {
			status = model.TierChangePending
			if cur, ok := pending[mv.ID]; ok && cur[1] == int64(mv.To) {
				// Still the right move: refresh its evidence and keep waiting for the user.
				if _, err := tx.ExecContext(ctx, `UPDATE expense_tier_changes SET evidence_json = ? WHERE id = ?`,
					string(evidence), cur[0]); err != nil {
					return rep, err
				}
				delete(pending, mv.ID)
				continue
			}
			if refused, err := rejectedBeforeTx(ctx, tx, mv); err != nil {
				return rep, err
			} else if refused {
				continue
			}
		}
		if cur, ok := pending[mv.ID]; ok {
			if err := setTierChangeStatusTx(ctx, tx, cur[0], model.TierChangeSuperseded, now); err != nil {
				return rep, err
			}
			delete(pending, mv.ID)
		}
		if status == model.TierChangeApplied {
			if _, err := tx.ExecContext(ctx, `UPDATE model_profiles SET expense_tier = ?, updated_at = ? WHERE id = ?`,
				mv.To, now, mv.ID); err != nil {
				return rep, err
			}
		}
		var decided any
		if status == model.TierChangeApplied {
			decided = now
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO expense_tier_changes(owner_id, profile_id, project_id, provider,
			model_slug, effort, from_tier, to_tier, status, evidence_json, created_at, decided_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, tx.userID, mv.ID, p.projectID, mv.Slot.Provider, mv.Slot.Model,
			mv.Slot.Effort, mv.From, mv.To, status, string(evidence), now, decided)
		if err != nil {
			return rep, err
		}
		id, _ := res.LastInsertId()
		changeIDs = append(changeIDs, id)
	}
	// A pending move the evidence no longer supports is dropped.
	for _, cur := range pending {
		if err := setTierChangeStatusTx(ctx, tx, cur[0], model.TierChangeSuperseded, now); err != nil {
			return rep, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO expense_recalibrations(owner_id, attempts_seen, ran_at) VALUES (?,?,?)
		ON CONFLICT(owner_id) DO UPDATE SET attempts_seen = excluded.attempts_seen, ran_at = excluded.ran_at`,
		tx.userID, attempts, now); err != nil {
		return rep, err
	}
	rep.Changes, err = tierChangesByIDTx(ctx, tx, changeIDs)
	return rep, err
}

// maybeRecalibrateExpenseTiersTx re-runs the recalibration once ExpenseRecalibrateEvery new
// attempts have finished since the last run. It is best effort: a failure rolls back only its
// own writes, never the caller's.
func maybeRecalibrateExpenseTiersTx(ctx context.Context, tx *Tx) {
	var finished, seen int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) `+finishedAttemptsWhere, tx.userID).Scan(&finished); err != nil {
		return
	}
	err := tx.QueryRowContext(ctx, `SELECT attempts_seen FROM expense_recalibrations WHERE owner_id = ?`, tx.userID).Scan(&seen)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return
	}
	if finished-seen < ExpenseRecalibrateEvery {
		return
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT expense_recalibration`); err != nil {
		return
	}
	if _, err := recalibrateExpenseTiersTx(ctx, tx); err != nil {
		_, _ = tx.ExecContext(ctx, `ROLLBACK TO expense_recalibration`)
	}
	_, _ = tx.ExecContext(ctx, `RELEASE expense_recalibration`)
}

// RecalibrateExpenseTiers moves expense tiers to follow observed cost now, whatever the
// number of new attempts.
func (s *Store) RecalibrateExpenseTiers(ctx context.Context) (model.ExpenseRecalibration, error) {
	var rep model.ExpenseRecalibration
	err := s.withTx(ctx, func(tx *Tx) error {
		if err := seedMissingModelProfilesTx(ctx, tx); err != nil {
			return err
		}
		var err error
		rep, err = recalibrateExpenseTiersTx(ctx, tx)
		return err
	})
	return rep, err
}

const tierChangeCols = `c.id, c.profile_id, COALESCE(p.key, ''), c.provider, c.model_slug, c.effort, c.from_tier, c.to_tier,
	c.status, c.evidence_json, c.created_at, COALESCE(c.decided_at, '')`

func queryTierChangesTx(ctx context.Context, tx *Tx, where string, args ...any) ([]model.ExpenseTierChange, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+tierChangeCols+` FROM expense_tier_changes c
		LEFT JOIN projects p ON p.id = c.project_id WHERE c.owner_id = ? `+where, append([]any{tx.userID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.ExpenseTierChange{}
	for rows.Next() {
		var c model.ExpenseTierChange
		var ev string
		if err := rows.Scan(&c.ID, &c.ProfileID, &c.ProjectKey, &c.Provider, &c.ModelSlug, &c.Effort, &c.FromTier,
			&c.ToTier, &c.Status, &ev, &c.CreatedAt, &c.DecidedAt); err != nil {
			return nil, err
		}
		c.Evidence = json.RawMessage(ev)
		out = append(out, c)
	}
	return out, rows.Err()
}

func tierChangesByIDTx(ctx context.Context, tx *Tx, ids []int64) ([]model.ExpenseTierChange, error) {
	out := []model.ExpenseTierChange{}
	for _, id := range ids {
		c, err := queryTierChangesTx(ctx, tx, `AND c.id = ?`, id)
		if err != nil {
			return nil, err
		}
		out = append(out, c...)
	}
	return out, nil
}

// ListExpenseTierChanges returns the audit trail of tier moves, newest first; status filters
// it ("" = all). limit <= 0 means 100.
func (s *Store) ListExpenseTierChanges(ctx context.Context, status string, limit int) ([]model.ExpenseTierChange, error) {
	if limit <= 0 {
		limit = 100
	}
	var out []model.ExpenseTierChange
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where, args := ``, []any{}
		if status != "" {
			where, args = `AND c.status = ?`, append(args, status)
		}
		var err error
		out, err = queryTierChangesTx(ctx, tx, where+` ORDER BY c.id DESC LIMIT ?`, append(args, limit)...)
		return err
	})
	return out, err
}

// DecideExpenseTierChange approves or rejects a pending tier move. Approving applies it, if
// the profile still has the tier the move started from. User-only: the caller checks the role.
func (s *Store) DecideExpenseTierChange(ctx context.Context, id int64, approve bool) (model.ExpenseTierChange, error) {
	var out model.ExpenseTierChange
	err := s.withTx(ctx, func(tx *Tx) error {
		cs, err := queryTierChangesTx(ctx, tx, `AND c.id = ?`, id)
		if err != nil {
			return err
		}
		if len(cs) == 0 {
			return notFoundErr("no expense tier change with that id")
		}
		c := cs[0]
		if c.Status != model.TierChangePending {
			return validationErr("that tier change is " + c.Status + ", not pending")
		}
		now := nowUTC()
		status := model.TierChangeRejected
		if approve {
			if c.ProfileID == nil {
				return validationErr("the model profile of that tier change was deleted")
			}
			res, err := tx.ExecContext(ctx, `UPDATE model_profiles SET expense_tier = ?, updated_at = ?
				WHERE id = ? AND owner_id = ? AND expense_tier IS ?`, c.ToTier, now, *c.ProfileID, tx.userID, c.FromTier)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return model.NewAppError(model.ErrCodeConflict, "the profile's tier changed since this move was proposed", "")
			}
			status = model.TierChangeApproved
		}
		if err := setTierChangeStatusTx(ctx, tx, id, status, now); err != nil {
			return err
		}
		c.Status, c.DecidedAt = status, now
		out = c
		return nil
	})
	return out, err
}

// PendingTierChangesHint tells the agent reading ptm_next what to do with pending tier moves.
const PendingTierChangesHint = "Ask the user: each move would stop the model needing their approval for dispatched runs. " +
	"Show the model, from_tier -> to_tier and evidence; record their answer with ptm_resolve {tier_change: id, approve, by_user: true}. Never decide one yourself."

// PendingExpenseTierChanges returns the tier moves waiting for the user, oldest first (PTM-368).
// For one project they are that project's own moves and the moves of global profiles, which
// apply to every project; with allProjects or no project, all of them.
func (s *Store) PendingExpenseTierChanges(ctx context.Context, projectKey string, allProjects bool) ([]model.ExpenseTierChange, error) {
	var out []model.ExpenseTierChange
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where, args := `AND c.status = ?`, []any{model.TierChangePending}
		if key := strings.ToUpper(strings.TrimSpace(projectKey)); key != "" && !allProjects {
			where += ` AND (c.project_id IS NULL OR p.key = ?)`
			args = append(args, key)
		}
		var err error
		out, err = queryTierChangesTx(ctx, tx, where+` ORDER BY c.id`, args...)
		return err
	})
	return out, err
}
