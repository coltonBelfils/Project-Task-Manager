package store

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"ptm/internal/model"
)

// archivedFixture builds project ARC (archived at the end) next to an active project ACT.
//
//	ARC-1 todo            ARC-2 in_progress      ARC-3 blocked     ARC-4 done
//	ARC-5 cancelled       ARC-6 depends on ARC-1 ARC-7 parent (auto-done) / ARC-8 child (done)
//	ARC-9 needs_update    ARC-10 depends on ACT-1 (cross-project)
//	reference ARC-1 -> ARC-2, comment on ARC-1, note #noteID; ACT-1 todo in ACT.
type archivedFixture struct {
	s      *Store
	ctx    context.Context
	noteID int64
}

func newArchivedFixture(t *testing.T) archivedFixture {
	t.Helper()
	s := newTestStore(t)
	ctx := context.Background()
	for _, k := range []string{"ARC", "ACT"} {
		if _, err := s.CreateProject(ctx, CreateProjectInput{Key: k, Name: k}); err != nil {
			t.Fatal(err)
		}
	}
	act := add(t, s, ctx, CreateTaskInput{ProjectKey: "ACT", Title: "Active work"}) // ACT-1
	mk := func(title string, in CreateTaskInput) model.Task {
		in.ProjectKey, in.Title = "ARC", title
		return add(t, s, ctx, in)
	}
	a1 := mk("Plain", CreateTaskInput{})
	a2 := mk("Started", CreateTaskInput{})
	a3 := mk("Blocked", CreateTaskInput{})
	a4 := mk("Done", CreateTaskInput{})
	a5 := mk("Cancelled", CreateTaskInput{})
	mk("Dependent", CreateTaskInput{DependsOn: []string{a1.Key}})
	parent := mk("Parent", CreateTaskInput{})
	child := mk("Child", CreateTaskInput{ParentRef: parent.Key})
	a9 := mk("Stale", CreateTaskInput{})
	mk("Waits on ACT", CreateTaskInput{DependsOn: []string{act.Key}})

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.StartTask(ctx, "", a2.Key, false, agent, "")
	must(err)
	_, err = s.BlockTask(ctx, "", a3.Key, "vendor", agent, "")
	must(err)
	_, err = s.CompleteTask(ctx, "", a4.Key, "did it", false, false, false, agent, "")
	must(err)
	_, _, err = s.CancelTask(ctx, "", a5.Key, "dropped", false, agent, "")
	must(err)
	_, err = s.CompleteTask(ctx, "", child.Key, "did it", false, false, false, agent, "")
	must(err)
	_, err = s.FlagNeedsUpdate(ctx, "", a9.Key, "plan changed", false, false, agent, "")
	must(err)
	_, _, _, err = s.AddReference(ctx, "", a1.Key, a2.Key, model.RelRelated, "", agent, "")
	must(err)
	_, err = s.AddComment(ctx, "", a1.Key, "a comment", agent, "")
	must(err)
	n, err := s.AddNote(ctx, NoteInput{ProjectKey: "ARC", Title: strp("A note")}, agent, "")
	must(err)
	if got := status(t, s, ctx, parent.Key).Status; got != model.StatusDone {
		t.Fatalf("fixture: parent should be auto-done, got %s", got)
	}

	archived := true
	_, err = s.UpdateProject(ctx, "ARC", UpdateProjectInput{Archived: &archived})
	must(err)
	return archivedFixture{s: s, ctx: ctx, noteID: n.ID}
}

// snapshot captures everything a refused write must leave untouched.
func (f archivedFixture) snapshot(t *testing.T) string {
	t.Helper()
	var out string
	err := f.s.db.QueryRowContext(f.ctx, `SELECT
		(SELECT group_concat(key || ':' || status || ':' || version || ':' || needs_update || ':' || COALESCE(parent_id, ''), ',') FROM (SELECT * FROM tasks ORDER BY id)) || '|' ||
		(SELECT COUNT(*) FROM task_dependencies) || '|' ||
		(SELECT COUNT(*) FROM task_references) || '|' ||
		(SELECT COUNT(*) FROM task_comments) || '|' ||
		(SELECT group_concat(id || ':' || title || ':' || archived || ':' || updated_at, ',') FROM notes) || '|' ||
		(SELECT COUNT(*) FROM activity_log)`).Scan(&out)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// PTM-75/PTM-153: every write to an archived project is refused with PROJECT_ARCHIVED, and
// nothing changes.
func TestArchivedProjectRefusesEveryWrite(t *testing.T) {
	notePtr := func(s string) *string { return &s }
	cases := []struct {
		name string
		op   func(f archivedFixture) error
	}{
		{"create task", func(f archivedFixture) error {
			_, err := f.s.CreateTask(f.ctx, CreateTaskInput{ProjectKey: "ARC", Title: "New"})
			return err
		}},
		{"create subtask under archived parent", func(f archivedFixture) error {
			_, err := f.s.CreateTask(f.ctx, CreateTaskInput{ParentRef: "ARC-1", Title: "Sub"})
			return err
		}},
		{"create active task depending on archived task", func(f archivedFixture) error {
			_, err := f.s.CreateTask(f.ctx, CreateTaskInput{ProjectKey: "ACT", Title: "Needs ARC", DependsOn: []string{"ARC-1"}})
			return err
		}},
		{"batch create", func(f archivedFixture) error {
			_, err := f.s.BatchCreateTasks(f.ctx, BatchCreateTasksInput{ProjectKey: "ARC", Tasks: []BatchTaskItem{{Title: "B1"}}})
			return err
		}},
		{"batch create in active project depending on archived task", func(f archivedFixture) error {
			_, err := f.s.BatchCreateTasks(f.ctx, BatchCreateTasksInput{ProjectKey: "ACT", Tasks: []BatchTaskItem{{Title: "B", DependsOn: []string{"ARC-1"}}}})
			return err
		}},
		{"split active task with subtask depending on archived task", func(f archivedFixture) error {
			_, err := f.s.SplitTaskRich(f.ctx, "", "ACT-1", []SplitSubtaskInput{{Title: "S1", DependsOn: []string{"ARC-1"}}, {Title: "S2"}}, false, nil, agent, "")
			return err
		}},
		{"log completed work", func(f archivedFixture) error {
			_, err := f.s.LogCompletedTask(f.ctx, CreateTaskInput{ProjectKey: "ARC", Title: "Logged"}, "done")
			return err
		}},
		{"update task", func(f archivedFixture) error {
			_, err := f.s.UpdateTask(f.ctx, "", "ARC-1", UpdateTaskInput{Title: notePtr("Renamed")})
			return err
		}},
		{"start", func(f archivedFixture) error {
			_, err := f.s.StartTask(f.ctx, "", "ARC-1", false, agent, "")
			return err
		}},
		{"complete", func(f archivedFixture) error {
			_, err := f.s.CompleteTask(f.ctx, "", "ARC-2", "x", false, false, false, agent, "")
			return err
		}},
		{"block", func(f archivedFixture) error { _, err := f.s.BlockTask(f.ctx, "", "ARC-1", "r", agent, ""); return err }},
		{"unblock", func(f archivedFixture) error { _, err := f.s.UnblockTask(f.ctx, "", "ARC-3", agent, ""); return err }},
		{"cancel", func(f archivedFixture) error {
			_, _, err := f.s.CancelTask(f.ctx, "", "ARC-1", "r", false, agent, "")
			return err
		}},
		{"reopen", func(f archivedFixture) error { _, err := f.s.ReopenTask(f.ctx, "", "ARC-5", agent, ""); return err }},
		{"delete", func(f archivedFixture) error {
			_, err := f.s.DeleteTask(f.ctx, "", "ARC-4", false, true, user, "")
			return err
		}},
		{"move", func(f archivedFixture) error {
			_, err := f.s.MoveTask(f.ctx, "", "ARC-1", "ARC-7", agent, "")
			return err
		}},
		{"split", func(f archivedFixture) error {
			_, err := f.s.SplitTask(f.ctx, "", "ARC-1", []string{"A", "B"}, false, nil, agent, "")
			return err
		}},
		{"comment", func(f archivedFixture) error {
			_, err := f.s.AddComment(f.ctx, "", "ARC-1", "hi", agent, "")
			return err
		}},
		{"add note", func(f archivedFixture) error {
			_, err := f.s.AddNote(f.ctx, NoteInput{ProjectKey: "ARC", Title: notePtr("N")}, agent, "")
			return err
		}},
		{"update note", func(f archivedFixture) error {
			_, err := f.s.UpdateNote(f.ctx, "ARC", f.noteID, NoteInput{Body: notePtr("b")}, agent, "")
			return err
		}},
		{"archive note", func(f archivedFixture) error {
			_, err := f.s.ArchiveNote(f.ctx, "ARC", f.noteID, agent, "")
			return err
		}},
		{"add dependency", func(f archivedFixture) error {
			_, _, err := f.s.AddDependency(f.ctx, "", "ARC-1", "ARC-2", agent, "")
			return err
		}},
		{"add active dependency on archived task", func(f archivedFixture) error {
			_, _, err := f.s.AddDependency(f.ctx, "", "ACT-1", "ARC-1", agent, "")
			return err
		}},
		{"remove dependency", func(f archivedFixture) error {
			_, _, err := f.s.RemoveDependency(f.ctx, "", "ARC-6", "ARC-1", agent, "")
			return err
		}},
		{"add reference", func(f archivedFixture) error {
			_, _, _, err := f.s.AddReference(f.ctx, "", "ARC-1", "ARC-4", model.RelRelated, "", agent, "")
			return err
		}},
		{"remove reference", func(f archivedFixture) error {
			_, _, err := f.s.RemoveReference(f.ctx, "", "ARC-1", "ARC-2", model.RelRelated, agent, "")
			return err
		}},
		{"flag stale", func(f archivedFixture) error {
			_, err := f.s.FlagNeedsUpdate(f.ctx, "", "ARC-1", "r", false, false, agent, "")
			return err
		}},
		{"clear stale", func(f archivedFixture) error {
			_, err := f.s.ClearNeedsUpdate(f.ctx, "", "ARC-9", false, false, "", agent, "")
			return err
		}},
		{"rollup", func(f archivedFixture) error { _, err := f.s.RollupTask(f.ctx, "", "ARC-7", "", agent, ""); return err }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newArchivedFixture(t)
			before := f.snapshot(t)
			err := tc.op(f)
			if appCode(err) != model.ErrCodeProjectArchived {
				t.Fatalf("want %s, got %v", model.ErrCodeProjectArchived, err)
			}
			if !strings.Contains(err.Error(), "ARC") || !strings.Contains(err.Error(), "archived: false") {
				t.Fatalf("error should name the project and how to unarchive it: %v", err)
			}
			if after := f.snapshot(t); after != before {
				t.Fatalf("refused write changed data:\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}

// Reads, project metadata edits, other projects' work and unarchiving still work.
func TestArchivedProjectAllowsReadsMetadataAndUnarchive(t *testing.T) {
	f := newArchivedFixture(t)
	s, ctx := f.s, f.ctx

	if _, err := s.GetTask(ctx, "", "ARC-1"); err != nil {
		t.Fatalf("read task: %v", err)
	}
	if tasks, err := s.ListTasks(ctx, ListTasksFilter{ProjectKey: "ARC"}); err != nil || len(tasks) == 0 {
		t.Fatalf("list tasks: %v (%d)", err, len(tasks))
	}
	if _, err := s.ExportProject(ctx, "ARC"); err != nil {
		t.Fatalf("export: %v", err)
	}
	if cleared, err := s.EvaluateWaits(ctx, "ARC", false); err != nil || len(cleared) != 0 {
		t.Fatalf("waits on an archived project should be a no-op: %v %v", cleared, err)
	}
	desc := "kept for reference"
	if _, err := s.UpdateProject(ctx, "ARC", UpdateProjectInput{Description: &desc}); err != nil {
		t.Fatalf("metadata edit on archived project: %v", err)
	}
	// Finishing ACT-1 still works even though archived ARC-10 depends on it.
	if _, err := s.CompleteTask(ctx, "", "ACT-1", "done", false, false, false, agent, ""); err != nil {
		t.Fatalf("active project work blocked by an archived dependent: %v", err)
	}

	unarchived := false
	if _, err := s.UpdateProject(ctx, "ARC", UpdateProjectInput{Archived: &unarchived}); err != nil {
		t.Fatalf("unarchive: %v", err)
	}
	title := "Renamed after unarchive"
	if _, err := s.UpdateTask(ctx, "", "ARC-1", UpdateTaskInput{Title: &title}); err != nil {
		t.Fatalf("write after unarchive: %v", err)
	}
	if _, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "ARC", Title: fmt.Sprintf("New %d", 1)}); err != nil {
		t.Fatalf("create after unarchive: %v", err)
	}
}

// Releasing a dead agent's claims is housekeeping, so an archived project does not stop it (PTM-939).
func TestGoneAgentLeavesAnArchivedProject(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "alice"}); err != nil {
		t.Fatal(err)
	}
	parent := add(t, s, ctx, CreateTaskInput{Title: "parent"})
	held := add(t, s, ctx, CreateTaskInput{Title: "held", ParentRef: parent.Key})
	if _, err := s.StartTask(WithAgent(ctx, "alice"), "RV", held.Key, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	archived := true
	if _, err := s.UpdateProject(ctx, "RV", UpdateProjectInput{Archived: &archived}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "alice", Gone: "its thread was archived"}); err != nil {
		t.Fatalf("report gone: %v", err)
	}
	if a, err := s.GetAgent(ctx, "alice"); err == nil {
		t.Fatalf("alice is still on the team: %+v", a)
	}
	for _, key := range []string{held.Key, parent.Key} {
		if d := status(t, s, ctx, key); d.Task.Status != model.StatusTodo {
			t.Fatalf("%s is %s, want todo", key, d.Task.Status)
		}
	}
}
