package dispatch

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"ptm/internal/model"
)

// Auto-dispatch (PTM-422): in a project whose dispatch mode is auto, each Tick starts the ready
// leaves a small model can take, on free (expense tier E0) models only. It never asks the user
// for anything: a task that would need an approval, has no free candidate, or cannot run now is
// left for a later tick or for a person to dispatch.

// autoLaunchCooldown is how long auto-dispatch leaves a project alone after one of its runs
// could not be launched: a broken machine or checkout would otherwise fail one ready task,
// and ask the user about it, on every tick.
const autoLaunchCooldown = 10 * time.Minute

// errNeedsUser says an unattended start would have had to wait for the user, so nothing was made.
var errNeedsUser = errors.New("the run would need the user's approval")

func (o *Orchestrator) lockTask(project, task string) (unlock func()) {
	if o.LockTask == nil {
		return func() {}
	}
	return o.LockTask(project, task)
}

func (o *Orchestrator) autoDispatch(ctx context.Context) error {
	projects, err := o.Store.AutoProjects(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range projects {
		if err := o.autoDispatchProject(ctx, p); err != nil {
			errs = append(errs, errors.New("auto-dispatch "+p+": "+err.Error()))
		}
	}
	return errors.Join(errs...)
}

func (o *Orchestrator) autoDispatchProject(ctx context.Context, project string) error {
	settings, err := o.Store.Settings(ctx, project)
	if err != nil {
		return err
	}
	if settings.Mode != model.DispatchAuto || settings.DispatchPaused {
		return nil
	}
	ready, err := o.Store.Ready(ctx, project)
	if err != nil {
		return err
	}
	ready = slices.DeleteFunc(ready, func(t model.Task) bool { return !model.WorkerReady(t) })
	// A task with verify_cmds merges by itself; one without waits for the user's review.
	slices.SortStableFunc(ready, func(a, b model.Task) int {
		switch {
		case needsReview(a) == needsReview(b):
			return 0
		case needsReview(a):
			return 1
		}
		return -1
	})
	for _, t := range ready {
		full, err := o.autoFull(ctx, project, settings)
		if err != nil || full {
			return err
		}
		if err := o.autoStart(ctx, project, t.Key); err != nil {
			return errors.New(t.Key + ": " + err.Error())
		}
	}
	return nil
}

// autoFull reports whether the project may not start another run now: it is at its parallel
// cap, or a launch failed recently.
func (o *Orchestrator) autoFull(ctx context.Context, project string, settings model.DispatchSettings) (bool, error) {
	runs, err := o.Store.Runs(ctx, project, "", false)
	if err != nil {
		return false, err
	}
	active := 0
	since := o.now().Add(-autoLaunchCooldown)
	for _, r := range runs {
		if !model.RunStateTerminal(r.State) {
			active++
		}
		if r.ErrorCode == strings.ToUpper(TriggerLaunch) {
			if at, err := time.Parse(time.RFC3339Nano, r.CreatedAt); err == nil && at.After(since) {
				return true, nil
			}
		}
	}
	return active >= settings.MaxParallelRuns, nil
}

// autoStart starts one ready task unattended, if it can start now.
func (o *Orchestrator) autoStart(ctx context.Context, project, key string) error {
	defer o.lockTask(project, key)()
	t, err := o.Store.Task(ctx, project, key)
	if err != nil || t.Status != model.StatusTodo {
		return err
	}
	// Only first attempts: a task with an earlier run was cancelled, rejected or failed, and
	// what happens next is the user's call.
	if runs, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, false); err != nil || len(runs) > 0 {
		return err
	}
	plan, err := o.route(ctx, t, routeOpts{explore: true, freeOnly: true, onlineOnly: true})
	if err != nil || plan.Deferred {
		return err
	}
	_, err = o.start(ctx, t, plan, plan.Candidates[0], startOpts{unattended: true})
	if errors.Is(err, errNeedsUser) {
		return nil
	}
	return err
}
