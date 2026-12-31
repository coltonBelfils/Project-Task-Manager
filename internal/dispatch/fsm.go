package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"ptm/internal/model"
)

// A run's lifecycle (PTM-865). Every change the orchestrator makes to a run goes through
// transition: it refuses a move nextSteps does not list, makes the move only if the run is still
// where the caller read it, and then clears away what the run was waiting for in the step it left.

// Step is where a run is in its lifecycle: its state, and what it waits for within that state.
type Step struct {
	State string
	Phase model.RunPhase
}

func (s Step) String() string {
	if s.Phase == "" {
		return s.State
	}
	return s.State + "/" + string(s.Phase)
}

func stepOf(run model.DispatchRun) Step { return Step{run.State, run.Phase} }

var (
	stepQueued         = Step{State: model.RunQueued}
	stepLinkUpdating   = Step{model.RunQueued, model.PhaseLinkUpdating}
	stepApproval       = Step{State: model.RunAwaitingApproval}
	stepLaunching      = Step{State: model.RunLaunching}
	stepRunning        = Step{State: model.RunRunning}
	stepVerifying      = Step{State: model.RunVerifying}
	stepReviewing      = Step{model.RunVerifying, model.PhaseReviewing}
	stepAwaitingReview = Step{model.RunVerifying, model.PhaseAwaitingReview}
	stepMerging        = Step{State: model.RunMerging}
	stepMergeQueued    = Step{model.RunMerging, model.PhaseMergeQueued}
	stepConflict       = Step{State: model.RunResolvingConflict}
	stepEscalating     = Step{State: model.RunEscalating}
	stepFailingOver    = Step{State: model.RunFailingOver}
	stepPaused         = Step{State: model.RunPausedRateLimit}
	stepOrphaned       = Step{State: model.RunOrphaned}
	stepSucceeded      = Step{State: model.RunSucceeded}
	stepFailed         = Step{State: model.RunFailed}
	stepCancelled      = Step{State: model.RunCancelled}
)

// nextSteps are the moves a run can make. Staying in a step (a new note, say) is always allowed,
// and the three final steps have no next one.
var nextSteps = map[Step][]Step{
	stepApproval:     {stepQueued, stepCancelled}, // nothing ran, so it cannot fail
	stepQueued:       {stepLaunching, stepFailed, stepCancelled},
	stepLinkUpdating: {stepLaunching, stepFailed, stepCancelled},
	// A server that stops during a launch leaves the run launching with its worker at work.
	stepLaunching: {stepRunning, stepLinkUpdating, stepVerifying, stepSucceeded, stepEscalating, stepFailingOver, stepOrphaned, stepFailed, stepCancelled},
	// Consults and scripts succeed without a merge.
	stepRunning: {stepVerifying, stepSucceeded, stepEscalating, stepFailingOver, stepOrphaned, stepFailed, stepCancelled},
	// Read-only verification runs succeed directly after verifying without merging.
	stepVerifying:      {stepRunning, stepReviewing, stepAwaitingReview, stepMerging, stepSucceeded, stepEscalating, stepFailed, stepCancelled},
	stepReviewing:      {stepVerifying, stepAwaitingReview, stepEscalating, stepFailed, stepCancelled},
	stepAwaitingReview: {stepMerging, stepEscalating, stepFailed, stepCancelled},
	stepMerging:        {stepVerifying, stepMergeQueued, stepConflict, stepSucceeded, stepEscalating, stepFailed, stepCancelled},
	stepMergeQueued:    {stepMerging, stepEscalating, stepFailed, stepCancelled},
	stepConflict:       {stepMerging, stepEscalating, stepFailingOver, stepOrphaned, stepFailed, stepCancelled},
	// A run that escalates or fails over ends when its successor starts.
	stepEscalating:  {stepFailed, stepCancelled},
	stepFailingOver: {stepPaused, stepFailed, stepCancelled},
	stepPaused:      {stepFailed, stepCancelled},
	stepOrphaned:    {stepRunning, stepConflict, stepSucceeded, stepEscalating, stepFailingOver, stepFailed, stepCancelled},
}

// CanMove reports whether a run may go from one step to another.
func CanMove(from, to Step) bool { return from == to || slices.Contains(nextSteps[from], to) }

// ErrIllegalMove is a transition nextSteps does not allow: a bug in the orchestrator. It is not
// the conflict of losing a race (moved), so it is always reported.
var ErrIllegalMove = errors.New("illegal dispatch run transition")

// Transition is one change to a run.
type Transition struct {
	To   Step // the zero Step stays where the run is
	Set  model.DispatchRunPatch
	Meta func(*model.RunMeta)
	// By is the consult or reviewer run whose end makes this change: it ends by itself, so
	// clearing away the step's other runs leaves it alone.
	By int64
}

func withNote(text string) model.DispatchRunPatch { return model.DispatchRunPatch{StatusNote: &text} }

// transition makes one change to run, which must be as the caller last read it: an error for
// which moved is true says something else changed it first.
func (o *Orchestrator) transition(ctx context.Context, run model.DispatchRun, tr Transition) (model.DispatchRun, error) {
	from, to := stepOf(run), tr.To
	if to == (Step{}) {
		to = from
	}
	if !CanMove(from, to) {
		return run, fmt.Errorf("%w: run %d from %s to %s", ErrIllegalMove, run.ID, from, to)
	}
	meta := run.Meta
	if to != from {
		meta.OfflineSince, meta.AwaitCommand = "", ""
		if workerTurn(from.State) && (to.State == model.RunVerifying || to.State == model.RunMerging) {
			meta.ResumedOnce = false // it finished the turn it was resumed in
		}
	}
	if tr.Meta != nil {
		tr.Meta(&meta)
	}
	p := tr.Set
	p.State, p.Phase, p.ExpectState, p.ExpectPhase = &to.State, &to.Phase, from.State, &from.Phase
	if meta != run.Meta {
		p.Meta = &meta
	}
	out, err := o.Store.UpdateRun(ctx, run.ID, p)
	if err != nil {
		return run, err
	}
	if to != from {
		o.leave(ctx, from, out, tr.By)
	}
	return out, nil
}

// leave clears away what run waited for in the step it has just left: its reviewer or consult,
// the decision only the user could make about it, and a merge it will not finish. What fails is
// said on the task, since the run has moved on.
func (o *Orchestrator) leave(ctx context.Context, from Step, run model.DispatchRun, by int64) {
	why := "dispatch run " + itoa(run.ID) + " is " + stepOf(run).String()
	if run.StatusNote != "" {
		why += " (" + run.StatusNote + ")"
	}
	withdraw := func(key string) {
		if key == "" {
			return
		}
		if err := o.Store.Withdraw(ctx, run.ProjectKey, run.TaskKey, key, why); err != nil {
			_ = o.Store.Comment(ctx, run.ProjectKey, run.TaskKey, fmt.Sprintf("%s is moot, since %s, but ptm could not withdraw it: %s", key, why, err))
		}
	}
	if model.RunStateTerminal(run.State) {
		withdraw(run.Meta.AwayTaskKey)
	}
	switch from {
	case stepApproval:
		if run.State == model.RunCancelled {
			withdraw(run.ApprovalTaskKey)
		}
	case stepAwaitingReview:
		if run.State != model.RunMerging {
			withdraw(run.ReviewTaskKey)
		}
	case stepReviewing, stepEscalating:
		o.withdrawConsults(ctx, run, by, why)
	}
	switch run.State {
	case model.RunMerging, model.RunResolvingConflict, model.RunOrphaned:
	default:
		if run.Meta.MergePaused {
			if _, err := o.abortMerge(ctx, run); err != nil {
				_ = o.Store.Comment(ctx, run.ProjectKey, run.TaskKey, fmt.Sprintf("Dispatch run %d ended with a merge open in %s, and ptm could not abort it: %s",
					run.ID, run.WorktreePath, err))
			}
		}
	}
}

// withdrawConsults stops the active consults and reviewers of run, leaving out run by.
func (o *Orchestrator) withdrawConsults(ctx context.Context, run model.DispatchRun, by int64, why string) {
	runs, err := o.Store.Runs(ctx, run.ProjectKey, run.TaskKey, true)
	if err != nil {
		return
	}
	for _, r := range runs {
		if r.Role != model.RoleConsult || r.ParentRunID == nil || *r.ParentRunID != run.ID || r.ID == by {
			continue
		}
		if r.ThreadID != "" {
			_, _ = o.cmd(ctx, r, model.LinkCmdRunnerCancel, model.RunnerCancelPayload{Handle: handle(r), Reason: model.StopUser}, nil)
		}
		_, _ = o.transition(ctx, r, Transition{To: stepCancelled, Set: withNote("withdrawn: " + why)})
		o.leaveConsult(ctx, r)
	}
}

// abortMerge aborts the merge that stopped on conflicts in run's worktree. The work it was
// merging was committed before it began.
func (o *Orchestrator) abortMerge(ctx context.Context, run model.DispatchRun) (model.DispatchRun, error) {
	res, err := o.cmd(ctx, run, model.LinkCmdGitResume, model.GitResumePayload{Abort: true, GitMergePayload: model.GitMergePayload{
		Agent: run.AgentName, WorktreeDir: run.WorktreePath, Branch: run.TaskBranch, ParentBranch: run.ParentBranch, TaskKey: run.TaskKey,
		RepoDir: o.machineRepo(ctx, run.ProjectKey, run.Machine).RootPath}}, nil)
	if err != nil {
		return run, err
	}
	if !res.OK {
		return run, errors.New(cmdError(res))
	}
	return o.transition(ctx, run, Transition{Meta: func(m *model.RunMeta) { m.MergePaused = false }})
}

// saveWork leaves run's worktree clean with its work committed, before the run is handed on or
// ends: it commits what the worker changed, or aborts a merge that stopped on conflicts.
func (o *Orchestrator) saveWork(ctx context.Context, run model.DispatchRun, t model.Task, why string) (model.DispatchRun, error) {
	if run.Meta.MergePaused {
		return o.abortMerge(ctx, run)
	}
	return run, o.checkpoint(ctx, run, t, why)
}
