package remote

import (
	"context"
	"fmt"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// remoteDispatch adapts dispatch.Orchestrator to mcp.DispatchBackend for one authenticated user.
type remoteDispatch struct {
	app         *App
	user        int64
	setDeadline func(time.Duration)
}

func toDispatchTarget(tg model.DispatchTarget) dispatch.Target {
	return dispatch.Target{Band: tg.Band, Provider: tg.Provider, Model: tg.Model, Effort: tg.Effort}
}

func (d *remoteDispatch) Info(ctx context.Context, project, callerAgent string, filter model.DispatchInfoFilter) (model.DispatchInfo, error) {
	return d.app.orchestrator(d.user).Info(ctx, project, callerAgent, filter)
}

func (d *remoteDispatch) Preview(ctx context.Context, callerAgent, project, task string, target model.DispatchTarget, readOnly bool) (model.DispatchPlanView, error) {
	return d.app.orchestrator(d.user).PreviewForAgent(ctx, callerAgent, project, task, toDispatchTarget(target), readOnly)
}

func (d *remoteDispatch) kickLaunch(run model.DispatchRun) {
	if run.State != model.RunQueued {
		return
	}
	id := run.ID
	d.app.background(d.user, fmt.Sprintf("launch run %d", id), func(ctx context.Context, o *dispatch.Orchestrator) error {
		_, err := o.LaunchQueued(ctx, id)
		return err
	}, nil, nil)
}

func (d *remoteDispatch) Start(ctx context.Context, callerAgent, project string, tasks []string, target model.DispatchTarget, parentBranch string, readOnly bool) (model.DispatchStartResult, error) {
	o := d.app.orchestrator(d.user)
	tg := toDispatchTarget(target)
	res := model.DispatchStartResult{Runs: make([]model.DispatchRun, 0, len(tasks))}
	var firstErr error
	for _, tk := range tasks {
		run, err := o.DispatchForAgent(ctx, callerAgent, dispatch.Request{
			Project:      project,
			Task:         tk,
			ParentBranch: parentBranch,
			Target:       tg,
			ReadOnly:     readOnly,
			AsyncLaunch:  true,
		})
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			code := ""
			if ae, ok := err.(*model.AppError); ok {
				code = ae.Code
			}
			res.Errors = append(res.Errors, model.DispatchTaskError{Task: tk, Error: err.Error(), Code: code})
			continue
		}
		d.kickLaunch(run)
		res.Runs = append(res.Runs, run)
	}
	if len(res.Runs) == 0 && firstErr != nil {
		return res, firstErr
	}
	if info, err := o.Info(ctx, project, callerAgent, model.DispatchInfoFilter{}); err == nil {
		res.Limits = info.Limits
	}
	return res, nil
}

func (d *remoteDispatch) Runs(ctx context.Context, project, task string, runID int64, activeOnly bool, limit int) ([]model.DispatchRun, error) {
	st := store.ForUser(d.app.conn, d.user)
	if runID > 0 {
		r, err := st.GetDispatchRun(ctx, runID)
		if err != nil {
			return nil, err
		}
		return []model.DispatchRun{r}, nil
	}
	return st.ListDispatchRuns(ctx, store.DispatchRunFilter{ProjectKey: project, TaskKey: task, ActiveOnly: activeOnly, Limit: limit})
}

func (d *remoteDispatch) Cancel(ctx context.Context, callerAgent string, runID int64, reason string) (model.DispatchRun, error) {
	if d.setDeadline != nil {
		d.setDeadline(60 * time.Second)
	}
	return d.app.orchestrator(d.user).CancelForAgent(ctx, callerAgent, runID, reason)
}

func (d *remoteDispatch) Retry(ctx context.Context, callerAgent string, runID int64, target model.DispatchTarget) (model.DispatchRun, error) {
	run, err := d.app.orchestrator(d.user).RetryForAgent(ctx, callerAgent, runID, toDispatchTarget(target), true)
	if err != nil {
		return run, err
	}
	d.kickLaunch(run)
	return run, nil
}

func (d *remoteDispatch) Redirect(ctx context.Context, callerAgent string, runID int64, target model.DispatchTarget, reason string) (model.DispatchRun, error) {
	if d.setDeadline != nil {
		d.setDeadline(60 * time.Second)
	}
	run, err := d.app.orchestrator(d.user).RedirectForAgent(ctx, callerAgent, runID, toDispatchTarget(target), reason, true)
	if err != nil {
		return run, err
	}
	d.kickLaunch(run)
	return run, nil
}
