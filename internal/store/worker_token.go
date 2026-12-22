package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"ptm/internal/model"
)

// Worker tokens (PTM-335) are API tokens scoped to one task's worker profile. The remote
// server accepts one only on /mcp?worker=<its task>, acting as its agent; everything else is
// refused. A worker token stops working when it is revoked or expires, when its task is
// closed or deleted, and, if it is bound to a dispatch run, when that run ends.
const (
	// WorkerTokenPrefix starts every worker token. It is not followed by hex, so scans for
	// user tokens (ptm_ + 64 hex) never pick a worker token up.
	WorkerTokenPrefix = "ptm_w_"
	// DefaultWorkerTokenTTL is a worker token's lifetime when none is given.
	DefaultWorkerTokenTTL = 24 * time.Hour
	// MaxWorkerTokenTTL is the longest lifetime a worker token may have.
	MaxWorkerTokenTTL = 7 * 24 * time.Hour
)

// WorkerScope is what a worker token may reach: one task's worker profile, as one agent.
type WorkerScope struct {
	TaskID  int64
	TaskKey string
	// RunID is the dispatch run the token is bound to, or 0.
	RunID int64
	Agent string
}

// WorkerTokenInput describes a new worker token.
type WorkerTokenInput struct {
	// TaskKey is the full key of a leaf task the actor owns that is not done or cancelled.
	TaskKey string
	// Agent is the team name the worker acts as; default "worker-<task key, lower case>".
	Agent string
	Name  string
	// RunID, when set, binds the token to an active dispatch run of the task.
	RunID int64
	// TTL defaults to DefaultWorkerTokenTTL and may not exceed MaxWorkerTokenTTL.
	TTL time.Duration
}

// DefaultWorkerAgent is the agent name a worker of task key acts as by default.
func DefaultWorkerAgent(taskKey string) string {
	return "worker-" + strings.ToLower(strings.TrimSpace(taskKey))
}

func normalizeWorkerAgent(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	bad := name == "" || len(name) > 24
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			bad = true
		}
	}
	if bad {
		return "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid agent name %q", name),
			"Use up to 24 letters, digits or dashes, or leave it out for worker-<task>.")
	}
	return name, nil
}

func generateWorkerToken() (string, error) {
	b := make([]byte, tokenRandomBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return WorkerTokenPrefix + hex.EncodeToString(b), nil
}

// CreateWorkerToken issues a worker token for one of the actor's own tasks. The plaintext is
// returned only here.
func (a *Accounts) CreateWorkerToken(ctx context.Context, actor model.User, in WorkerTokenInput) (model.NewAPIToken, error) {
	if in.TTL < 0 {
		return model.NewAPIToken{}, model.NewAppError(model.ErrCodeValidation, "token lifetime must be positive", "")
	}
	if in.TTL == 0 {
		in.TTL = DefaultWorkerTokenTTL
	}
	if in.TTL > MaxWorkerTokenTTL {
		return model.NewAPIToken{}, model.NewAppError(model.ErrCodeValidation,
			"a worker token can live at most 7 days", "Pass a shorter ttl, such as 24h.")
	}
	key := strings.ToUpper(strings.TrimSpace(in.TaskKey))
	if key == "" {
		return model.NewAPIToken{}, model.NewAppError(model.ErrCodeValidation, "worker task is required", "Give a task key such as LOW-12.")
	}
	token, err := generateWorkerToken()
	if err != nil {
		return model.NewAPIToken{}, err
	}
	var out model.NewAPIToken
	err = a.withTx(ctx, func(tx *sql.Tx) error {
		user, err := userByIDTx(ctx, tx, actor.ID)
		if err != nil {
			return err
		}
		if user.Disabled {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("user %q is disabled", user.Handle), "")
		}
		var taskID int64
		var taskKey, status string
		var children int
		err = tx.QueryRowContext(ctx, `
			SELECT t.id, t.key, t.status, (SELECT COUNT(*) FROM tasks c WHERE c.parent_id = t.id AND c.status != 'cancelled')
			FROM tasks t JOIN projects p ON p.id = t.project_id
			WHERE p.owner_id = ? AND UPPER(t.key) = ?`, actor.ID, key).Scan(&taskID, &taskKey, &status, &children)
		if errors.Is(err, sql.ErrNoRows) {
			return model.NewAppError(model.ErrCodeNotFound, fmt.Sprintf("task %q not found", in.TaskKey), "")
		}
		if err != nil {
			return err
		}
		if children > 0 {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s has subtasks; a worker works on one leaf task", taskKey), "")
		}
		if status == string(model.StatusDone) || status == string(model.StatusCancelled) {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is %s", taskKey, status), "")
		}
		agent := DefaultWorkerAgent(taskKey)
		if strings.TrimSpace(in.Agent) != "" {
			if agent, err = normalizeWorkerAgent(in.Agent); err != nil {
				return err
			}
		}
		var runID any
		if in.RunID != 0 {
			var state string
			err := tx.QueryRowContext(ctx, `SELECT state FROM dispatch_runs WHERE id = ? AND task_id = ?`, in.RunID, taskID).Scan(&state)
			if errors.Is(err, sql.ErrNoRows) {
				return model.NewAppError(model.ErrCodeNotFound, fmt.Sprintf("run %d of %s not found", in.RunID, taskKey), "")
			}
			if err != nil {
				return err
			}
			if runEnded(state) {
				return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("run %d has ended (%s)", in.RunID, state), "")
			}
			runID = in.RunID
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = "worker " + taskKey
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO api_tokens(user_id, name, token_hash, token_prefix, created_at, expires_at,
				worker_task_id, worker_run_id, worker_agent)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			user.ID, name, HashToken(token), token[:len(WorkerTokenPrefix)+8], a.nowString(),
			a.now().UTC().Add(in.TTL).Format(time.RFC3339Nano), taskID, runID, agent)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		out.APIToken, err = tokenByIDTx(ctx, tx, id, a.now())
		return err
	})
	if err != nil {
		return model.NewAPIToken{}, err
	}
	out.Token = token
	return out, nil
}

func runEnded(state string) bool {
	return state == "succeeded" || state == "failed" || state == "cancelled"
}

// AuthenticateScoped resolves a bearer token to its active user and, for a worker token, its
// scope (nil for a user token). Any failure, including a worker token whose task is closed
// or whose run has ended, is the same UNAUTHORIZED error.
func (a *Accounts) AuthenticateScoped(ctx context.Context, token string) (model.User, *WorkerScope, error) {
	token = strings.TrimSpace(token)
	if !strings.HasPrefix(token, TokenPrefix) || len(token) > maxTokenLength {
		return model.User{}, nil, errUnauthorized()
	}
	var tokenID, userID int64
	var expires, revoked, lastUsed string
	var taskID, runID sql.NullInt64
	var agent, taskKey, taskStatus, runState string
	err := a.db.QueryRowContext(ctx, `
		SELECT k.id, k.user_id, COALESCE(k.expires_at, ''), COALESCE(k.revoked_at, ''), COALESCE(k.last_used_at, ''),
			k.worker_task_id, k.worker_run_id, k.worker_agent, COALESCE(t.key, ''), COALESCE(t.status, ''), COALESCE(r.state, '')
		FROM api_tokens k
		LEFT JOIN tasks t ON t.id = k.worker_task_id
		LEFT JOIN dispatch_runs r ON r.id = k.worker_run_id
		WHERE k.token_hash = ?`, HashToken(token)).
		Scan(&tokenID, &userID, &expires, &revoked, &lastUsed, &taskID, &runID, &agent, &taskKey, &taskStatus, &runState)
	if errors.Is(err, sql.ErrNoRows) {
		return model.User{}, nil, errUnauthorized()
	}
	if err != nil {
		return model.User{}, nil, err
	}
	now := a.now().UTC()
	if revoked != "" || expiredAt(expires, now) {
		return model.User{}, nil, errUnauthorized()
	}
	var scope *WorkerScope
	isWorker := strings.HasPrefix(token, WorkerTokenPrefix)
	if taskID.Valid != isWorker {
		return model.User{}, nil, errUnauthorized()
	}
	if taskID.Valid {
		if taskKey == "" || taskStatus == string(model.StatusDone) || taskStatus == string(model.StatusCancelled) {
			return model.User{}, nil, errUnauthorized()
		}
		if runID.Valid && (runState == "" || runEnded(runState)) {
			return model.User{}, nil, errUnauthorized()
		}
		scope = &WorkerScope{TaskID: taskID.Int64, TaskKey: taskKey, RunID: runID.Int64, Agent: agent}
	}
	user, err := userByIDTx(ctx, a.db, userID)
	if err != nil || user.Disabled {
		if err != nil && !isAppCode(err, model.ErrCodeNotFound) {
			return model.User{}, nil, err
		}
		return model.User{}, nil, errUnauthorized()
	}
	if t, perr := time.Parse(time.RFC3339Nano, lastUsed); lastUsed == "" || perr != nil || now.Sub(t) >= lastUsedGranularity {
		// Best effort: a failed bookkeeping write must not fail the request.
		_, _ = a.db.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`,
			now.Format(time.RFC3339Nano), tokenID)
	}
	return user, scope, nil
}
