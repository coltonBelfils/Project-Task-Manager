package store

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"ptm/internal/model"
)

// projectActions are the changes that pull a project out from under whoever works in it.
func projectActions(s *Store) map[string]func(ctx context.Context, byUser bool, role model.OwnerRole) error {
	yes := true
	return map[string]func(ctx context.Context, byUser bool, role model.OwnerRole) error{
		"deleted": func(ctx context.Context, byUser bool, role model.OwnerRole) error {
			_, err := s.DeleteProject(ctx, "RV", ProjectRemovalOptions{ByUser: byUser}, role, "")
			return err
		},
		"reset": func(ctx context.Context, byUser bool, role model.OwnerRole) error {
			_, err := s.ResetProject(ctx, "RV", ProjectRemovalOptions{ByUser: byUser}, role, "")
			return err
		},
		"renamed": func(ctx context.Context, _ bool, role model.OwnerRole) error {
			_, err := s.RenameProject(ctx, "RV", "NEW", false, role, "")
			return err
		},
		"merged": func(ctx context.Context, _ bool, role model.OwnerRole) error {
			_, err := s.MergeProject(ctx, "RV", "DST", role, "")
			return err
		},
		"archived": func(ctx context.Context, byUser bool, role model.OwnerRole) error {
			_, err := s.UpdateProject(ctx, "RV", UpdateProjectInput{Archived: &yes, ByUser: byUser, ActorRole: role})
			return err
		},
	}
}

func TestProjectChangesRefusedWhileAnotherAgentWorks(t *testing.T) {
	for name := range projectActions(nil) {
		t.Run(name, func(t *testing.T) {
			setup := func() (*Store, context.Context, string) {
				s := lifecycleStore(t)
				ctx := t.Context()
				join(t, s, "alice")
				join(t, s, "bob")
				tk := add(t, s, ctx, CreateTaskInput{Title: "Work"})
				if err := start(s, "alice", tk.Key); err != nil {
					t.Fatal(err)
				}
				return s, ctx, tk.Key
			}
			s, ctx, key := setup()
			for _, other := range []string{"bob", ""} {
				err := projectActions(s)[name](WithAgent(ctx, other), true, agent)
				if appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), "RV cannot be "+name) || !strings.Contains(err.Error(), key+" is held by alice") {
					t.Fatalf("as %q: %v", other, err)
				}
			}
			if d, err := s.GetTask(ctx, "RV", key); err != nil || d.ClaimedBy != "alice" {
				t.Fatalf("refused, but changed: %+v %v", d.Task, err)
			}
			if err := projectActions(s)[name](WithAgent(ctx, "alice"), true, agent); err != nil {
				t.Fatalf("the holder: %v", err)
			}
			s, ctx, _ = setup()
			if err := projectActions(s)[name](ctx, false, model.OwnerUser); err != nil {
				t.Fatalf("the user: %v", err)
			}
		})
	}
}

func TestProjectChangesRefusedUnderAnActiveRun(t *testing.T) {
	for name := range projectActions(nil) {
		t.Run(name, func(t *testing.T) {
			s := lifecycleStore(t)
			ctx := t.Context()
			tk := add(t, s, ctx, CreateTaskInput{Title: "Work"})
			run, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "RV", TaskKey: tk.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
			if err != nil {
				t.Fatal(err)
			}
			roles := []model.OwnerRole{agent, model.OwnerUser}
			if name == "archived" {
				roles = roles[:1] // the user may, and is told: TestTheUserIsToldWhatAnArchiveStops
			}
			for _, role := range roles {
				err := projectActions(s)[name](ctx, true, role)
				if appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), fmt.Sprintf("%s is being worked by dispatch run %d", tk.Key, run.ID)) {
					t.Fatalf("as %s: %v", role, err)
				}
			}
			if _, err := s.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled)}); err != nil {
				t.Fatal(err)
			}
			if err := projectActions(s)[name](ctx, true, agent); err != nil {
				t.Fatalf("after the run ended: %v", err)
			}
		})
	}
}

// Work in another project, even one the caller's tasks depend on, is no obstacle.
func TestProjectChangesIgnoreOtherProjectsWork(t *testing.T) {
	for name := range projectActions(nil) {
		s := lifecycleStore(t)
		ctx := t.Context()
		if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "DST", Name: "alice"}); err != nil {
			t.Fatal(err)
		}
		held := add(t, s, ctx, CreateTaskInput{ProjectKey: "DST", Title: "Elsewhere"})
		if err := start(s, "alice", held.Key); err != nil {
			t.Fatal(err)
		}
		run := add(t, s, ctx, CreateTaskInput{ProjectKey: "DST", Title: "Run"})
		if _, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DST", TaskKey: run.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"}); err != nil {
			t.Fatal(err)
		}
		if err := projectActions(s)[name](ctx, true, agent); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestAnAgentNeedsTheUserToDeleteOrResetAProject(t *testing.T) {
	for _, name := range []string{"deleted", "reset"} {
		s := lifecycleStore(t)
		ctx := t.Context()
		if err := projectActions(s)[name](ctx, false, agent); appCode(err) != model.ErrCodeGuardrailUserTask || !strings.Contains(err.Error(), "by_user") {
			t.Fatalf("%s without by_user: %v", name, err)
		}
		ask := add(t, s, ctx, CreateTaskInput{Title: "ask", OwnerRole: model.OwnerUser})
		if err := projectActions(s)[name](ctx, false, agent); appCode(err) != model.ErrCodeGuardrailUserTask || !strings.Contains(err.Error(), ask.Key) {
			t.Fatalf("%s with an open question: %v", name, err)
		}
		if err := projectActions(s)[name](ctx, true, agent); err != nil {
			t.Fatalf("%s with by_user: %v", name, err)
		}
	}
}

// A dry run says what would refuse the real one.
func TestDryRunNamesWhatStandsInTheWay(t *testing.T) {
	s := lifecycleStore(t)
	ctx := t.Context()
	res, err := s.DeleteProject(ctx, "RV", ProjectRemovalOptions{DryRun: true}, agent, "")
	if err != nil || !strings.Contains(res.Refused, "by_user") {
		t.Fatalf("as an agent: %+v %v", res, err)
	}
	if res, err = s.DeleteProject(ctx, "RV", ProjectRemovalOptions{DryRun: true}, model.OwnerUser, ""); err != nil || res.Refused != "" {
		t.Fatalf("as the user: %+v %v", res, err)
	}
	if got, err := s.ListProjectRemovals(ctx, 0); err != nil || len(got) != 0 {
		t.Fatalf("a dry run was recorded: %+v %v", got, err)
	}
}

func TestProjectRemovalIsRecorded(t *testing.T) {
	s := lifecycleStore(t)
	ctx := t.Context()
	join(t, s, "bob")
	add(t, s, ctx, CreateTaskInput{Title: "one"})
	two := add(t, s, ctx, CreateTaskInput{Title: "two"})
	if _, err := s.CompleteTask(ctx, "", two.Key, "x", false, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResetProject(ctx, "RV", ProjectRemovalOptions{}, model.OwnerUser, "Sam"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteProject(WithAgent(ctx, "bob"), "RV", ProjectRemovalOptions{ByUser: true}, agent, "mcp"); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListProjectRemovals(ctx, 0)
	if err != nil || len(got) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	del, reset := got[0], got[1] // newest first
	if del.Action != "delete" || del.Key != "RV" || del.Tasks != 0 || del.ActorRole != "agent" || del.ActorName != "bob" || !del.ByUser || del.At == "" {
		t.Fatalf("delete: %+v", del)
	}
	if reset.Action != "reset" || reset.Key != "RV" || reset.Tasks != 2 || reset.OpenTasks != 1 || reset.ActorRole != "user" || reset.ActorName != "Sam" || reset.ByUser {
		t.Fatalf("reset: %+v", reset)
	}
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "RV", Name: "Again"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteProject(ctx, "RV", ProjectRemovalOptions{ByUser: true}, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if last, err := s.ListProjectRemovals(ctx, 1); err != nil || len(last) != 1 || last[0].Name != "Again" || last[0].ByUser {
		t.Fatalf("the last one, by_user being for agents only: %+v %v", last, err)
	}
}

// A forced import deletes the project it replaces.
func TestForcedImportIsGuardedAndRecorded(t *testing.T) {
	s := lifecycleStore(t)
	ctx := t.Context()
	tk := add(t, s, ctx, CreateTaskInput{Title: "one"})
	exp, err := s.ExportProject(ctx, "RV")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "RV", TaskKey: tk.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportProject(ctx, exp, ImportOptions{Force: true}); appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), "dispatch run") {
		t.Fatalf("under a run: %v", err)
	}
	if _, err := s.ImportProject(ctx, exp, ImportOptions{Force: true, DryRun: true}); err != nil {
		t.Fatalf("a dry run: %v", err)
	}
	if _, err := s.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportProject(ctx, exp, ImportOptions{Force: true, ActorRole: model.OwnerUser, ActorName: "Sam"}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ListProjectRemovals(ctx, 0); err != nil || len(got) != 1 || got[0].Action != "replace" || got[0].Tasks != 1 || got[0].OpenTasks != 1 || got[0].ActorName != "Sam" {
		t.Fatalf("%+v %v", got, err)
	}
}

// PTM-938: archiving takes the user's open questions out of their queue.
func TestArchiveRefusedWithOpenUserTasks(t *testing.T) {
	s := lifecycleStore(t)
	ctx := t.Context()
	ask := add(t, s, ctx, CreateTaskInput{Title: "ask", OwnerRole: model.OwnerUser})
	archive := projectActions(s)["archived"]
	if err := archive(ctx, false, agent); appCode(err) != model.ErrCodeGuardrailUserTask || !strings.Contains(err.Error(), ask.Key) {
		t.Fatalf("an agent: %v", err)
	}
	if err := archive(ctx, true, agent); err != nil {
		t.Fatalf("by_user: %v", err)
	}
	// Archiving it again, or editing an archived project, changes nothing for anyone.
	name := "Renamed"
	if _, err := s.UpdateProject(ctx, "RV", UpdateProjectInput{Archived: ptr(true), Name: &name, ActorRole: agent}); err != nil {
		t.Fatalf("already archived: %v", err)
	}
	if _, err := s.UpdateProject(ctx, "RV", UpdateProjectInput{Archived: ptr(false), ActorRole: agent}); err != nil {
		t.Fatalf("unarchive: %v", err)
	}
}

func TestTheUserIsToldWhatAnArchiveStops(t *testing.T) {
	s := lifecycleStore(t)
	ctx := t.Context()
	join(t, s, "alice")
	ask := add(t, s, ctx, CreateTaskInput{Title: "ask", OwnerRole: model.OwnerUser})
	held := add(t, s, ctx, CreateTaskInput{Title: "held"})
	if err := start(s, "alice", held.Key); err != nil {
		t.Fatal(err)
	}
	worked := add(t, s, ctx, CreateTaskInput{Title: "worked"})
	run, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "RV", TaskKey: worked.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.UpdateProject(ctx, "RV", UpdateProjectInput{Archived: ptr(true), ActorRole: model.OwnerUser})
	if err != nil || !p.Archived {
		t.Fatalf("%+v %v", p, err)
	}
	told := strings.Join(p.Warnings, "\n")
	for _, want := range []string{ask.Key, held.Key + " is held by alice", fmt.Sprintf("%s is being worked by dispatch run %d", worked.Key, run.ID)} {
		if !strings.Contains(told, want) {
			t.Errorf("warnings %q lack %q", told, want)
		}
	}
	if p, err = s.UpdateProject(ctx, "RV", UpdateProjectInput{Archived: ptr(false), ActorRole: model.OwnerUser}); err != nil || len(p.Warnings) != 0 {
		t.Fatalf("unarchive: %+v %v", p, err)
	}
}

func TestProjectRemovalsBelongToTheirOwner(t *testing.T) {
	_, alice, bob := twoOwners(t)
	ctx := t.Context()
	if _, err := alice.CreateProject(ctx, CreateProjectInput{Key: "GONE", Name: "Secret plans"}); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.DeleteProject(ctx, "GONE", ProjectRemovalOptions{}, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := bob.ListProjectRemovals(ctx, 0); err != nil || len(got) != 0 {
		t.Fatalf("bob sees %+v %v", got, err)
	}
	if got, err := alice.ListProjectRemovals(ctx, 0); err != nil || len(got) != 1 {
		t.Fatalf("alice sees %+v %v", got, err)
	}
}

// What the user started is theirs to give up, and by_user is their word for it.
func TestByUserCoversTheUsersOwnClaim(t *testing.T) {
	for name := range projectActions(nil) {
		s := lifecycleStore(t)
		ctx := t.Context()
		tk := add(t, s, ctx, CreateTaskInput{Title: "Mine"})
		if _, err := s.StartTask(ctx, "", tk.Key, false, model.OwnerUser, ""); err != nil {
			t.Fatal(err)
		}
		if name == "archived" {
			if err := projectActions(s)[name](ctx, false, agent); appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), "held by the user") {
				t.Fatalf("without by_user: %v", err)
			}
		}
		err := projectActions(s)[name](ctx, true, agent)
		if name == "renamed" || name == "merged" { // they take no by_user
			if appCode(err) != model.ErrCodeConflict {
				t.Fatalf("%s: %v", name, err)
			}
		} else if err != nil {
			t.Fatalf("%s with by_user: %v", name, err)
		}
	}
}
