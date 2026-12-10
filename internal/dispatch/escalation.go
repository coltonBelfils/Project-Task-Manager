package dispatch

import (
	"context"

	"ptm/internal/model"
)

// fail handles a run that cannot finish as it is. (Escalation lands in PTM-365.)
func (o *Orchestrator) fail(ctx context.Context, run model.DispatchRun, f Failure) (model.DispatchRun, error) {
	if f.Trigger != TriggerLaunch && run.Role != model.RoleConsult {
		if t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey); err == nil {
			_ = o.checkpoint(ctx, run, t, "WIP before stopping")
		}
	}
	return o.giveUp(ctx, run, f, "")
}

// brief is what a run must know about the runs before it, appended to the worker packet.
func (o *Orchestrator) brief(ctx context.Context, run model.DispatchRun, t model.Task) (string, error) {
	return "", nil
}

// consultFinished takes a consult's advice.
func (o *Orchestrator) consultFinished(ctx context.Context, run model.DispatchRun, rep Report) (model.DispatchRun, error) {
	return run, nil
}
