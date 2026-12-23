package store

import (
	"context"
	"strings"
	"testing"

	"ptm/internal/model"
)

func decision(t *testing.T, s *Store, ctx context.Context, title, parent string) model.Task {
	t.Helper()
	return add(t, s, ctx, CreateTaskInput{Title: title, Description: "Which one?", Kind: model.KindDecision, OwnerRole: model.OwnerUser, ParentRef: parent})
}

func depend(t *testing.T, s *Store, ctx context.Context, task, on string) {
	t.Helper()
	if _, _, err := s.AddDependency(ctx, "", task, on, agent, ""); err != nil {
		t.Fatal(err)
	}
}

func inQueue(t *testing.T, s *Store, ctx context.Context, key string) *model.UserQueueItem {
	t.Helper()
	items, err := s.GetUserQueue(ctx, "RV", false)
	if err != nil {
		t.Fatal(err)
	}
	for i := range items {
		if items[i].Key == key {
			return &items[i]
		}
	}
	return nil
}

func wantUserGuard(t *testing.T, err error, decision string) {
	t.Helper()
	if appCode(err) != model.ErrCodeGuardrailUserTask || !strings.Contains(err.Error(), decision) {
		t.Fatalf("want a GUARDRAIL_USER_TASK naming %s, got %v", decision, err)
	}
}

func TestMoveKeepsTasksBehindAUserDecision(t *testing.T) {
	s, ctx := setupProject(t)
	epic := add(t, s, ctx, CreateTaskInput{Title: "Epic"})
	leaf := add(t, s, ctx, CreateTaskInput{Title: "Leaf", ParentRef: epic.Key})
	d := decision(t, s, ctx, "Which database?", "")
	depend(t, s, ctx, epic.Key, d.Key)

	_, err := s.MoveTask(ctx, "", leaf.Key, "none", agent, "")
	wantUserGuard(t, err, d.Key)
	other, err := s.CreateProject(ctx, CreateProjectInput{Key: "OTH", Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.MoveTaskToProject(ctx, "", leaf.Key, other.Key, "", agent, "")
	wantUserGuard(t, err, d.Key)
	if got, err := s.GetTask(ctx, "", leaf.Key); err != nil || got.Task.ParentKey != epic.Key {
		t.Fatalf("refused, but moved: %+v %v", got.Task, err)
	}

	// Another place behind the same decision is fine, and so is any move by the user.
	sub := add(t, s, ctx, CreateTaskInput{Title: "Sub epic", ParentRef: epic.Key})
	if _, err := s.MoveTask(ctx, "", leaf.Key, sub.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MoveTask(ctx, "", leaf.Key, "none", model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	// Unrelated tasks move freely, and so does everything once the user has answered.
	if _, err := s.MoveTask(ctx, "", leaf.Key, epic.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "", d.Key, "Postgres", true, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MoveTask(ctx, "", leaf.Key, "none", agent, ""); err != nil {
		t.Fatal(err)
	}
}

// Work can wait for a decision by depending on the epic the decision is in.
func TestADecisionInsideAPrerequisiteStillGates(t *testing.T) {
	s, ctx := setupProject(t)
	plan := add(t, s, ctx, CreateTaskInput{Title: "Plan"})
	add(t, s, ctx, CreateTaskInput{Title: "Notes", ParentRef: plan.Key})
	d := decision(t, s, ctx, "Which database?", plan.Key)
	build := add(t, s, ctx, CreateTaskInput{Title: "Build"})
	depend(t, s, ctx, build.Key, plan.Key)

	_, _, err := s.RemoveDependency(ctx, "", build.Key, plan.Key, agent, "")
	wantUserGuard(t, err, d.Key)
	_, err = s.MoveTask(ctx, "", d.Key, "none", agent, "")
	wantUserGuard(t, err, d.Key)
	if deps, err := s.GetTask(ctx, "", build.Key); err != nil || len(deps.Dependencies) != 1 {
		t.Fatalf("refused, but removed: %+v %v", deps.Dependencies, err)
	}

	// Depending on the decision itself keeps it in front of the work.
	depend(t, s, ctx, build.Key, d.Key)
	if _, _, err := s.RemoveDependency(ctx, "", build.Key, plan.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
}

func TestAnAgentCannotHideAUserDecision(t *testing.T) {
	s, ctx := setupProject(t)
	epic := add(t, s, ctx, CreateTaskInput{Title: "Epic"})
	d := decision(t, s, ctx, "Which database?", epic.Key)
	work := add(t, s, ctx, CreateTaskInput{Title: "Work"})
	waiting := add(t, s, ctx, CreateTaskInput{Title: "Later epic"})
	depend(t, s, ctx, waiting.Key, work.Key)

	_, _, err := s.AddDependency(ctx, "", d.Key, work.Key, agent, "")
	wantUserGuard(t, err, d.Key)
	_, _, err = s.AddDependency(ctx, "", epic.Key, work.Key, agent, "")
	wantUserGuard(t, err, d.Key)
	_, err = s.MoveTask(ctx, "", d.Key, waiting.Key, agent, "")
	wantUserGuard(t, err, d.Key)
	if inQueue(t, s, ctx, d.Key) == nil {
		t.Fatal("the decision left the user's queue")
	}

	// One question may wait for another, and the user may order things as they like.
	first := decision(t, s, ctx, "SQL at all?", "")
	depend(t, s, ctx, d.Key, first.Key)
	if _, _, err := s.AddDependency(ctx, "", first.Key, work.Key, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	// A question planned from the start to come after some work never was in the queue.
	later := add(t, s, ctx, CreateTaskInput{Title: "Ship?", Description: "x", Kind: model.KindDecision, OwnerRole: model.OwnerUser, DependsOn: []string{work.Key}})
	more := add(t, s, ctx, CreateTaskInput{Title: "More work"})
	depend(t, s, ctx, later.Key, more.Key)
}

func TestAgentEditsOfAUserDecisionAreVisible(t *testing.T) {
	s, ctx := setupProject(t)
	join(t, s, "blue")
	blue := WithAgent(ctx, "blue")
	d := decision(t, s, ctx, "Which database?", "")
	edit := func(ctx context.Context, role model.OwnerRole, title, desc string) {
		t.Helper()
		if _, err := s.UpdateTask(ctx, "", d.Key, UpdateTaskInput{Title: &title, Description: &desc, ActorRole: role}); err != nil {
			t.Fatal(err)
		}
	}
	comments := func() []model.Comment {
		t.Helper()
		got, err := s.GetTask(ctx, "", d.Key)
		if err != nil {
			t.Fatal(err)
		}
		return got.Comments
	}

	edit(blue, agent, "Which database?", "Which one?")
	edit(ctx, model.OwnerUser, "Which database?", "Which one, for now?")
	if q := inQueue(t, s, ctx, d.Key); q == nil || q.EditedBy != "" || len(comments()) != 0 {
		t.Fatalf("no agent changed the question: %+v %+v", q, comments())
	}

	edit(blue, agent, "Use Postgres?", "Postgres or MySQL.")
	q := inQueue(t, s, ctx, d.Key)
	if q == nil || q.EditedBy != "blue" || q.EditedAt == "" {
		t.Fatalf("queue does not show the edit: %+v", q)
	}
	c := comments()
	if len(c) != 1 || c[0].AuthorName != "blue" || !strings.Contains(c[0].Body, "Which database?") || !strings.Contains(c[0].Body, "Which one, for now?") {
		t.Fatalf("the old question is not on the task: %+v", c)
	}
}

// PTM-965: a parent waits for its subtasks, so agent work under a decision hides it too.
func TestAnAgentCannotHideAUserDecisionBehindASubtask(t *testing.T) {
	s, ctx := setupProject(t)
	d := decision(t, s, ctx, "Which database?", "")
	work := add(t, s, ctx, CreateTaskInput{Title: "Work"})
	create := func(role model.OwnerRole, in CreateTaskInput) (model.Task, error) {
		in.ProjectKey, in.ActorRole = "RV", role
		return s.CreateTask(ctx, in)
	}

	_, err := create(agent, CreateTaskInput{Title: "Compare them", ParentRef: d.Key})
	wantUserGuard(t, err, d.Key)
	_, err = s.BatchCreateTasks(ctx, BatchCreateTasksInput{ProjectKey: "RV", ActorRole: agent, Tasks: []BatchTaskItem{{Title: "Compare them", ParentRef: d.Key}}})
	wantUserGuard(t, err, d.Key)
	forAgent := model.OwnerAgent
	_, err = s.SplitTask(ctx, "RV", d.Key, []string{"Compare", "Measure"}, false, &forAgent, agent, "")
	wantUserGuard(t, err, d.Key)
	_, err = s.MoveTask(ctx, "", work.Key, d.Key, agent, "")
	wantUserGuard(t, err, d.Key)
	other, err := s.CreateProject(ctx, CreateProjectInput{Key: "OTH", Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	far, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: other.Key, Title: "Far"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.MoveTaskToProject(ctx, "", far.Key, "RV", d.Key, agent, "")
	wantUserGuard(t, err, d.Key)
	if inQueue(t, s, ctx, d.Key) == nil {
		t.Fatal("the decision left the user's queue")
	}

	// Reopening finished work below the decision by adding to it hides the decision as well.
	doneWork, err := create(model.OwnerUser, CreateTaskInput{Title: "Notes", ParentRef: d.Key})
	if err != nil {
		t.Fatalf("the user may add to their own task: %v", err)
	}
	if _, err := s.CompleteTask(ctx, "", doneWork.Key, "Written", false, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if inQueue(t, s, ctx, d.Key) == nil {
		t.Fatal("the decision is not back in the queue")
	}
	_, err = create(agent, CreateTaskInput{Title: "More notes", ParentRef: doneWork.Key})
	wantUserGuard(t, err, d.Key)

	// A question under a question leaves the user one to answer, and work may go beside it.
	sub, err := create(agent, CreateTaskInput{Title: "SQL at all?", Kind: model.KindDecision, OwnerRole: model.OwnerUser, ParentRef: d.Key})
	if err != nil {
		t.Fatal(err)
	}
	if inQueue(t, s, ctx, sub.Key) == nil {
		t.Fatal("the sub-decision is not in the queue")
	}
	if _, err := create(agent, CreateTaskInput{Title: "Compare them", ParentRef: d.Key}); err != nil {
		t.Fatal(err)
	}
	// Splitting a decision into questions works, and so do new decisions with their own work.
	bundle := decision(t, s, ctx, "Names and colors?", "")
	if _, err := s.SplitTask(ctx, "RV", bundle.Key, []string{"Names?", "Colors?"}, false, nil, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MoveTask(ctx, "", work.Key, bundle.Key, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
}

// PTM-950: an agent may park an epic, but a decision below it stays in front of the user, who
// sees what it waits on and can still answer it.
func TestADecisionUnderABlockedEpicStaysVisible(t *testing.T) {
	s, ctx := setupProject(t)
	top := add(t, s, ctx, CreateTaskInput{Title: "Top"})
	epic := add(t, s, ctx, CreateTaskInput{Title: "Epic", ParentRef: top.Key})
	d := decision(t, s, ctx, "Which database?", epic.Key)
	work := add(t, s, ctx, CreateTaskInput{Title: "Work", ParentRef: epic.Key})
	depend(t, s, ctx, work.Key, d.Key)
	if it := inQueue(t, s, ctx, d.Key); it == nil || it.UnderBlock != nil {
		t.Fatalf("before the block: %+v", it)
	}
	if _, err := s.BlockTask(ctx, "", top.Key, "waiting for the vendor", agent, ""); err != nil {
		t.Fatal(err)
	}
	it := inQueue(t, s, ctx, d.Key)
	if it == nil || it.UnderBlock == nil || it.UnderBlock.Key != top.Key || it.UnderBlock.Reason != "waiting for the vendor" {
		t.Fatalf("queue item = %+v", it)
	}
	next, err := s.GetNext(ctx, "RV", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.BlockingUser) != 1 || next.BlockingUser[0].Key != d.Key {
		t.Fatalf("blocking_user = %+v", next.BlockingUser)
	}
	// Agents still leave the epic's own work alone.
	if _, err := s.StartTask(ctx, "", work.Key, false, agent, ""); err == nil {
		t.Fatal("started work under a blocked epic")
	}
	if _, err := s.CompleteTask(ctx, "", d.Key, "SQLite", false, false, false, user, ""); err != nil {
		t.Fatalf("the user cannot answer: %v", err)
	}
	if got := status(t, s, ctx, top.Key); got.Status != model.StatusBlocked {
		t.Fatalf("the answer changed the epic to %s", got.Status)
	}
	// A task the user blocked is out of the queue.
	own := decision(t, s, ctx, "Later?", "")
	if _, err := s.BlockTask(ctx, "", own.Key, "next year", user, ""); err != nil {
		t.Fatal(err)
	}
	if inQueue(t, s, ctx, own.Key) != nil {
		t.Fatal("a decision the user put off is still in the queue")
	}
	if _, err := s.CompleteTask(ctx, "", own.Key, "x", false, false, false, user, ""); appCode(err) != model.ErrCodeGuardrailBlocked {
		t.Fatalf("completing a blocked decision: %v", err)
	}
}
