package dispatch

import (
	"context"
	"time"

	"ptm/internal/model"
)

// settleReads bounds how often TurnEnded reads a thread that still shows as running.
const settleReads = 5

// TurnEnded handles a dispatched session whose turn ended; last is its final message. Unless
// the worker already reported the turn with ptm_finish, it counts as the worker finishing (or,
// while it resolves a merge conflict, as the conflict being resolved: git.resume checks that),
// except when the thread shows the provider's quota stopped it: Antigravity sends no StopFailure hook, so such a turn looks like any other
// and would be verified and sent back to a model that cannot answer (PTM-425). Claude reports
// its limits through that hook, so its threads are not read.
func (o *Orchestrator) TurnEnded(ctx context.Context, runID int64, last string) (model.DispatchRun, error) {
	ctx, run, release, err := o.enter(ctx, runID)
	defer release()
	if err != nil {
		return run, err
	}
	finished, err := o.Store.TakeFinishedTurn(ctx, runID)
	if err != nil || finished {
		return run, err // ptm_finish already reported this turn
	}
	if !workerTurn(run.State) || run.ThreadID == "" {
		return run, nil // only a launched worker's own turn counts
	}
	if run.Adapter == model.AdapterT3 && run.Provider != "claude" {
		if st, ok := o.settled(ctx, run); ok && st.State == model.RunnerStateRateLimited {
			return o.RateLimited(ctx, run.ID, orDefault(st.Error, "rate limited"), st.ResumeAt)
		}
	}
	return o.WorkerFinished(ctx, runID, TurnEndReport(last))
}

// workerTurn reports whether a run in state waits for its worker to end a turn.
func workerTurn(state string) bool {
	return state == model.RunRunning || state == model.RunResolvingConflict
}

// settled reads run's thread once its turn is over: T3 records a failed turn a moment after
// the harness's Stop hook fires, so a thread still running is read again. ok is false when the
// thread could not be read.
func (o *Orchestrator) settled(ctx context.Context, run model.DispatchRun) (st model.RunnerStatus, ok bool) {
	delay := o.SettleDelay
	if delay <= 0 {
		delay = 2 * time.Second
	}
	for read := 1; ; read++ {
		st, err := o.inspect(ctx, run)
		if err != nil {
			return st, false
		}
		if st.State != model.RunnerStateRunning || read == settleReads {
			return st, true
		}
		select {
		case <-ctx.Done():
			return st, false
		case <-time.After(delay):
		}
	}
}
