package store

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"ptm/internal/model"
)

// dispatchedActions are the ways to end or change the work on a task from outside its run.
func dispatchedActions(s *Store) map[string]func(ctx context.Context, epic, leaf string, role model.OwnerRole) error {
	type action = func(ctx context.Context, epic, leaf string, role model.OwnerRole) error
	out := map[string]action{}
	for name, act := range heldActions(s) {
		switch name {
		case "split", "add a subtask", "add subtasks in a batch", "move a task under it":
		default:
			out[name] = act
		}
	}
	out["unblock"] = func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
		_, err := s.UnblockTask(ctx, "", leaf, role, "")
		return err
	}
	out["reopen"] = func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
		_, err := s.ReopenTask(ctx, "", leaf, role, "")
		return err
	}
	out["release"] = func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
		_, err := s.ReleaseTask(ctx, "", leaf, "x", role, "")
		return err
	}
	out["release claim"] = func(ctx context.Context, _, leaf string, _ model.OwnerRole) error {
		return s.ReleaseClaim(ctx, "", leaf)
	}
	out["move"] = func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
		_, err := s.MoveTask(ctx, "", leaf, "none", role, "")
		return err
	}
	toDST := func(ctx context.Context, key string, role model.OwnerRole) error {
		if _, err := s.GetProject(ctx, "DST"); err != nil {
			if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "DST", Name: "Destination"}); err != nil {
				return err
			}
		}
		_, err := s.MoveTaskToProject(ctx, "", key, "DST", "", role, "")
		return err
	}
	out["move to a project"] = func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
		return toDST(ctx, leaf, role)
	}
	out["move parent to a project"] = func(ctx context.Context, epic, _ string, role model.OwnerRole) error {
		return toDST(ctx, epic, role)
	}
	return out
}

// PTM-848: the store itself refuses, inside the write, so no surface can forget the check and
// no run can start between the check and the write.
func TestActiveRunRefusesTaskChanges(t *testing.T) {
	for name := range dispatchedActions(nil) {
		t.Run(name, func(t *testing.T) {
			s, ctx := setupProject(t)
			join(t, s, "d-run")
			act := dispatchedActions(s)[name]
			epic := add(t, s, ctx, CreateTaskInput{Title: "Epic"})
			leaf := add(t, s, ctx, CreateTaskInput{Title: "Leaf", ParentRef: epic.Key})
			if err := start(s, "d-run", leaf.Key); err != nil {
				t.Fatal(err)
			}
			run, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "RV", TaskKey: leaf.Key, AgentName: "d-run",
				Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
			if err != nil {
				t.Fatal(err)
			}
			for _, role := range []model.OwnerRole{model.OwnerAgent, model.OwnerUser} {
				for _, name := range []string{"d-run", ""} {
					err := act(WithAgent(ctx, name), epic.Key, leaf.Key, role)
					if appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), fmt.Sprintf("%s is being worked by dispatch run %d", leaf.Key, run.ID)) {
						t.Fatalf("%s as %q: %v", role, name, err)
					}
				}
			}
			d, err := s.GetTask(ctx, "", leaf.Key)
			if err != nil || d.Status != model.StatusInProgress || d.ClaimedBy != "d-run" {
				t.Fatalf("refused, but changed: %+v %v", d.Task, err)
			}

			// The orchestrator, and anyone once the run ended, get past the guard: what is left
			// is the ordinary rule for the action (an open task cannot be reopened).
			passes := func(err error) {
				t.Helper()
				if name == "unblock" || name == "reopen" {
					if appCode(err) != model.ErrCodeValidation {
						t.Fatalf("want the ordinary refusal: %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
			if name == "delete" || name == "delete parent" {
				if _, err := s.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunFailed)}); err != nil {
					t.Fatal(err)
				}
				passes(act(WithAgent(ctx, "d-run"), epic.Key, leaf.Key, agent))
				return
			}
			passes(act(WithAgent(AsOrchestrator(ctx), "d-run"), epic.Key, leaf.Key, agent))
		})
	}
}

// A run that starts while the task is being completed either comes after the completion or
// stops it; it never has its task completed under it.
func TestCompletionRacesWithARunStarting(t *testing.T) {
	s, ctx := setupProject(t)
	for i := range 25 {
		tk := add(t, s, ctx, CreateTaskInput{Title: fmt.Sprint("Race ", i)})
		var wg sync.WaitGroup
		var doneErr, runErr error
		var run model.DispatchRun
		wg.Go(func() {
			_, doneErr = s.CompleteTask(ctx, "", tk.Key, "x", false, false, false, model.OwnerUser, "")
		})
		wg.Go(func() {
			run, runErr = s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "RV", TaskKey: tk.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
		})
		wg.Wait()
		if runErr != nil {
			t.Fatal(runErr)
		}
		d, err := s.GetTask(ctx, "", tk.Key)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case doneErr == nil && d.CompletedAt != "" && d.CompletedAt <= run.CreatedAt:
		case appCode(doneErr) == model.ErrCodeConflict && d.Status == model.StatusTodo:
		default:
			t.Fatalf("done: %v, closed %v, run created %s", doneErr, d.CompletedAt, run.CreatedAt)
		}
	}
}

// PTM-499: a run's agent leaving would hand its task back under the live run.
func TestARunsAgentStaysWhileItsRunIsOpen(t *testing.T) {
	s, ctx := setupProject(t)
	join(t, s, "D-run")
	tk := add(t, s, ctx, CreateTaskInput{Title: "Leaf"})
	if err := start(s, "D-run", tk.Key); err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "RV", TaskKey: tk.Key, AgentName: "d-run",
		Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.LeaveTeam(ctx, "D-run"); appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), fmt.Sprintf("dispatch run %d", run.ID)) {
		t.Fatalf("leaving under the run: %v", err)
	}
	if d, err := s.GetTask(ctx, "", tk.Key); err != nil || d.Status != model.StatusInProgress || d.ClaimedBy != "d-run" {
		t.Fatalf("after the refusal: %+v %v", d.Task, err)
	}
	if err := s.LeaveTeam(AsOrchestrator(ctx), "D-run"); err != nil {
		t.Fatalf("the orchestrator: %v", err)
	}

	join(t, s, "d-run")
	if _, err := s.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunFailed)}); err != nil {
		t.Fatal(err)
	}
	if err := s.LeaveTeam(ctx, "d-run"); err != nil {
		t.Fatalf("after the run ended: %v", err)
	}
}

// ptm's own completion of a task whose pull request merged does not wait for the run that
// opened it to be closed.
func TestAMergedPullRequestCompletesATaskUnderItsRun(t *testing.T) {
	s, ctx := setupProject(t)
	tk := add(t, s, ctx, CreateTaskInput{Title: "Leaf"})
	if _, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "RV", TaskKey: tk.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AwaitPullRequest(ctx, "RV", tk.Key, "o/r", 5, "", "", agent, ""); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("anyone but the orchestrator: %v", err)
	}
	if _, err := s.AwaitPullRequest(AsOrchestrator(ctx), "RV", tk.Key, "o/r", 5, "", "", agent, ""); err != nil {
		t.Fatal(err)
	}
	s.SetWaitChecker(fixedWaits{"o/r#5": WaitCleared})
	if _, err := s.EvaluateWaits(ctx, "RV", false); err != nil {
		t.Fatal(err)
	}
	if d, err := s.GetTask(ctx, "", tk.Key); err != nil || d.Status != model.StatusDone {
		t.Fatalf("%+v %v", d.Task, err)
	}
}
