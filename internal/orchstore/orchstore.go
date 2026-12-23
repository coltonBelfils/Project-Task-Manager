// Package orchstore gives the dispatch orchestrator its view of a user's Store. It sits between
// the two, so that neither store nor dispatch imports the other.
package orchstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// Store adapts a user's store.Store to dispatch.Store, the narrow view the dispatch
// orchestrator (PTM-297) needs. Agent-side writes act as the run's pre-claimed agent.
type Store struct{ S *store.Store }

var _ dispatch.Store = Store{}

func (o Store) Task(ctx context.Context, project, key string) (model.Task, error) {
	d, err := o.S.GetTask(ctx, project, key)
	return d.Task, err
}

func (o Store) ProjectRoot(ctx context.Context, project string) (string, error) {
	p, err := o.S.GetProject(ctx, project)
	return p.RootPath, err
}

func (o Store) Settings(ctx context.Context, project string) (model.DispatchSettings, error) {
	return o.S.GetDispatchSettings(ctx, project)
}

func (o Store) Profiles(ctx context.Context, project string) ([]model.ModelProfile, error) {
	return o.S.ListModelProfiles(ctx, store.ModelProfileFilter{ProjectKey: project})
}

func (o Store) Health(ctx context.Context) ([]model.ProviderHealth, error) {
	return o.S.ListProviderHealth(ctx)
}

func (o Store) Machines(ctx context.Context) ([]model.MachineCapabilities, error) {
	return o.S.ListMachineCapabilities(ctx)
}

func (o Store) Agents(ctx context.Context, project string) ([]model.Agent, error) {
	return o.S.ListAgents(ctx, project)
}

func (o Store) Runs(ctx context.Context, project, task string, activeOnly bool) ([]model.DispatchRun, error) {
	return o.S.ListDispatchRuns(ctx, store.DispatchRunFilter{ProjectKey: project, TaskKey: task, ActiveOnly: activeOnly, Limit: 1000})
}

func (o Store) Run(ctx context.Context, id int64) (model.DispatchRun, error) {
	return o.S.GetDispatchRun(ctx, id)
}

func (o Store) CreateRun(ctx context.Context, in model.NewDispatchRun) (model.DispatchRun, error) {
	return o.S.CreateDispatchRun(ctx, in)
}

func (o Store) UpdateRun(ctx context.Context, id int64, p model.DispatchRunPatch) (model.DispatchRun, error) {
	return o.S.UpdateDispatchRun(ctx, id, p)
}

func (o Store) TakeFinishedTurn(ctx context.Context, runID int64) (bool, error) {
	return o.S.TakeFinishedTurn(ctx, runID)
}

func (o Store) LastCommand(ctx context.Context, runID int64, kinds ...string) (*model.LinkCommand, error) {
	return o.S.LastLinkCommand(ctx, runID, kinds...)
}

// Claim joins agent to the project's team without a session (the launched session binds to it
// later) and starts the task as that agent.
func (o Store) Claim(ctx context.Context, project, task, agent, machine string) error {
	if _, err := o.S.JoinTeam(ctx, model.JoinRequest{Project: project, Name: agent, Machine: machine}); err != nil {
		return fmt.Errorf("join %s: %w", agent, err)
	}
	if _, err := o.S.StartTask(store.WithAgent(ctx, agent), project, task, true, model.OwnerAgent, agent); err != nil {
		_ = o.S.LeaveTeam(store.AsOrchestrator(ctx), agent)
		return fmt.Errorf("start %s as %s: %w", task, agent, err)
	}
	return nil
}

// asRunAgent acts on a run's task as its agent, which only the orchestrator may do while the run
// is open.
func asRunAgent(ctx context.Context, agent string) context.Context {
	return store.WithAgent(store.AsOrchestrator(ctx), agent)
}

// Join joins agent to the project's team without a session or a task (a consult's agent).
func (o Store) Join(ctx context.Context, project, agent, machine string) error {
	if _, err := o.S.JoinTeam(ctx, model.JoinRequest{Project: project, Name: agent, Machine: machine}); err != nil {
		return fmt.Errorf("join %s: %w", agent, err)
	}
	return nil
}

// Release hands the task back to todo (if agent still holds it) and removes agent from the team.
func (o Store) Release(ctx context.Context, project, task, agent, reason string) error {
	if agent == "" {
		return nil
	}
	if task != "" {
		if d, err := o.S.GetTask(ctx, project, task); err == nil && d.Status == model.StatusInProgress &&
			strings.EqualFold(d.ClaimedBy, agent) {
			if _, err := o.S.ReleaseTask(asRunAgent(ctx, agent), project, task, reason, model.OwnerAgent, agent); err != nil {
				return err
			}
		}
	}
	if err := o.S.LeaveTeam(store.AsOrchestrator(ctx), agent); err != nil && !orchNotFound(err) {
		return err
	}
	return nil
}

// Complete completes task as agent. A task that is done already is left as it is, so a run whose
// server stopped right after completing it can go on.
func (o Store) Complete(ctx context.Context, project, task, agent, resolution string) error {
	if t, err := o.Task(ctx, project, task); err == nil && t.Status == model.StatusDone {
		return nil
	}
	_, err := o.S.CompleteTask(asRunAgent(ctx, agent), project, task, resolution, false, false, true, model.OwnerAgent, agent)
	return err
}

func (o Store) Ancestors(ctx context.Context, project, task string) ([]model.BranchAncestor, error) {
	tasks, err := o.S.TaskAncestors(ctx, project, task)
	return model.BranchAncestors(tasks), err
}

func (o Store) MergeStrategy(ctx context.Context, project string) (string, error) {
	return o.S.MergeStrategy(ctx, project)
}

func (o Store) AwaitPR(ctx context.Context, project, task, agent string, pr dispatch.PullRequest, resolution string) error {
	_, err := o.S.AwaitPullRequest(asRunAgent(ctx, agent), project, task, pr.Repo, pr.Number, pr.URL, resolution, model.OwnerAgent, agent)
	return err
}

// Ask creates a for:user decision that the given tasks wait on, as ptm_ask does.
func (o Store) Ask(ctx context.Context, project string, q dispatch.Question) (string, error) {
	var desc strings.Builder
	desc.WriteString(strings.TrimSpace(q.Context))
	if len(q.Options) > 0 {
		desc.WriteString("\n\nOptions:")
		for i, opt := range q.Options {
			fmt.Fprintf(&desc, "\n%d) %s", i+1, opt)
		}
	}
	var key string
	err := o.S.RunInTx(ctx, func(ctx context.Context) error {
		t, err := o.S.CreateTask(ctx, store.CreateTaskInput{ProjectKey: project, Title: q.Title, Description: desc.String(),
			Kind: model.KindDecision, OwnerRole: model.OwnerUser, ActorRole: model.OwnerAgent, ActorName: "ptm-dispatch"})
		if err != nil {
			return err
		}
		key = t.Key
		for _, b := range q.Blocks {
			if _, _, err := o.S.AddDependency(ctx, project, b, t.Key, model.OwnerAgent, "ptm-dispatch"); err != nil {
				return fmt.Errorf("blocks %s: %w", b, err)
			}
		}
		return nil
	})
	return key, err
}

// MarkEscalated records that run failed for its model's capability (Store.MarkRunEscalated).
func (o Store) MarkEscalated(ctx context.Context, runID int64, reason string) error {
	return o.S.MarkRunEscalated(ctx, runID, reason)
}

func (o Store) Comment(ctx context.Context, project, task, body string) error {
	_, err := o.S.AddComment(ctx, project, task, body, model.OwnerAgent, "ptm-dispatch")
	return err
}

func (o Store) CoolPool(ctx context.Context, pool, note, resumeAt string) error {
	_, err := o.S.ReportProviderRateLimited(ctx, pool, model.ProviderScopeGlobal, note, resumeAt)
	return err
}

// RecordRunUsage records a hookless run's token usage (its running total) from runner.inspect.
func (o Store) RecordRunUsage(ctx context.Context, runID int64, usage model.UsageDelta) error {
	return o.S.RecordDispatchRunUsage(ctx, runID, usage)
}

func (o Store) AutoProjects(ctx context.Context) ([]string, error) {
	return o.S.ListAutoDispatchProjects(ctx)
}

func (o Store) Ready(ctx context.Context, project string) ([]model.Task, error) {
	role := model.OwnerAgent
	return o.S.GetReady(ctx, store.ReadyOptions{ProjectKey: project, Filter: store.ListTasksFilter{OwnerRole: &role}})
}

func orchNotFound(err error) bool {
	var ae *model.AppError
	return errors.As(err, &ae) && ae.Code == model.ErrCodeNotFound
}

// Withdraw cancels an open decision the orchestrator raised, such as a run's approval, when the
// user cancelled the run it was about. It acts for the user, so only the user's own controls
// (dispatch requests) may reach it. task, which waited on the decision, stops doing so: a
// cancelled prerequisite is not a done one, so it would block the task for good. One the user
// cancelled themselves is closed already and keeps blocking.
func (o Store) Withdraw(ctx context.Context, project, task, key, reason string) error {
	const actor = "ptm-dispatch (user request)"
	return o.S.RunInTx(ctx, func(ctx context.Context) error {
		d, err := o.S.GetTask(ctx, project, key)
		if err != nil {
			return err
		}
		if d.Status == model.StatusDone || d.Status == model.StatusCancelled {
			return nil
		}
		if _, _, err = o.S.CancelTask(ctx, project, key, reason, false, model.OwnerUser, actor); err != nil {
			return err
		}
		if !slices.ContainsFunc(d.Dependents, func(t model.TaskRef) bool { return t.Key == task }) {
			return nil
		}
		_, _, err = o.S.RemoveDependency(ctx, project, task, key, model.OwnerUser, actor)
		return err
	})
}

// Answer resolves an open decision the orchestrator raised with the user's answer, when the user
// acted on it through their own controls (dispatch requests), such as retrying a failed run.
func (o Store) Answer(ctx context.Context, project, key, answer string) error {
	d, err := o.S.GetTask(ctx, project, key)
	if err != nil {
		return err
	}
	if d.Status == model.StatusDone || d.Status == model.StatusCancelled {
		return nil
	}
	_, err = o.S.CompleteTask(ctx, project, key, answer, true, false, true, model.OwnerUser, "ptm-dispatch (user request)")
	return err
}

func (o Store) SpendOn(ctx context.Context, day string) (model.DaySpend, error) {
	return o.S.SpendOn(ctx, day)
}

func (o Store) UsageOn(ctx context.Context, day string) ([]model.UsageDelta, error) {
	return o.S.UsageOn(ctx, day)
}

func (o Store) EstimateRunCostUSD(ctx context.Context, provider, model string, band int) (float64, bool, error) {
	return o.S.EstimateRunCostUSD(ctx, provider, model, band)
}
