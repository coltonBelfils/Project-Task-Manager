package mcp

import (
	"context"
	"testing"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

// PTM-409: a dispatched worker in a harness session has the full ptm MCP. It must not
// complete or drop its own task; its escalate goes to the run.
func TestDispatchedTaskGuards(t *testing.T) {
	base, _ := feedbackServer(t)
	type finished struct {
		run int64
		rep dispatch.Report
	}
	var got []finished
	full := NewServer(base.store, Options{ActorRole: model.OwnerAgent, ActorName: "fb-agent",
		WorkerFinished: func(runID int64, rep dispatch.Report) { got = append(got, finished{runID, rep}) }})
	task := addTask(t, full, map[string]any{"title": "dispatched"})
	for _, name := range []string{"cedar", "oak"} {
		mustToolJSON(t, full, "ptm_team", map[string]any{"project": "FB", "action": "join", "name": name}, nil)
	}
	mustToolJSON(t, full, "ptm_start", map[string]any{"project": "FB", "task": task.Key, "agent": "cedar"}, nil)
	run, err := full.store.CreateDispatchRun(context.Background(), model.NewDispatchRun{ProjectKey: "FB", TaskKey: task.Key,
		AgentName: "cedar", Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}

	// ptm_done in every form, by the worker or anyone else, is refused.
	for _, args := range []map[string]any{
		{"project": "FB", "task": task.Key, "resolution": "did it", "agent": "cedar"},
		{"project": "FB", "task": task.Key, "resolution": "did it"},
		{"project": "FB", "items": []map[string]any{{"task": task.Key, "resolution": "did it"}}, "agent": "cedar"},
	} {
		expectToolAppError(t, full, "ptm_done", args, model.ErrCodeConflict)
	}
	expectToolAppError(t, full, "ptm_resolve", map[string]any{"project": "FB", "task": task.Key, "resolution": "x", "agent": "cedar"}, model.ErrCodeConflict)
	// PTM-452: the refusal does not trust the self-reported agent name: the run's agent, another
	// agent and a caller without one are all refused.
	for _, action := range []string{"release", "cancel", "block", "reopen", "unblock"} {
		for _, agent := range []string{"cedar", "oak", ""} {
			one := map[string]any{"project": "FB", "task": task.Key, "action": action, "reason": "r"}
			many := map[string]any{"project": "FB", "items": []map[string]any{{"task": task.Key, "action": action, "reason": "r"}}}
			if agent != "" {
				one["agent"], many["agent"] = agent, agent
			}
			expectToolAppError(t, full, "ptm_update", one, model.ErrCodeConflict)
			expectToolAppError(t, full, "ptm_update", many, model.ErrCodeConflict)
		}
	}
	for _, args := range []map[string]any{
		{"project": "FB", "task": task.Key},
		{"project": "FB", "task": task.Key, "force": true, "agent": "cedar"},
	} {
		expectToolAppError(t, full, "ptm_delete", args, model.ErrCodeConflict)
	}
	if d := taskNow(t, full, task.Key); d.Task.Status != model.StatusInProgress || d.Task.ClaimedBy != "cedar" {
		t.Fatalf("task after refused calls: %+v", d.Task)
	}
	if len(got) != 0 {
		t.Fatalf("nothing reported yet: %+v", got)
	}

	// Another agent's escalate stays an ordinary one (the store refuses it: cedar holds the task)
	// and never reaches the run; the worker's goes to its run.
	expectToolAppError(t, full, "ptm_update", map[string]any{"project": "FB", "task": task.Key, "action": "escalate", "reason": "looked hard", "agent": "oak"}, model.ErrCodeConflict)
	if len(got) != 0 {
		t.Fatalf("another agent's escalate reached the run: %+v", got)
	}
	mustToolJSON(t, full, "ptm_update", map[string]any{"project": "FB", "task": task.Key, "action": "escalate", "reason": "too hard",
		"evidence": map[string]any{"output": "go test failed"}, "agent": "cedar"}, nil)
	if len(got) != 1 || got[0].run != run.ID || got[0].rep.Outcome != dispatch.OutcomeEscalate || got[0].rep.Reason != "too hard" || got[0].rep.Evidence != "go test failed" {
		t.Fatalf("worker escalate: %+v", got)
	}

	// Once the run ends, ptm_done works again.
	if _, err := full.store.UpdateDispatchRun(context.Background(), run.ID, model.DispatchRunPatch{State: ptrTo(model.RunFailed)}); err != nil {
		t.Fatal(err)
	}
	mustToolJSON(t, full, "ptm_done", map[string]any{"project": "FB", "task": task.Key, "resolution": "finished by hand", "agent": "cedar"}, nil)
}

// PTM-424: the hidden legacy status tools are still callable and cannot identify the caller, so
// they refuse any status change on a dispatched task, whoever calls.
func TestDispatchedTaskLegacyStatusTools(t *testing.T) {
	s, _ := feedbackServer(t)
	task := addTask(t, s, map[string]any{"title": "dispatched"})
	mustToolJSON(t, s, "ptm_team", map[string]any{"project": "FB", "action": "join", "name": "cedar"}, nil)
	mustToolJSON(t, s, "ptm_start", map[string]any{"project": "FB", "task": task.Key, "agent": "cedar"}, nil)
	run, err := s.store.CreateDispatchRun(context.Background(), model.NewDispatchRun{ProjectKey: "FB", TaskKey: task.Key,
		AgentName: "cedar", Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}

	for _, tool := range []string{"ptm_block", "ptm_unblock", "ptm_cancel", "ptm_reopen"} {
		args := map[string]any{"project": "FB", "task": task.Key}
		if tool == "ptm_block" || tool == "ptm_cancel" {
			args["reason"] = "r"
		}
		expectToolAppError(t, s, tool, args, model.ErrCodeConflict)
	}
	// ptm_batch_update has no status fields: a status change is not accepted at all.
	for _, field := range []string{"action", "status"} {
		callTool(t, s, 1, "ptm_batch_update", map[string]any{"project": "FB", "items": []map[string]any{{"task": task.Key, field: "cancel"}}})
	}
	if d := taskNow(t, s, task.Key); d.Task.Status != model.StatusInProgress || d.Task.ClaimedBy != "cedar" {
		t.Fatalf("task after refused calls: %+v", d.Task)
	}

	// Without a run (here, one that ended) the same calls work.
	if _, err := s.store.UpdateDispatchRun(context.Background(), run.ID, model.DispatchRunPatch{State: ptrTo(model.RunFailed)}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		tool string
		want model.Status
	}{{"ptm_block", model.StatusBlocked}, {"ptm_unblock", model.StatusInProgress}, {"ptm_cancel", model.StatusCancelled}, {"ptm_reopen", model.StatusTodo}} {
		args := map[string]any{"project": "FB", "task": task.Key, "agent": "cedar"}
		if c.tool == "ptm_block" {
			args["reason"] = "r"
		}
		mustToolJSON(t, s, c.tool, args, nil)
		if d := taskNow(t, s, task.Key); d.Task.Status != c.want {
			t.Fatalf("after %s: status %s, want %s", c.tool, d.Task.Status, c.want)
		}
	}
}

// PTM-452: a cascading delete, a cancel or a done with complete_children of a parent is refused
// while a run works one of its descendants, and works again once the run ends.
func TestDispatchedTaskSubtree(t *testing.T) {
	s, _ := feedbackServer(t)
	parent := addTask(t, s, map[string]any{"title": "parent"})
	child := addTask(t, s, map[string]any{"title": "dispatched child", "parent": parent.Key})
	run, err := s.store.CreateDispatchRun(context.Background(), model.NewDispatchRun{ProjectKey: "FB", TaskKey: child.Key,
		AgentName: "cedar", Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	expectToolAppError(t, s, "ptm_delete", map[string]any{"project": "FB", "task": parent.Key, "cascade": true}, model.ErrCodeConflict)
	expectToolAppError(t, s, "ptm_update", map[string]any{"project": "FB", "task": parent.Key, "action": "cancel", "reason": "r"}, model.ErrCodeConflict)
	expectToolAppError(t, s, "ptm_cancel", map[string]any{"project": "FB", "task": parent.Key, "reason": "r"}, model.ErrCodeConflict)
	expectToolAppError(t, s, "ptm_done", map[string]any{"project": "FB", "task": parent.Key, "resolution": "r", "complete_children": true}, model.ErrCodeConflict)
	if d := taskNow(t, s, child.Key); d.Task.Status != model.StatusTodo {
		t.Fatalf("child after refused calls: %+v", d.Task)
	}
	if _, err := s.store.UpdateDispatchRun(context.Background(), run.ID, model.DispatchRunPatch{State: ptrTo(model.RunCancelled)}); err != nil {
		t.Fatal(err)
	}
	mustToolJSON(t, s, "ptm_delete", map[string]any{"project": "FB", "task": parent.Key, "cascade": true}, nil)
}

func ptrTo[T any](v T) *T { return &v }
