package remote

import (
	"context"
	"errors"
	"fmt"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// Dispatch requests (PTM-398). The web UI and CLI run in ptm serve, which cannot reach ptm-link,
// so they record what the user asked for in dispatch_requests (PTM-396). This server, which
// drives the orchestrator, picks the requests up and carries them out: Dispatch, Cancel, Retry
// or Redirect. A request about a run waits for any event the run is handling.

// DefaultDispatchRequestPoll is how often the server looks for new dispatch requests.
const DefaultDispatchRequestPoll = 2 * time.Second

// requestStaleAfter: a request still working after this long (its server stopped mid-way) is
// picked up again. Launching a run can wait minutes on ptm-link.
const requestStaleAfter = 15 * time.Minute

// drainRequests claims every user's new dispatch requests and carries each out in the background.
func (a *App) drainRequests(ctx context.Context) {
	users, err := a.requestUsers(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			a.logf("dispatch requests: %v", err)
		}
		return
	}
	for _, u := range users {
		a.mu.RLock()
		conn := a.conn
		a.mu.RUnlock()
		if conn == nil {
			return
		}
		st := store.ForUser(conn, u)
		reqs, err := st.ClaimDispatchRequests(ctx, requestStaleAfter, 20)
		if err != nil {
			a.logf("dispatch requests of user %d: %v", u, err)
			continue
		}
		for _, r := range reqs {
			a.carryOut(u, r)
		}
	}
}

// requestUsers lists the users with a dispatch request to pick up.
func (a *App) requestUsers(ctx context.Context) ([]int64, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.conn == nil {
		return nil, nil
	}
	stale := time.Now().UTC().Add(-requestStaleAfter).Format(time.RFC3339Nano)
	rows, err := a.conn.QueryContext(ctx, `SELECT DISTINCT owner_id FROM dispatch_requests
		WHERE state = ? OR (state = ? AND updated_at < ?)`, model.RequestPending, model.RequestWorking, stale)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// carryOut runs one claimed request and records its outcome on it.
func (a *App) carryOut(user int64, r model.DispatchRequest) {
	what := fmt.Sprintf("request %d (%s)", r.ID, r.Action)
	f := func(ctx context.Context, o *dispatch.Orchestrator) error {
		run, err := execRequest(ctx, o, r)
		var result *int64
		if run.ID != 0 {
			result = &run.ID
		}
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		st, serr := a.userStore(user)
		if serr != nil {
			return serr
		}
		if _, cerr := st.CompleteDispatchRequest(ctx, r.ID, result, msg); cerr != nil {
			return cerr
		}
		return err
	}
	if r.RunID != nil {
		a.runEvent(user, *r.RunID, what, f)
		return
	}
	a.background(user, what, f, nil, nil)
}

// execRequest does what one request asks.
func execRequest(ctx context.Context, o *dispatch.Orchestrator, r model.DispatchRequest) (model.DispatchRun, error) {
	tg := dispatch.Target{Band: r.Payload.Band, Provider: r.Payload.Provider, Model: r.Payload.Model, Effort: r.Payload.Effort}
	runID := int64(0)
	if r.RunID != nil {
		runID = *r.RunID
	}
	switch r.Action {
	case model.RequestDispatch:
		return o.Dispatch(ctx, dispatch.Request{Project: r.ProjectKey, Task: r.TaskKey, ParentBranch: r.Payload.ParentBranch,
			Script: r.Payload.Script, Target: tg})
	case model.RequestCancel:
		return o.Cancel(ctx, runID, r.Payload.Reason)
	case model.RequestRetry:
		return o.Retry(ctx, runID, tg)
	case model.RequestRedirect:
		return o.Redirect(ctx, runID, tg, r.Payload.Reason)
	}
	return model.DispatchRun{}, model.NewAppError(model.ErrCodeValidation, "unknown dispatch request action "+r.Action, "")
}

// userStore is the user's store over the current connection.
func (a *App) userStore(user int64) (*store.Store, error) {
	a.mu.RLock()
	conn := a.conn
	a.mu.RUnlock()
	if conn == nil {
		return nil, model.NewAppError(model.ErrCodeGeneral, "database unavailable", "")
	}
	return store.ForUser(conn, user), nil
}
