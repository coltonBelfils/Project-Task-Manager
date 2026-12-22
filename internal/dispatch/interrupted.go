package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"ptm/internal/model"
)

// A verify or merge runs on the run's machine while the server waits for its result. When the
// server stops meanwhile, the run stays verifying or merging with nobody handling it, and
// ptm-link still finishes the command and stores its result (PTM-911). Tick then continues
// such a run from the last command it sent. It holds the run while it does, as every other
// handler does, so a run it finds in one of these states is not being handled.

// waitingFor is the status note of a run that waits for the result of command c.
func waitingFor(c *model.LinkCommand) string {
	return "waiting for " + c.Machine + " to finish " + c.Kind
}

// waitingToReconnect is waitingFor while the machine is away.
func waitingToReconnect(c *model.LinkCommand) string {
	return "waiting for " + c.Machine + " to reconnect and finish " + c.Kind
}

// note sets run's status note unless it says so already, so its updated_at is when it began to.
func (o *Orchestrator) note(ctx context.Context, run model.DispatchRun, note string) error {
	if run.StatusNote == note {
		return nil
	}
	_, err := o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{StatusNote: &note, ExpectState: run.State, ExpectErrorCode: &run.ErrorCode})
	return err
}

// resumeStep continues a run left verifying or merging: with the result of its last command if
// there is one, by waiting while that command is still open, else by repeating the step.
func (o *Orchestrator) resumeStep(ctx context.Context, run model.DispatchRun) error {
	c, err := o.Store.LastCommand(ctx, run.ID, model.RunStepCommands...)
	if err != nil {
		return err
	}
	if !o.online(run.Machine) {
		if c != nil && sentIn(run, c) {
			return o.note(ctx, run, waitingToReconnect(c))
		}
		return o.note(ctx, run, "waiting for "+run.Machine+" to reconnect")
	}
	if c != nil && (c.Status == model.CommandQueued || c.Status == model.CommandDispatched) {
		return o.awaitStep(ctx, run, c)
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return err
	}
	if c != nil && c.Status == model.CommandSucceeded {
		if done, err := o.useResult(ctx, run, t, c); done || err != nil {
			return err
		}
	}
	if run.State == model.RunVerifying {
		_, err = o.check(ctx, run, t)
		return err
	}
	// Repeating a merge that landed changes nothing: ptm-link finds the work in the parent.
	res, m, err := o.gitMerge(ctx, run, t)
	if err == nil && res.ErrorCode == "MERGE_IN_PROGRESS" { // the lost merge had stopped on conflicts
		res, m, err = o.gitResume(ctx, run, t)
		_, err = o.afterResume(ctx, run, t, res, m, err)
		return err
	}
	_, err = o.afterMerge(ctx, run, t, res, m, err)
	return err
}

// awaitStep waits for the result of c, which ptm-link may still be working on: a second verify
// or merge beside it could break both. The wait counts from when the machine was seen with the
// command open, and past the command's own timeout the user decides.
func (o *Orchestrator) awaitStep(ctx context.Context, run model.DispatchRun, c *model.LinkCommand) error {
	if run.StatusNote != waitingFor(c) {
		return o.note(ctx, run, waitingFor(c))
	}
	since, err := time.Parse(time.RFC3339Nano, run.UpdatedAt)
	limit := time.Duration(c.TimeoutSec)*time.Second + StuckAfter
	if err != nil || o.now().Sub(since) < limit {
		return err
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return err
	}
	reason := fmt.Sprintf("the server stopped during %s, and %s did not report its result within %s", c.Kind, run.Machine, limit)
	if c.Kind == model.LinkCmdGitMerge || c.Kind == model.LinkCmdGitResume {
		reason += fmt.Sprintf("; check whether %s already has the work before you dispatch it again", run.ParentBranch)
	}
	_, err = o.giveUp(ctx, run, Failure{Trigger: TriggerMerge, Reason: reason}, o.history(ctx, t))
	return err
}

// useResult continues run with the result of c, its last command. It reports false when c
// belongs to an earlier step, so the interrupted one must be repeated.
func (o *Orchestrator) useResult(ctx context.Context, run model.DispatchRun, t model.Task, c *model.LinkCommand) (bool, error) {
	merging := run.State == model.RunMerging
	switch {
	case c.Kind == model.LinkCmdRunnerDeliver:
		if !sentIn(run, c) {
			return false, nil
		}
		// The worker has the failure or the conflict: only the run's state is behind.
		next := model.RunRunning
		if merging {
			mc, err := o.Store.LastCommand(ctx, run.ID, model.LinkCmdGitMerge, model.LinkCmdGitResume)
			if err != nil {
				return true, err
			}
			var m model.MergeResult
			if mc != nil {
				_ = json.Unmarshal(mc.Result, &m)
			}
			if m.Status != model.MergeStatusVerifyFailed {
				next = model.RunResolvingConflict
			}
		}
		_, err := o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: &next, ExpectState: run.State, ExpectErrorCode: &run.ErrorCode,
			StatusNote: ptr("sent back to the worker")})
		return true, err
	case !merging && c.Kind == model.LinkCmdVerifyRun && sentIn(run, c):
		var v model.VerifyResult
		if json.Unmarshal(c.Result, &v) != nil || v.Status == "" && !v.Passed {
			return false, nil
		}
		_, err := o.verified(ctx, run, t, v)
		return true, err
	case merging && slices.Contains([]string{model.LinkCmdGitMerge, model.LinkCmdGitResume}, c.Kind) && sentIn(run, c):
		var m model.MergeResult
		if json.Unmarshal(c.Result, &m) != nil || strings.TrimSpace(m.Status) == "" {
			return false, nil
		}
		after := o.afterMerge
		if c.Kind == model.LinkCmdGitResume {
			after = o.afterResume
		}
		_, err := after(ctx, run, t, model.LinkCommandResult{CommandID: c.ID, OK: true, Status: c.Status, Result: c.Result}, m, nil)
		return true, err
	}
	return false, nil
}

// sentIn reports whether c was sent since run last changed, so in the step it is in now. The
// only change recovery makes meanwhile is a note that names c.
func sentIn(run model.DispatchRun, c *model.LinkCommand) bool {
	if run.StatusNote == waitingFor(c) || run.StatusNote == waitingToReconnect(c) {
		return true
	}
	sent, err := time.Parse(time.RFC3339Nano, c.CreatedAt)
	changed, err2 := time.Parse(time.RFC3339Nano, run.UpdatedAt)
	return err == nil && err2 == nil && !sent.Before(changed)
}
