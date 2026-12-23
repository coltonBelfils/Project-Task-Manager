package mcp

import (
	"context"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// isRunAgent reports whether the caller is the run's worker.
func isRunAgent(ctx context.Context, run *model.DispatchRun) bool {
	a := strings.TrimSpace(store.AgentFrom(ctx))
	return a != "" && strings.EqualFold(a, run.AgentName)
}

// escalatedRun returns the run a ptm_update change set escalates: its worker's escalate goes to
// the run after the update commits. Anyone else's stays an ordinary one, which the store
// refuses while the run's agent holds the task. Every other status change of a dispatched task
// is refused by the store.
func (s *Server) escalatedRun(ctx context.Context, projKey string, it coreUpdateItem) (*model.DispatchRun, error) {
	if it.Action != "escalate" {
		return nil, nil
	}
	run, err := s.store.ActiveDispatchRun(ctx, projKey, it.Task)
	if err != nil || run == nil || !isRunAgent(ctx, run) {
		return nil, err
	}
	return run, nil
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
		rep := model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: items[i].Reason}
		if e := items[i].Evidence; e != nil {
			rep.Evidence = e.Output
		}
		s.opts.WorkerFinished(run.ID, rep)
	}
}
