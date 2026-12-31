package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ptm/internal/model"
	"ptm/internal/redact"
)

// dispatch_requests (PTM-396): what the user asked dispatch to do from the web UI or the CLI.
// ptm serve cannot run ptm-link commands, so it records the request and the MCP server, which
// can, claims and carries it out (internal/remote).

const dispatchRequestCols = `q.id, p.key, COALESCE(t.key, ''), q.run_id, q.action, q.payload_json, q.state,
	q.result_run_id, q.error, q.requested_by, q.created_at, q.updated_at`

const dispatchRequestFrom = ` FROM dispatch_requests q JOIN projects p ON p.id = q.project_id
	LEFT JOIN tasks t ON t.id = q.task_id`

func scanDispatchRequest(row rowScanner) (model.DispatchRequest, error) {
	var r model.DispatchRequest
	var run, result sql.NullInt64
	var payload string
	if err := row.Scan(&r.ID, &r.ProjectKey, &r.TaskKey, &run, &r.Action, &payload, &r.State,
		&result, &r.Error, &r.RequestedBy, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return r, err
	}
	if run.Valid {
		r.RunID = &run.Int64
	}
	if result.Valid {
		r.ResultRunID = &result.Int64
	}
	_ = json.Unmarshal([]byte(payload), &r.Payload)
	return r, nil
}

func getDispatchRequestTx(ctx context.Context, tx *Tx, id int64) (model.DispatchRequest, error) {
	r, err := scanDispatchRequest(tx.QueryRowContext(ctx, `SELECT `+dispatchRequestCols+dispatchRequestFrom+
		` WHERE q.id = ? AND q.owner_id = ?`, id, tx.userID))
	if errors.Is(err, sql.ErrNoRows) {
		return r, notFoundErr(fmt.Sprintf("dispatch request %d not found", id))
	}
	return r, err
}

// cleanRequestPayload validates and tidies what a request asks for.
func cleanRequestPayload(action string, p model.DispatchRequestPayload) (model.DispatchRequestPayload, error) {
	p.ParentBranch = cleanName(p.ParentBranch, 255)
	p.Provider = cleanProvider(p.Provider)
	p.Model = cleanModel(p.Model)
	p.Effort = strings.ToLower(strings.TrimSpace(p.Effort))
	p.Reason = cleanStatusNote(p.Reason)
	if !model.ValidEffort(p.Effort) {
		return p, validationErr("effort must be low, medium, high, xhigh, max or empty")
	}
	if p.Band != 0 && !model.ValidBand(p.Band, false) {
		return p, validationErr("band must be between 1 and 9 (leave it out to let the router choose)")
	}
	if (p.Provider == "") != (p.Model == "") {
		return p, validationErr("give provider and model together")
	}
	script := p.Script[:0:0]
	for _, a := range p.Script {
		if a != "" {
			script = append(script, a)
		}
	}
	p.Script = script
	if len(p.Script) > 0 {
		if action != model.RequestDispatch {
			return p, validationErr("only a dispatch request can run a script")
		}
		if p.ReadOnly {
			return p, validationErr("read_only applies to model runs, not scripts")
		}
		if p.Band != 0 || p.Provider != "" {
			return p, validationErr("a script run uses no model: leave out band, provider and model")
		}
	}
	if action == model.RequestRedirect && p.Band == 0 && p.Provider == "" {
		return p, validationErr("redirect needs a band, or a provider and model")
	}
	return p, nil
}

// EnqueueDispatchRequest records a request for the MCP server to carry out. A dispatch request
// names a task that has no active run and no other open dispatch request; cancel and redirect
// name an active run, retry a finished one. Callers must restrict this to the user: agents do
// not start or steer dispatch runs from the API.
func (s *Store) EnqueueDispatchRequest(ctx context.Context, in model.NewDispatchRequest) (model.DispatchRequest, error) {
	var out model.DispatchRequest
	in.Action = strings.ToLower(strings.TrimSpace(in.Action))
	if !model.ValidRequestAction(in.Action) {
		return out, validationErr("action must be dispatch, cancel, retry or redirect")
	}
	payload, err := cleanRequestPayload(in.Action, in.Payload)
	if err != nil {
		return out, err
	}
	raw, _ := json.Marshal(payload)
	err = s.withTx(ctx, func(tx *Tx) error {
		var projectID, taskID int64
		var runID any
		if in.Action == model.RequestDispatch {
			if in.RunID != 0 {
				return validationErr("a dispatch request names a task, not a run")
			}
			t, err := resolveWritableTaskTx(ctx, tx, in.ProjectKey, in.TaskKey)
			if err != nil {
				return err
			}
			projectID, taskID = t.ProjectID, t.ID
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM dispatch_runs WHERE owner_id = ? AND task_id = ?
				AND state NOT IN ('succeeded', 'failed', 'cancelled')`, tx.userID, t.ID).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s already has an active dispatch run", t.Key), "Cancel or redirect that run instead.")
			}
		} else {
			if in.RunID <= 0 {
				return validationErr("run_id is required for " + in.Action)
			}
			run, err := getDispatchRunTx(ctx, tx, in.RunID)
			if err != nil {
				return err
			}
			if in.ProjectKey != "" && !strings.EqualFold(in.ProjectKey, run.ProjectKey) {
				return notFoundErr(fmt.Sprintf("dispatch run %d is not in project %s", in.RunID, in.ProjectKey))
			}
			terminal := model.RunStateTerminal(run.State)
			switch {
			case in.Action == model.RequestRetry && !terminal:
				return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("dispatch run %d is still %s", run.ID, run.State), "Cancel or redirect it instead.")
			case in.Action == model.RequestRetry && run.State == model.RunSucceeded:
				return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("dispatch run %d succeeded", run.ID), "Reopen the task and dispatch it again.")
			case in.Action != model.RequestRetry && terminal:
				return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("dispatch run %d is already %s", run.ID, run.State), "")
			}
			if err := tx.QueryRowContext(ctx, `SELECT project_id FROM dispatch_runs WHERE id = ?`, run.ID).Scan(&projectID); err != nil {
				return err
			}
			taskID, runID = run.TaskID, run.ID
		}
		var open int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM dispatch_requests WHERE owner_id = ? AND task_id = ?
			AND state IN ('pending', 'working')`, tx.userID, taskID).Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return model.NewAppError(model.ErrCodeConflict, "this task already has a dispatch request in progress", "Wait for it to finish (GET .../dispatch/requests).")
		}
		now := nowUTC()
		res, err := tx.ExecContext(ctx, `INSERT INTO dispatch_requests(owner_id, project_id, task_id, run_id, action,
			payload_json, requested_by, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?)`,
			tx.userID, projectID, taskID, runID, in.Action, string(raw), cleanName(in.RequestedBy, 64), now, now)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		out, err = getDispatchRequestTx(ctx, tx, id)
		return err
	})
	return out, err
}

// GetDispatchRequest returns one of the user's requests.
func (s *Store) GetDispatchRequest(ctx context.Context, id int64) (model.DispatchRequest, error) {
	var out model.DispatchRequest
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		out, err = getDispatchRequestTx(ctx, tx, id)
		return err
	})
	return out, err
}

// DispatchRequestFilter narrows ListDispatchRequests.
type DispatchRequestFilter struct {
	ProjectKey string // "" = all the user's projects
	OpenOnly   bool   // pending or working
	Limit      int    // default 50
}

// ListDispatchRequests returns requests, newest first.
func (s *Store) ListDispatchRequests(ctx context.Context, f DispatchRequestFilter) ([]model.DispatchRequest, error) {
	var out []model.DispatchRequest
	err := s.withReadTx(ctx, func(tx *Tx) error {
		q := `SELECT ` + dispatchRequestCols + dispatchRequestFrom + ` WHERE q.owner_id = ?`
		args := []any{tx.userID}
		if f.ProjectKey != "" {
			p, err := resolveProjectTx(ctx, tx, f.ProjectKey)
			if err != nil {
				return err
			}
			q += ` AND q.project_id = ?`
			args = append(args, p.ID)
		}
		if f.OpenOnly {
			q += ` AND q.state IN ('pending', 'working')`
		}
		if f.Limit <= 0 || f.Limit > 500 {
			f.Limit = 50
		}
		q += ` ORDER BY q.id DESC LIMIT ?`
		args = append(args, f.Limit)
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanDispatchRequest(rows)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// ClaimDispatchRequests moves up to limit of the user's pending requests to working, oldest
// first, and returns them. A request left working for longer than staleAfter (its server
// stopped mid-way) is claimed again; staleAfter 0 never reclaims.
func (s *Store) ClaimDispatchRequests(ctx context.Context, staleAfter time.Duration, limit int) ([]model.DispatchRequest, error) {
	if limit <= 0 {
		limit = 10
	}
	var out []model.DispatchRequest
	err := s.withTx(ctx, func(tx *Tx) error {
		q := `SELECT q.id FROM dispatch_requests q WHERE q.owner_id = ? AND (q.state = 'pending'`
		args := []any{tx.userID}
		if staleAfter != 0 {
			q += ` OR (q.state = 'working' AND q.updated_at < ?)`
			args = append(args, time.Now().UTC().Add(-staleAfter).Format(time.RFC3339Nano))
		}
		q += `) ORDER BY q.id LIMIT ?`
		args = append(args, limit)
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		now := nowUTC()
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE dispatch_requests SET state = 'working', updated_at = ? WHERE id = ? AND owner_id = ?`, now, id, tx.userID); err != nil {
				return err
			}
			r, err := getDispatchRequestTx(ctx, tx, id)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return nil
	})
	return out, err
}

// CompleteDispatchRequest finishes a request: done with the run it made or acted on, or failed
// with errText (redacted).
func (s *Store) CompleteDispatchRequest(ctx context.Context, id int64, resultRunID *int64, errText string) (model.DispatchRequest, error) {
	var out model.DispatchRequest
	err := s.withTx(ctx, func(tx *Tx) error {
		if _, err := getDispatchRequestTx(ctx, tx, id); err != nil {
			return err
		}
		state := model.RequestDone
		errText = clipRunes(strings.TrimSpace(redact.Text(errText)), 2000)
		if errText != "" {
			state = model.RequestFailed
		}
		result, err := ownRunIDTx(ctx, tx, resultRunID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE dispatch_requests SET state = ?, result_run_id = ?, error = ?, updated_at = ?
			WHERE id = ? AND owner_id = ?`, state, result, errText, nowUTC(), id, tx.userID); err != nil {
			return err
		}
		out, err = getDispatchRequestTx(ctx, tx, id)
		return err
	})
	return out, err
}
