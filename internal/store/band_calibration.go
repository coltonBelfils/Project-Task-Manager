package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"ptm/internal/calibrate"
	"ptm/internal/model"
)

// Band recalibration (PTM-320, spec §5.4 "Recalibration"). Profiles move one band to follow
// the outcomes of dispatched attempts (calibrate.ProposeBandMoves), and each project learns a
// starting band per difficulty (calibrate.LearnStartBands) that the router uses through
// DispatchSettings.StartBands. Bands do not gate approval (PTM-327), so changes apply at once
// and are logged in band_changes with their evidence. A user-made profile is never moved: its
// move is logged as 'suggested'.

// BandRecalibrateEvery is how many newly finished dispatched attempts make RecalibrateIfDue
// re-run the band recalibration.
const BandRecalibrateEvery = 5

const finishedDispatchedAttemptsWhere = `FROM task_attempts ta JOIN projects p ON p.id = ta.project_id
	LEFT JOIN tasks t ON t.id = ta.task_id
	WHERE ` + ownedBy + ` AND ta.ended_at IS NOT NULL AND ta.band IS NOT NULL AND ta.band > 0`

// outcomeSamplesTx returns the user's finished dispatched attempts as outcome samples. A task's
// first dispatched attempt (lowest attempt number) is marked First.
func outcomeSamplesTx(ctx context.Context, tx *Tx) (attempts int, out []calibrate.OutcomeSample, err error) {
	atts, err := queryTaskAttemptsTx(ctx, tx, `SELECT `+taskAttemptSelectCols+` `+finishedDispatchedAttemptsWhere+
		` ORDER BY ta.task_id, ta.attempt_num`, tx.userID)
	if err != nil {
		return 0, nil, err
	}
	firstSeen := map[int64]bool{}
	for _, a := range atts {
		first := !firstSeen[a.TaskID]
		firstSeen[a.TaskID] = true
		firstPass, failed, counted := calibrate.AttemptOutcome(a)
		if !counted || a.Band == nil {
			continue
		}
		out = append(out, calibrate.OutcomeSample{Slot: attemptSlot(a.Provider, a.Model, a.Effort), Band: *a.Band,
			Difficulty: string(a.TaskDifficulty), StartedAt: a.StartedAt, First: first, FirstPass: firstPass, Failed: failed})
	}
	return len(atts), out, nil
}

type placementProfile struct {
	slot      calibrate.PlacementSlot
	projectID *int64
	userMade  bool
}

// placementProfilesTx returns the user's profiles with the time of each one's last applied move.
func placementProfilesTx(ctx context.Context, tx *Tx) ([]placementProfile, error) {
	rows, err := tx.QueryContext(ctx, `SELECT mp.id, mp.project_id, mp.provider, mp.model_slug, mp.effort, mp.band,
		COALESCE(mp.expense_tier, -1), mp.source,
		COALESCE((SELECT MAX(bc.created_at) FROM band_changes bc WHERE bc.profile_id = mp.id AND bc.kind = 'placement'
			AND bc.status = 'applied'), '')
		FROM model_profiles mp WHERE mp.owner_id = ? ORDER BY mp.id`, tx.userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []placementProfile
	for rows.Next() {
		var p placementProfile
		var tier int
		var source string
		s := &p.slot
		if err := rows.Scan(&s.ID, &p.projectID, &s.Slot.Provider, &s.Slot.Model, &s.Slot.Effort, &s.Band, &tier, &source, &s.Since); err != nil {
			return nil, err
		}
		s.Slot = attemptSlot(s.Slot.Provider, s.Slot.Model, s.Slot.Effort)
		s.Free = tier == model.ExpenseFree
		p.userMade = source == "user"
		out = append(out, p)
	}
	return out, rows.Err()
}

// suggestedBeforeTx returns the id of the open suggestion of this same move for a user-made
// profile, if it is the profile's latest placement entry, so a re-run refreshes it instead of
// logging it again.
func suggestedBeforeTx(ctx context.Context, tx *Tx, mv calibrate.BandMove) (int64, error) {
	var id int64
	var status string
	var from, to int
	err := tx.QueryRowContext(ctx, `SELECT id, status, from_band, to_band FROM band_changes
		WHERE owner_id = ? AND profile_id = ? AND kind = 'placement' ORDER BY id DESC LIMIT 1`, tx.userID, mv.ID).
		Scan(&id, &status, &from, &to)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if status == model.BandChangeSuggested && from == mv.From && to == mv.To {
		return id, nil
	}
	return 0, nil
}

func insertBandChangeTx(ctx context.Context, tx *Tx, c model.BandChange, profileID, projectID *int64) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO band_changes(owner_id, kind, profile_id, project_id, provider, model_slug,
		effort, difficulty, from_band, to_band, reason, status, evidence_json, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		tx.userID, c.Kind, profileID, projectID, c.Provider, c.ModelSlug, c.Effort, c.Difficulty, c.FromBand, c.ToBand,
		c.Reason, c.Status, string(c.Evidence), c.CreatedAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// recalibratePlacementsTx moves (or, for user-made profiles, suggests moving) every profile
// whose outcomes at its band put it on another band.
func recalibratePlacementsTx(ctx context.Context, tx *Tx, samples []calibrate.OutcomeSample, now string) ([]int64, error) {
	profiles, err := placementProfilesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	byID := map[int64]placementProfile{}
	slots := make([]calibrate.PlacementSlot, 0, len(profiles))
	for _, p := range profiles {
		byID[p.slot.ID] = p
		slots = append(slots, p.slot)
	}
	var ids []int64
	for _, mv := range calibrate.ProposeBandMoves(slots, samples) {
		p := byID[mv.ID]
		evidence, err := json.Marshal(mv.Evidence)
		if err != nil {
			return nil, err
		}
		status := model.BandChangeApplied
		if p.userMade {
			status = model.BandChangeSuggested
			id, err := suggestedBeforeTx(ctx, tx, mv)
			if err != nil {
				return nil, err
			}
			if id != 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE band_changes SET evidence_json = ? WHERE id = ?`, string(evidence), id); err != nil {
					return nil, err
				}
				continue
			}
		} else if _, err := tx.ExecContext(ctx, `UPDATE model_profiles SET band = ?, updated_at = ? WHERE id = ? AND owner_id = ?`,
			mv.To, now, mv.ID, tx.userID); err != nil {
			return nil, err
		}
		profileID := mv.ID
		id, err := insertBandChangeTx(ctx, tx, model.BandChange{Kind: model.BandChangePlacement, Provider: mv.Slot.Provider,
			ModelSlug: mv.Slot.Model, Effort: mv.Slot.Effort, FromBand: mv.From, ToBand: mv.To, Reason: mv.Reason,
			Status: status, Evidence: evidence, CreatedAt: now}, &profileID, p.projectID)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// learnStartBandsTx sets every active project's learned starting bands from the pooled
// samples and its own target, logging each change.
func learnStartBandsTx(ctx context.Context, tx *Tx, samples []calibrate.OutcomeSample, now string) ([]int64, []model.ProjectStartBands, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.id, p.key, COALESCE(ds.start_band_target, ?)
		FROM projects p LEFT JOIN project_settings ds ON ds.project_id = p.id AND ds.dispatch_updated_at != ''
		WHERE `+ownedBy+` AND p.archived = 0 ORDER BY p.key`, model.DefaultStartBandTarget, tx.userID)
	if err != nil {
		return nil, nil, err
	}
	type proj struct {
		id     int64
		key    string
		target float64
	}
	var projects []proj
	for rows.Next() {
		var p proj
		if err := rows.Scan(&p.id, &p.key, &p.target); err != nil {
			rows.Close()
			return nil, nil, err
		}
		projects = append(projects, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var ids []int64
	report := []model.ProjectStartBands{}
	for _, p := range projects {
		current, err := startBandsTx(ctx, tx, p.id)
		if err != nil {
			return nil, nil, err
		}
		evs := calibrate.LearnStartBands(samples, p.target)
		for _, ev := range evs {
			from, ok := current[ev.Difficulty]
			if !ok {
				from = ev.Default
			}
			if from == ev.Learned {
				continue
			}
			evidence, err := json.Marshal(ev)
			if err != nil {
				return nil, nil, err
			}
			if ev.Learned == ev.Default {
				_, err = tx.ExecContext(ctx, `DELETE FROM start_bands WHERE project_id = ? AND difficulty = ?`, p.id, ev.Difficulty)
			} else {
				_, err = tx.ExecContext(ctx, `INSERT INTO start_bands(project_id, difficulty, band, evidence_json, updated_at)
					VALUES (?,?,?,?,?) ON CONFLICT(project_id, difficulty) DO UPDATE SET band = excluded.band,
					evidence_json = excluded.evidence_json, updated_at = excluded.updated_at`,
					p.id, ev.Difficulty, ev.Learned, string(evidence), now)
			}
			if err != nil {
				return nil, nil, err
			}
			projectID := p.id
			id, err := insertBandChangeTx(ctx, tx, model.BandChange{Kind: model.BandChangeStartBand, Difficulty: ev.Difficulty,
				FromBand: from, ToBand: ev.Learned, Reason: ev.Explanation, Status: model.BandChangeApplied,
				Evidence: evidence, CreatedAt: now}, nil, &projectID)
			if err != nil {
				return nil, nil, err
			}
			ids = append(ids, id)
		}
		all, err := json.Marshal(evs)
		if err != nil {
			return nil, nil, err
		}
		report = append(report, model.ProjectStartBands{ProjectKey: p.key, Target: p.target, Evidence: all})
	}
	return ids, report, nil
}

// startBandsTx returns a project's learned starting bands that differ from the default.
func startBandsTx(ctx context.Context, tx *Tx, projectID int64) (map[string]int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT difficulty, band FROM start_bands WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var d string
		var b int
		if err := rows.Scan(&d, &b); err != nil {
			return nil, err
		}
		out[d] = b
	}
	return out, rows.Err()
}

// recalibrateBandsTx runs both halves of the band recalibration.
func recalibrateBandsTx(ctx context.Context, tx *Tx) (model.BandRecalibration, error) {
	rep := model.BandRecalibration{Changes: []model.BandChange{}, StartBands: []model.ProjectStartBands{}}
	now := nowUTC()
	attempts, samples, err := outcomeSamplesTx(ctx, tx)
	if err != nil {
		return rep, err
	}
	rep.Attempts, rep.Counted = attempts, len(samples)
	ids, err := recalibratePlacementsTx(ctx, tx, samples, now)
	if err != nil {
		return rep, err
	}
	startIDs, startBands, err := learnStartBandsTx(ctx, tx, samples, now)
	if err != nil {
		return rep, err
	}
	rep.StartBands = startBands
	if _, err := tx.ExecContext(ctx, `INSERT INTO band_recalibrations(owner_id, attempts_seen, ran_at) VALUES (?,?,?)
		ON CONFLICT(owner_id) DO UPDATE SET attempts_seen = excluded.attempts_seen, ran_at = excluded.ran_at`,
		tx.userID, attempts, now); err != nil {
		return rep, err
	}
	for _, id := range append(ids, startIDs...) {
		cs, err := queryBandChangesTx(ctx, tx, `AND c.id = ?`, id)
		if err != nil {
			return rep, err
		}
		rep.Changes = append(rep.Changes, cs...)
	}
	return rep, nil
}

// bandRecalibrationDueTx reports whether BandRecalibrateEvery new dispatched attempts have
// finished since the last band recalibration.
func bandRecalibrationDueTx(ctx context.Context, tx *Tx) (bool, error) {
	var finished, seen int
	err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) `+finishedDispatchedAttemptsWhere+`),
		COALESCE((SELECT attempts_seen FROM band_recalibrations WHERE owner_id = ?), 0)`, tx.userID, tx.userID).Scan(&finished, &seen)
	return finished-seen >= BandRecalibrateEvery, err
}

// RecalibrateIfDue re-runs the expense tier and band recalibrations that have enough new
// evidence (ExpenseRecalibrateEvery, BandRecalibrateEvery). The server calls it periodically;
// finishing a task only records the evidence, so it never waits for a scan of the user's whole
// history (PTM-862).
func (s *Store) RecalibrateIfDue(ctx context.Context) error {
	var tiers, bands bool
	if err := s.withReadTx(ctx, func(tx *Tx) (err error) {
		if tiers, err = expenseRecalibrationDueTx(ctx, tx); err != nil {
			return err
		}
		bands, err = bandRecalibrationDueTx(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	var errs []error
	if tiers {
		if _, err := s.RecalibrateExpenseTiers(ctx); err != nil {
			errs = append(errs, fmt.Errorf("recalibrate expense tiers: %w", err))
		}
	}
	if bands {
		if _, err := s.RecalibrateBands(ctx); err != nil {
			errs = append(errs, fmt.Errorf("recalibrate bands: %w", err))
		}
	}
	return errors.Join(errs...)
}

// RecalibrateBands moves band placements and learned starting bands to follow dispatch
// outcomes now, whatever the number of new attempts.
func (s *Store) RecalibrateBands(ctx context.Context) (model.BandRecalibration, error) {
	var rep model.BandRecalibration
	err := s.withTx(ctx, func(tx *Tx) error {
		if err := ensureModelLadderTx(ctx, tx); err != nil {
			return err
		}
		var err error
		rep, err = recalibrateBandsTx(ctx, tx)
		return err
	})
	return rep, err
}

const bandChangeCols = `c.id, c.kind, c.profile_id, COALESCE(p.key, ''), c.provider, c.model_slug, c.effort, c.difficulty,
	c.from_band, c.to_band, c.reason, c.status, c.evidence_json, c.created_at`

func queryBandChangesTx(ctx context.Context, tx *Tx, where string, args ...any) ([]model.BandChange, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+bandChangeCols+` FROM band_changes c
		LEFT JOIN projects p ON p.id = c.project_id WHERE c.owner_id = ? `+where, append([]any{tx.userID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.BandChange{}
	for rows.Next() {
		var c model.BandChange
		var ev string
		if err := rows.Scan(&c.ID, &c.Kind, &c.ProfileID, &c.ProjectKey, &c.Provider, &c.ModelSlug, &c.Effort, &c.Difficulty,
			&c.FromBand, &c.ToBand, &c.Reason, &c.Status, &ev, &c.CreatedAt); err != nil {
			return nil, err
		}
		c.Evidence = json.RawMessage(ev)
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListBandChanges returns the audit trail of band changes, newest first. kind and status
// filter it ("" = all); limit <= 0 means 100.
func (s *Store) ListBandChanges(ctx context.Context, kind, status string, limit int) ([]model.BandChange, error) {
	if limit <= 0 {
		limit = 100
	}
	var out []model.BandChange
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where, args := ``, []any{}
		if kind != "" {
			where, args = where+` AND c.kind = ?`, append(args, kind)
		}
		if status != "" {
			where, args = where+` AND c.status = ?`, append(args, status)
		}
		var err error
		out, err = queryBandChangesTx(ctx, tx, where+` ORDER BY c.id DESC LIMIT ?`, append(args, limit)...)
		return err
	})
	return out, err
}
