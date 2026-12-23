package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ptm/internal/model"
	"ptm/internal/redact"
)

func newCommandID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "cmd_" + hex.EncodeToString(b[:])
}

// EnqueueLinkCommand queues a command for one of the user's ptm-link machines.
func (s *Store) EnqueueLinkCommand(ctx context.Context, c model.LinkCommand) (model.LinkCommand, error) {
	c.Machine, c.Kind = cleanName(c.Machine, 128), cleanName(c.Kind, 64)
	if c.Machine == "" || c.Kind == "" {
		return c, validationErr("machine and kind are required")
	}
	if c.TimeoutSec < 0 {
		return c, validationErr("timeout_sec cannot be negative")
	}
	payload, err := jsonObject("payload", c.Payload)
	if err != nil {
		return c, err
	}
	if c.ID == "" {
		c.ID = newCommandID()
	}
	err = s.withTx(ctx, func(tx *Tx) error {
		var runID any
		if c.RunID != 0 {
			r, err := getDispatchRunTx(ctx, tx, c.RunID)
			if err != nil {
				return err
			}
			runID = r.ID
			if c.ProjectKey == "" {
				c.ProjectKey, c.TaskKey = r.ProjectKey, r.TaskKey
			}
		}
		c.Status, c.CreatedAt, c.Payload = model.CommandQueued, nowUTC(), json.RawMessage(payload)
		_, err := tx.ExecContext(ctx, `INSERT INTO link_commands(id, owner_id, machine, run_id, project_key, task_key, kind,
			payload_json, timeout_sec, status, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			c.ID, tx.userID, c.Machine, runID, c.ProjectKey, c.TaskKey, c.Kind, payload, c.TimeoutSec, c.Status, c.CreatedAt)
		if err != nil && strings.Contains(err.Error(), "UNIQUE") {
			return model.NewAppError(model.ErrCodeConflict, "command id already exists", "")
		}
		return err
	})
	return c, err
}

const linkCommandCols = `id, machine, kind, project_key, task_key, COALESCE(run_id, 0), timeout_sec, payload_json, status,
	result_json, error, duration_ms, created_at, dispatched_at, finished_at`

func scanLinkCommand(row rowScanner) (model.LinkCommand, error) {
	var c model.LinkCommand
	var payload, result string
	err := row.Scan(&c.ID, &c.Machine, &c.Kind, &c.ProjectKey, &c.TaskKey, &c.RunID, &c.TimeoutSec, &payload, &c.Status,
		&result, &c.Error, &c.DurationMS, &c.CreatedAt, &c.DispatchedAt, &c.FinishedAt)
	c.Payload = json.RawMessage(payload)
	if result != "" {
		c.Result = json.RawMessage(result)
	}
	return c, err
}

// ClaimLinkCommands marks the machine's queued commands dispatched, plus dispatched ones
// older than redeliverAfter (lost by a dropped stream), and returns them oldest first.
// Delivery is at-least-once; ptm-link deduplicates by ID.
func (s *Store) ClaimLinkCommands(ctx context.Context, machine string, redeliverAfter time.Duration, limit int) ([]model.LinkCommand, error) {
	var out []model.LinkCommand
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	const due = ` FROM link_commands
		WHERE owner_id = ? AND machine = ? AND (status = 'queued' OR (status = 'dispatched' AND dispatched_at < ?))`
	now := time.Now().UTC()
	stale := now.Add(-redeliverAfter).Format(time.RFC3339Nano)
	// Every connected machine asks a few times a second, nearly always for nothing: look first
	// without the database's write lock.
	waiting := false
	if err := s.withReadTx(ctx, func(tx *Tx) error {
		return tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1`+due+`)`, tx.userID, machine, stale).Scan(&waiting)
	}); err != nil || !waiting {
		return nil, err
	}
	err := s.withTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+linkCommandCols+due+`
			ORDER BY created_at, id LIMIT ?`, tx.userID, machine, stale, limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			c, err := scanLinkCommand(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out = append(out, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		at := now.Format(time.RFC3339Nano)
		for i := range out {
			if _, err := tx.ExecContext(ctx, `UPDATE link_commands SET status = 'dispatched', dispatched_at = ? WHERE id = ? AND owner_id = ?`,
				at, out[i].ID, tx.userID); err != nil {
				return err
			}
			out[i].Status, out[i].DispatchedAt = model.CommandDispatched, at
		}
		return nil
	})
	return out, err
}

// CompleteLinkCommand records a command's result. Completing an already finished command is
// a no-op that returns the stored result (idempotent re-posts).
func (s *Store) CompleteLinkCommand(ctx context.Context, id, status string, result json.RawMessage, errText string, durationMS int64) (model.LinkCommand, error) {
	switch status {
	case model.CommandSucceeded, model.CommandFailed, model.CommandTimedOut, model.CommandCancelled:
	default:
		return model.LinkCommand{}, validationErr("status must be succeeded, failed, timed_out or cancelled")
	}
	if durationMS < 0 {
		durationMS = 0
	}
	var out model.LinkCommand
	err := s.withTx(ctx, func(tx *Tx) error {
		c, err := scanLinkCommand(tx.QueryRowContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands WHERE id = ? AND owner_id = ?`, id, tx.userID))
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundErr(fmt.Sprintf("link command %s not found", id))
		}
		if err != nil {
			return err
		}
		if c.Status != model.CommandQueued && c.Status != model.CommandDispatched {
			out = c
			return nil
		}
		res, err := cleanLinkResult(result)
		if err != nil {
			return err
		}
		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `UPDATE link_commands SET status = ?, result_json = ?, error = ?, duration_ms = ?, finished_at = ?,
			payload_json = ? WHERE id = ? AND owner_id = ?`, status, res, clipRunes(redact.Text(errText), 4000), durationMS, now,
			string(scrubWorkerToken(c.Payload)), id, tx.userID); err != nil {
			return err
		}
		if status == model.CommandSucceeded {
			if err := recordIntegrationBranchesTx(ctx, tx, c, res); err != nil {
				return err
			}
		}
		out, err = scanLinkCommand(tx.QueryRowContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands WHERE id = ? AND owner_id = ?`, id, tx.userID))
		return err
	})
	return out, err
}

// cleanLinkResult is a command's result as it is stored: redacted JSON, or "" for none.
func cleanLinkResult(result json.RawMessage) (string, error) {
	if len(strings.TrimSpace(string(result))) == 0 {
		return "", nil
	}
	if !json.Valid(result) {
		return "", validationErr("result must be JSON")
	}
	res := redact.Tokens(string(result))
	if len(res) > model.MaxLinkResultBytes {
		return "", validationErr(fmt.Sprintf("result is larger than %d MiB", model.MaxLinkResultBytes>>20))
	}
	return res, nil
}

// RecordLateLinkResult keeps the result of a command whose caller had stopped waiting, and puts
// comment on its task. The command stays timed out or cancelled, as its caller was told. Only the
// first late result counts: ptm-link may send one again.
func (s *Store) RecordLateLinkResult(ctx context.Context, id string, ok bool, result json.RawMessage, comment string) error {
	res, err := cleanLinkResult(result)
	if err != nil {
		return err
	}
	if res == "" {
		res = "{}"
	}
	return s.withTx(ctx, func(tx *Tx) error {
		c, err := scanLinkCommand(tx.QueryRowContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands WHERE id = ? AND owner_id = ?`, id, tx.userID))
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundErr(fmt.Sprintf("link command %s not found", id))
		}
		if err != nil {
			return err
		}
		if (c.Status != model.CommandTimedOut && c.Status != model.CommandCancelled) || len(c.Result) > 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE link_commands SET result_json = ? WHERE id = ? AND owner_id = ?`, res, id, tx.userID); err != nil {
			return err
		}
		if ok {
			if err := recordIntegrationBranchesTx(ctx, tx, c, res); err != nil {
				return err
			}
		}
		if c.TaskKey == "" || comment == "" {
			return nil
		}
		_, err = addCommentTx(ctx, tx, c.ProjectKey, c.TaskKey, clipRunes(redact.Text(comment), 4000), model.OwnerAgent, "ptm-link")
		return err
	})
}

// StoppedLinkCommands lists the commands sent to machine that ended since then without their
// result, because their caller timed out or went away, and that ptm-link should stop.
func (s *Store) StoppedLinkCommands(ctx context.Context, machine string, since time.Time) ([]string, error) {
	var out []string
	err := s.withReadTx(ctx, func(tx *Tx) error {
		out = nil
		rows, err := tx.QueryContext(ctx, `SELECT id, kind, status FROM link_commands
			WHERE owner_id = ? AND machine = ? AND status IN ('timed_out', 'cancelled') AND dispatched_at <> '' AND finished_at > ?
			ORDER BY finished_at, id`, tx.userID, machine, since.UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, kind, status string
			if err := rows.Scan(&id, &kind, &status); err != nil {
				return err
			}
			if status == model.CommandTimedOut || !model.FinishesAlone(kind) {
				out = append(out, id)
			}
		}
		return rows.Err()
	})
	return out, err
}

// scrubWorkerToken blanks a runner.launch payload's worker token (PTM-494) once its command has
// finished: nothing needs it again, and the stored command must not keep a live credential.
func scrubWorkerToken(payload json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(payload, &m) != nil || len(m["worker_mcp"]) == 0 {
		return payload
	}
	var w map[string]any
	if json.Unmarshal(m["worker_mcp"], &w) != nil || w == nil {
		return payload
	}
	w["token"] = "[redacted]"
	b, err := json.Marshal(w)
	if err != nil {
		return payload
	}
	m["worker_mcp"] = b
	out, err := json.Marshal(m)
	if err != nil {
		return payload
	}
	return out
}

// LastLinkCommand returns the command of one of kinds queued last for a dispatch run, or nil.
func (s *Store) LastLinkCommand(ctx context.Context, runID int64, kinds ...string) (*model.LinkCommand, error) {
	if len(kinds) == 0 {
		return nil, validationErr("a command kind is required")
	}
	var out *model.LinkCommand
	err := s.withReadTx(ctx, func(tx *Tx) error {
		args := []any{runID, tx.userID}
		for _, k := range kinds {
			args = append(args, k)
		}
		c, err := scanLinkCommand(tx.QueryRowContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands
			WHERE run_id = ? AND owner_id = ? AND kind IN (?`+strings.Repeat(", ?", len(kinds)-1)+`) ORDER BY rowid DESC LIMIT 1`, args...))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err == nil {
			out = &c
		}
		return err
	})
	return out, err
}

// GetLinkCommand returns one of the user's commands.
func (s *Store) GetLinkCommand(ctx context.Context, id string) (model.LinkCommand, error) {
	var out model.LinkCommand
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		out, err = scanLinkCommand(tx.QueryRowContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands WHERE id = ? AND owner_id = ?`, id, tx.userID))
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundErr(fmt.Sprintf("link command %s not found", id))
		}
		return err
	})
	return out, err
}

const (
	// linkCommandTextKept is how long a finished command keeps what it said: its payload (a
	// prompt, say), result and error.
	linkCommandTextKept = 30 * 24 * time.Hour
	// linkCommandsKept is how long its row is kept, which says what ran where and when.
	linkCommandsKept = 90 * 24 * time.Hour
)

// PruneLinkCommands blanks the text of the user's commands that finished more than
// linkCommandTextKept before now, and deletes those older than linkCommandsKept. It leaves commands
// that have not finished, and those of a dispatch run that is still open and may read them again.
func (s *Store) PruneLinkCommands(ctx context.Context, now time.Time) (blanked, deleted int64, err error) {
	const old = ` WHERE owner_id = ? AND status NOT IN ('queued', 'dispatched') AND finished_at <> '' AND finished_at < ?
		AND NOT EXISTS (SELECT 1 FROM dispatch_runs r WHERE r.id = link_commands.run_id AND r.state NOT IN ('succeeded', 'failed', 'cancelled'))`
	before := func(age time.Duration) string { return now.Add(-age).UTC().Format(time.RFC3339Nano) }
	err = s.withTx(ctx, func(tx *Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM link_commands`+old, tx.userID, before(linkCommandsKept))
		if err != nil {
			return err
		}
		if deleted, err = res.RowsAffected(); err != nil {
			return err
		}
		res, err = tx.ExecContext(ctx, `UPDATE link_commands SET payload_json = '{}', result_json = '', error = ''`+old+
			` AND (payload_json <> '{}' OR result_json <> '' OR error <> '')`, tx.userID, before(linkCommandTextKept))
		if err != nil {
			return err
		}
		blanked, err = res.RowsAffected()
		return err
	})
	return blanked, deleted, err
}
