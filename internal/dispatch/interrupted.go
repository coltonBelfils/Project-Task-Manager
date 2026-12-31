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

// note sets run's status note unless it says so already.
func (o *Orchestrator) note(ctx context.Context, run model.DispatchRun, text string) error {
	if run.StatusNote == text {
		return nil
	}
	_, err := o.transition(ctx, run, Transition{Set: withNote(text)})
	return err
}

// await records that run waits for the result of command c ("" = none), and since when its
// machine is away ("" = it is not).
func (o *Orchestrator) await(ctx context.Context, run model.DispatchRun, c, offlineSince, text string) error {
	_, err := o.transition(ctx, run, Transition{Set: withNote(text), Meta: func(m *model.RunMeta) { m.AwaitCommand, m.OfflineSince = c, offlineSince }})
	return err
}

// resumeStep continues a run left verifying or merging: with the result of its last command if
// there is one, by waiting while that command is still open, else by repeating the step.
func (o *Orchestrator) resumeStep(ctx context.Context, run model.DispatchRun) error {
	c, err := o.Store.LastCommand(ctx, run.ID, model.RunStepCommands...)
	if err != nil {
		return err
	}
	if online, since := o.machineOnline(run.Machine); !online {
		if run.Meta.OfflineSince != "" {
			return nil
		}
		gone := since.UTC().Format(time.RFC3339)
		if c != nil && sentIn(run, c) {
			return o.await(ctx, run, c.ID, gone, "waiting for "+c.Machine+" to reconnect and finish "+c.Kind)
		}
		return o.await(ctx, run, "", gone, "waiting for "+run.Machine+" to reconnect")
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
	if run.Meta.AwaitCommand != c.ID || run.Meta.OfflineSince != "" {
		return o.await(ctx, run, c.ID, "", "waiting for "+c.Machine+" to finish "+c.Kind)
	}
	since, err := time.Parse(time.RFC3339Nano, run.UpdatedAt)
	limit := time.Duration(c.TimeoutSec)*time.Second + StuckAfter
	if err != nil || o.now().Sub(since) < limit {
		return err
	}
	reason := fmt.Sprintf("the server stopped during %s, and %s did not report its result within %s", c.Kind, run.Machine, limit)
	if launchLost(run) {
		if c.Kind == model.LinkCmdRunnerLaunch {
			reason += "; check whether a worker is running there before you dispatch it again"
		}
		_, err = o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: reason})
		return err
	}
	if c.Kind == model.LinkCmdGitMerge || c.Kind == model.LinkCmdGitResume {
		reason += fmt.Sprintf("; check whether %s already has the work before you dispatch it again", run.ParentBranch)
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return err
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
		next := stepRunning
		if merging { // a merge that failed its checks went back to verifying first
			next = stepConflict
		}
		_, err := o.transition(ctx, run, Transition{To: next, Set: withNote("sent back to the worker"),
			Meta: func(m *model.RunMeta) { m.MergePaused = next == stepConflict }})
		return true, err
	case !merging && c.Kind == model.LinkCmdVerifyRun && sentIn(run, c):
		if run.Meta.ReadOnly {
			return false, nil // checkReadOnly re-checks zero edits and tears down without merging
		}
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

// launchLost reports whether run was left launching by a server that stopped: a launch under way
// holds the task, so nobody else sees the run in that state.
func launchLost(run model.DispatchRun) bool {
	return run.State == model.RunLaunching || run.State == model.RunOrphaned && run.ThreadID == ""
}

// settleLaunch continues a lost launch (PTM-975) from the last command it sent. It waits for a
// command that is still open, since a second launch beside it could start a second worker, and
// takes the worker of a runner.launch that succeeded. Without one the launch is repeated, or for
// an orphaned run the lost worker relaunched.
func (o *Orchestrator) settleLaunch(ctx context.Context, run model.DispatchRun) error {
	c, err := o.Store.LastCommand(ctx, run.ID, model.RunLaunchCommands...)
	if err != nil {
		return err
	}
	if c != nil && (c.Status == model.CommandQueued || c.Status == model.CommandDispatched) {
		return o.awaitStep(ctx, run, c)
	}
	ended := c != nil && c.Kind == model.LinkCmdRunnerLaunch
	if ended && (c.Status == model.CommandSucceeded || run.State == model.RunLaunching) {
		var p model.RunnerLaunchPayload
		if err := json.Unmarshal(c.Payload, &p); err != nil {
			return fmt.Errorf("payload of %s: %w", c.ID, err)
		}
		if run, err = o.launched(ctx, run, p, c.Outcome()); err != nil || run.State != model.RunRunning {
			return err
		}
	} else if run.ThreadID != "" { // launched, whatever became of the command
		if run, err = o.transition(ctx, run, Transition{To: stepRunning}); err != nil {
			return err
		}
	}
	if run.State == model.RunRunning {
		st, err := o.inspect(ctx, run) // its worker may have ended since
		if err != nil {
			return err
		}
		return o.reconcileStatus(ctx, run, st)
	}
	if run.State == model.RunOrphaned {
		return o.reconcileStatus(ctx, run, model.RunnerStatus{State: model.RunnerStateMissing, Error: "it was still launching"})
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return err
	}
	_, err = o.launch(ctx, run, t, o.previousRun(ctx, run))
	return err
}

// sentIn reports whether c was sent since run last changed, so in the step it is in now. The
// only change recovery makes meanwhile is to record that run waits for c.
func sentIn(run model.DispatchRun, c *model.LinkCommand) bool {
	if run.Meta.AwaitCommand == c.ID {
		return true
	}
	sent, err := time.Parse(time.RFC3339Nano, c.CreatedAt)
	changed, err2 := time.Parse(time.RFC3339Nano, run.UpdatedAt)
	return err == nil && err2 == nil && !sent.Before(changed)
}
