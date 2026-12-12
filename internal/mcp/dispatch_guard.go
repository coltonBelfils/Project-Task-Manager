package mcp

import (
	"context"
	"fmt"
	"strings"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// A dispatched task belongs to its run until the run ends: the orchestrator verifies, merges
// and completes it through the store, never through these tools (PTM-409). A worker in a
// harness session has the full ptm MCP, so these guards keep it from completing or dropping
// its own task, and route its escalation to the run.

// activeRun returns the task's open dispatch run, or nil.
func (s *Server) activeRun(ctx context.Context, projKey, ref string) (*model.DispatchRun, string, error) {
	_, key, err := s.store.ResolveTaskRef(ctx, projKey, ref)
	if err != nil {
		return nil, "", err
	}
	runs, err := s.store.ListDispatchRuns(ctx, store.DispatchRunFilter{TaskKey: key, ActiveOnly: true, Limit: 1})
	if err != nil || len(runs) == 0 {
		return nil, key, err
	}
	return &runs[0], key, nil
}

// refuseDispatched refuses a task a dispatch run is working: ptm_done, and the hidden legacy
// status tools, which cannot identify the caller and so refuse everyone (PTM-424).
func (s *Server) refuseDispatched(ctx context.Context, projKey, ref string) error {
	run, key, err := s.activeRun(ctx, projKey, ref)
	if err != nil || run == nil {
		return err
	}
	return model.NewAppError(model.ErrCodeConflict,
		fmt.Sprintf("%s is being worked by dispatch run %d (%s): ptm verifies, merges and completes it", key, run.ID, run.State),
		"If you are its worker, end your turn with a short report; to give up, ptm_update {action: \"escalate\", reason}. "+
			"Only the user can stop a dispatch run (web UI).")
}

// isRunAgent reports whether the caller is the run's worker.
func isRunAgent(ctx context.Context, run *model.DispatchRun) bool {
	a := strings.TrimSpace(store.AgentFrom(ctx))
	return a != "" && strings.EqualFold(a, run.AgentName)
}

// dispatchedUpdate checks a ptm_update change set against the task's dispatch run. The run's
// worker may not release, cancel, block, reopen or unblock its task; its escalate is passed to
// the run after the update commits (the returned run). Everyone else is unaffected.
func (s *Server) dispatchedUpdate(ctx context.Context, projKey string, it coreUpdateItem) (*model.DispatchRun, error) {
	switch it.Action {
	case "release", "cancel", "block", "reopen", "unblock", "escalate":
	default:
		return nil, nil
	}
	run, key, err := s.activeRun(ctx, projKey, it.Task)
	if err != nil || run == nil || !isRunAgent(ctx, run) {
		return nil, err
	}
	if it.Action == "escalate" {
		return run, nil
	}
	return nil, model.NewAppError(model.ErrCodeConflict,
		fmt.Sprintf("%s is your dispatched task (run %d): you cannot %s it", key, run.ID, it.Action),
		"End your turn with a short report when you are done; to give up, ptm_update {action: \"escalate\", reason}.")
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
