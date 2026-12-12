package mcp

import (
	"context"
	"strings"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// A dispatched task belongs to its run until the run ends: the orchestrator verifies, merges
// and completes it through the store, never through these tools (PTM-409). A worker in a
// harness session has the full ptm MCP, so these guards keep it from completing or dropping
// its own task, and route its escalation to the run.

// refuseDispatched refuses a change to a task a dispatch run is working, whoever calls: ptm_done,
// ptm_resolve, ptm_delete and the hidden legacy status tools (PTM-424, PTM-452). With subtree it
// also refuses when a run works any descendant (a cascading delete or cancel).
func (s *Server) refuseDispatched(ctx context.Context, projKey, ref string, subtree bool) error {
	return s.store.RefuseActiveDispatch(ctx, projKey, ref, subtree)
}

// isRunAgent reports whether the caller is the run's worker.
func isRunAgent(ctx context.Context, run *model.DispatchRun) bool {
	a := strings.TrimSpace(store.AgentFrom(ctx))
	return a != "" && strings.EqualFold(a, run.AgentName)
}

// dispatchedUpdate checks a ptm_update change set against the task's dispatch run. Nobody may
// release, cancel, block, reopen or unblock a task under an open run: the self-reported agent
// name is no proof of who calls, so the refusal does not depend on it (PTM-452), and the user
// stops a run through the dispatch controls. A cancel also checks the subtree it cancels. The
// run's worker's escalate is passed to the run after the update commits (the returned run);
// anyone else's escalate stays an ordinary one, which the store refuses while the run's agent
// holds the task.
func (s *Server) dispatchedUpdate(ctx context.Context, projKey string, it coreUpdateItem) (*model.DispatchRun, error) {
	switch it.Action {
	case "release", "cancel", "block", "reopen", "unblock":
		return nil, s.refuseDispatched(ctx, projKey, it.Task, it.Action == "cancel")
	case "escalate":
		run, _, err := s.store.ActiveDispatchRun(ctx, projKey, it.Task, false)
		if err != nil || run == nil || !isRunAgent(ctx, run) {
			return nil, err
		}
		return run, nil
	}
	return nil, nil
}

// reportEscalations hands the escalations of dispatched workers to their runs.
func (s *Server) reportEscalations(runs []*model.DispatchRun, items []coreUpdateItem) {
	if s.opts.WorkerFinished == nil {
		return
	}
	for i, run := range runs {
		if run == nil {
			continue
		}
		rep := dispatch.Report{Outcome: dispatch.OutcomeEscalate, Reason: items[i].Reason}
		if e := items[i].Evidence; e != nil {
			rep.Evidence = e.Output
		}
		s.opts.WorkerFinished(run.ID, rep)
	}
}
