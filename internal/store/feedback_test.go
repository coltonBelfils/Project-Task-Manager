package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

func report(t *testing.T, s *Store, in model.NewFeedback) (model.Feedback, bool) {
	t.Helper()
	fb, dup, err := s.AddFeedback(context.Background(), "PTM", in)
	if err != nil {
		t.Fatal(err)
	}
	return fb, dup
}

func slowShow() model.NewFeedback {
	return model.NewFeedback{Category: "efficiency", Severity: "high", Tool: "ptm_show", Summary: "Show repeats the context",
		Details: "Start had returned it.", Suggestion: "Skip it.", Example: "ptm_show {task}", ProjectKey: "APP",
		AuthorName: "heron", ClientName: "claude-code", ClientVersion: "9", Context: json.RawMessage(`{"calls":[]}`)}
}

func feedbackStore(t *testing.T) *Store {
	t.Helper()
	s := newTestStore(t)
	for _, key := range []string{"PTM", "APP"} {
		if _, err := s.CreateProject(context.Background(), CreateProjectInput{Key: key, Name: key}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// PTM-934: feedback is a task in ptm's own project that is not work until the user accepts it.
func TestFeedbackIsATaskThatIsNotWorkYet(t *testing.T) {
	s := feedbackStore(t)
	ctx := context.Background()
	fb, dup := report(t, s, slowShow())
	if dup || fb.ID == 0 || fb.TaskKey != "PTM-1" || fb.Count != 1 {
		t.Fatalf("feedback: %+v dup=%v", fb, dup)
	}
	d, err := s.GetTask(ctx, "PTM", fb.TaskKey)
	if err != nil {
		t.Fatal(err)
	}
	if d.Title != "Show repeats the context" || d.Review != model.ReviewPending || d.EffectiveState != model.EffectiveInReview ||
		d.Kind != model.KindTask || d.Priority != 1 || d.OwnerRole != model.OwnerAgent || strings.Join(d.Tags, ",") != "efficiency,feedback" {
		t.Fatalf("task: %+v", d.Task)
	}
	for _, want := range []string{"Start had returned it.", "Skip it.", "ptm_show {task}", "claude-code 9", "high"} {
		if !strings.Contains(d.Description, want) {
			t.Errorf("description lacks %q:\n%s", want, d.Description)
		}
	}

	role := model.OwnerAgent
	ready, err := s.GetReady(ctx, ReadyOptions{ProjectKey: "PTM", Filter: ListTasksFilter{OwnerRole: &role}})
	if err != nil || len(ready) != 0 {
		t.Errorf("ready: %+v %v", ready, err)
	}
	next, err := s.GetNext(ctx, "PTM", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(next); strings.Contains(string(b), "PTM-1") {
		t.Errorf("ptm_next lists it: %s", b)
	}
	p, err := s.GetProject(ctx, "PTM")
	if err != nil || p.OpenTasks != 0 || p.OpenLeaves != 0 || p.ReadyAgent != 0 || p.InReview != 1 {
		t.Errorf("summary: %+v %v", p, err)
	}

	work, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "Work"})
	if err != nil {
		t.Fatal(err)
	}
	refused := map[string]error{}
	_, refused["start"] = s.StartTask(ctx, "PTM", fb.TaskKey, true, agent, "heron")
	_, refused["reopen"] = s.ReopenTask(ctx, "PTM", fb.TaskKey, model.OwnerUser, "")
	_, refused["complete"] = s.CompleteTask(ctx, "PTM", fb.TaskKey, "did it", false, false, true, agent, "heron")
	_, _, refused["cancel"] = s.CancelTask(ctx, "PTM", fb.TaskKey, "no", false, agent, "heron")
	_, refused["delete"] = s.DeleteTask(ctx, "PTM", fb.TaskKey, false, true, agent, "heron")
	_, _, refused["block other work"] = s.AddDependency(ctx, "PTM", work.Key, fb.TaskKey, agent, "heron")
	_, refused["review as an agent"] = s.ReviewTask(ctx, "PTM", fb.TaskKey, true, "", agent, "heron")
	for what, err := range refused {
		if appCode(err) != model.ErrCodeGuardrailUserTask || !strings.Contains(err.Error(), "by_user: true") {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestReviewAcceptsOrRejectsFeedback(t *testing.T) {
	s := feedbackStore(t)
	ctx := context.Background()
	yes, _ := report(t, s, slowShow())
	other := slowShow()
	other.Summary, other.Category = "Crash on add", "bug"
	no, _ := report(t, s, other)

	got, err := s.ReviewTask(ctx, "PTM", yes.TaskKey, true, "", model.OwnerUser, "")
	if err != nil || got.Status != model.StatusTodo || got.Review != "" || got.EffectiveState != model.EffectiveReady {
		t.Fatalf("accepted: %+v %v", got, err)
	}
	if _, err := s.StartTask(ctx, "PTM", yes.TaskKey, false, agent, "heron"); err != nil {
		t.Fatalf("an accepted task is ordinary work: %v", err)
	}

	if _, err := s.ReviewTask(ctx, "PTM", no.TaskKey, false, " ", model.OwnerUser, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("rejected without a reason: %v", err)
	}
	got, err = s.ReviewTask(ctx, "PTM", no.TaskKey, false, "Works as intended", model.OwnerUser, "")
	if err != nil || got.Kind != model.KindBug || got.Status != model.StatusCancelled || got.Review != "" ||
		got.EffectiveState != model.EffectiveCancelled || got.Resolution != "Works as intended" || got.CompletedAt == "" {
		t.Fatalf("rejected: %+v %v", got, err)
	}
	if _, err := s.ReviewTask(ctx, "PTM", no.TaskKey, true, "", model.OwnerUser, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("reviewed twice: %v", err)
	}
	if got, err := s.ReopenTask(ctx, "PTM", no.TaskKey, model.OwnerUser, ""); err != nil || got.Status != model.StatusTodo {
		t.Fatalf("a rejection can be undone: %+v %v", got, err)
	}
}

func TestRepeatedFeedbackRaisesACount(t *testing.T) {
	s := feedbackStore(t)
	ctx := context.Background()
	first, _ := report(t, s, slowShow())
	again := slowShow()
	again.Summary = "SHOW repeats the context"
	if fb, dup := report(t, s, again); !dup || fb.ID != first.ID || fb.Count != 2 || fb.TaskKey != first.TaskKey {
		t.Fatalf("repeat: %+v dup=%v", fb, dup)
	}
	old := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339Nano)
	if _, err := s.db.Exec(`UPDATE feedback SET created_at = ?`, old); err != nil {
		t.Fatal(err)
	}
	if fb, dup := report(t, s, slowShow()); !dup || fb.Count != 3 {
		t.Fatalf("still waiting for review: %+v dup=%v", fb, dup)
	}
	if _, err := s.ReviewTask(ctx, "PTM", first.TaskKey, true, "", model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if fb, dup := report(t, s, slowShow()); dup || fb.TaskKey == first.TaskKey {
		t.Fatalf("a day after it was accepted: %+v dup=%v", fb, dup)
	}
	if n, err := s.CountFeedbackSince(ctx, time.Now().Add(-24*time.Hour)); err != nil || n != 1 {
		t.Fatalf("reported today: %d %v", n, err)
	}
}

func TestFeedbackWithoutAProjectIsKeptUntilThereIsOne(t *testing.T) {
	s := newTestStore(t)
	if fb, _ := report(t, s, slowShow()); fb.ID == 0 || fb.TaskKey != "" {
		t.Fatalf("no project: %+v", fb)
	}
	if fb, dup := report(t, s, slowShow()); !dup || fb.Count != 2 {
		t.Fatalf("repeat without a project: %+v dup=%v", fb, dup)
	}
	if _, err := s.CreateProject(context.Background(), CreateProjectInput{Key: "PTM", Name: "ptm"}); err != nil {
		t.Fatal(err)
	}
	next := slowShow()
	next.Summary = "Another"
	if fb, _ := report(t, s, next); fb.TaskKey != "PTM-2" {
		t.Fatalf("new feedback: %+v", fb)
	}
	d, err := s.GetTask(context.Background(), "PTM", "PTM-1")
	if err != nil || d.Title != slowShow().Summary || d.Review != model.ReviewPending {
		t.Fatalf("the kept feedback: %+v %v", d.Task, err)
	}
}

// On a shared server the maintainers' project gets the task, and the reporter learns no key of it.
func TestFeedbackFromAnotherUserGoesToTheAdmin(t *testing.T) {
	_, alice, bob := twoOwners(t)
	ctx := context.Background()
	if _, err := alice.db.Exec(`UPDATE users SET is_admin = (id = ?)`, alice.UserID()); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Store{alice, bob} {
		if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "PTM", Name: "ptm"}); err != nil {
			t.Fatal(err)
		}
	}
	fb, _ := report(t, bob, slowShow())
	if fb.ID == 0 || fb.TaskKey != "" {
		t.Fatalf("bob learns the admin's task: %+v", fb)
	}
	if d, err := alice.GetTask(ctx, "PTM", "PTM-1"); err != nil || d.Review != model.ReviewPending {
		t.Fatalf("alice's task: %+v %v", d.Task, err)
	}
	if _, err := bob.GetTask(ctx, "PTM", "PTM-1"); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob's own project got it: %v", err)
	}
	if _, err := bob.ReviewTask(ctx, "PTM", "PTM-1", true, "", model.OwnerUser, ""); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob reviewed it: %v", err)
	}
}

func TestExportKeepsTasksInReview(t *testing.T) {
	s := feedbackStore(t)
	ctx := context.Background()
	fb, _ := report(t, s, slowShow())
	exp, err := s.ExportProject(ctx, "PTM")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteProject(ctx, "PTM", ProjectRemovalOptions{ByUser: true}, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportProject(ctx, exp, ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	if d, err := s.GetTask(ctx, "PTM", fb.TaskKey); err != nil || d.Review != model.ReviewPending || d.EffectiveState != model.EffectiveInReview {
		t.Fatalf("imported: %+v %v", d.Task, err)
	}
	exp.Tasks[0].Review = "maybe"
	if _, err := s.ImportProject(ctx, exp, ImportOptions{}); err == nil {
		t.Fatal("imported an invalid review state")
	}
}

func TestFindTasksInReview(t *testing.T) {
	s := feedbackStore(t)
	ctx := context.Background()
	pending, _ := report(t, s, slowShow())
	other := slowShow()
	other.Summary = "Rejected"
	no, _ := report(t, s, other)
	if _, err := s.ReviewTask(ctx, "PTM", no.TaskKey, false, "no", model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	for status, want := range map[model.Status]string{model.StatusFilterInReview: pending.TaskKey, model.StatusCancelled: no.TaskKey} {
		got, err := s.ListTasks(ctx, ListTasksFilter{ProjectKey: "PTM", Status: &status})
		if err != nil || len(got) != 1 || got[0].Key != want {
			t.Errorf("status %s: %+v %v, want %s", status, got, err, want)
		}
	}
}

func TestFeedbackValidation(t *testing.T) {
	s := feedbackStore(t)
	for name, change := range map[string]func(*model.NewFeedback){
		"category":     func(f *model.NewFeedback) { f.Category = "rant" },
		"severity":     func(f *model.NewFeedback) { f.Severity = "huge" },
		"summary":      func(f *model.NewFeedback) { f.Summary = "  " },
		"long summary": func(f *model.NewFeedback) { f.Summary = strings.Repeat("x", model.MaxFeedbackSummary+1) },
		"long details": func(f *model.NewFeedback) { f.Details = strings.Repeat("x", model.MaxFeedbackText+1) },
		"context":      func(f *model.NewFeedback) { f.Context = json.RawMessage(`[1]`) },
		"large context": func(f *model.NewFeedback) {
			f.Context = json.RawMessage(`{"a":"` + strings.Repeat("x", model.MaxFeedbackContext) + `"}`)
		},
	} {
		in := slowShow()
		change(&in)
		if _, _, err := s.AddFeedback(context.Background(), "PTM", in); appCode(err) != model.ErrCodeValidation {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTreeStatusFilterKnowsReview(t *testing.T) {
	st := feedbackStore(t)
	ctx := context.Background()
	if _, _, err := st.AddFeedback(ctx, "PTM", model.NewFeedback{Category: "docs", Summary: "unclear"}); err != nil {
		t.Fatal(err)
	}
	for status, want := range map[model.Status]int{model.StatusFilterInReview: 1, model.StatusCancelled: 0} {
		tree, err := st.GetTreeWithOptions(ctx, TreeOptions{ProjectKey: "PTM", Status: &status})
		if err != nil || len(tree) != want {
			t.Errorf("%s: %d tasks, %v; want %d", status, len(tree), err, want)
		}
	}
}

// The review list is the receiving project's owner's; an admin also sees what has no task yet.
func TestFeedbackToReview(t *testing.T) {
	_, s, other := twoOwners(t)
	ctx := context.Background()
	if _, err := s.db.Exec(`UPDATE users SET is_admin = (id = ?)`, s.UserID()); err != nil {
		t.Fatal(err)
	}
	add := func(st *Store, summary string) {
		t.Helper()
		if _, _, err := st.AddFeedback(ctx, "PTM", model.NewFeedback{Category: "docs", Summary: summary}); err != nil {
			t.Fatal(err)
		}
	}
	summaries := func(st *Store) string {
		t.Helper()
		list, err := st.FeedbackToReview(ctx, "PTM")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range list {
			out = append(out, r.TaskKey+":"+r.Summary)
		}
		return strings.Join(out, " ")
	}
	add(other, "early")
	if got := summaries(s); got != ":early" {
		t.Fatalf("without a receiving project: %q", got)
	}
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "PTM", Name: "ptm"}); err != nil {
		t.Fatal(err)
	}
	if got := summaries(other); got != "" {
		t.Fatalf("a reporter's list: %q", got)
	}
	if got := summaries(s); got != "PTM-1:early" {
		t.Fatalf("once the project exists: %q", got)
	}
	add(s, "late")
	if got := summaries(s); got != "PTM-1:early PTM-2:late" {
		t.Fatalf("admin's list: %q", got)
	}
	if got := summaries(other); got != "" {
		t.Fatalf("the reporter's list: %q", got)
	}
	if _, err := s.ReviewTask(ctx, "", "PTM-1", true, "", model.OwnerUser, "me"); err != nil {
		t.Fatal(err)
	}
	if got := summaries(s); got != "PTM-2:late" {
		t.Fatalf("after accepting one: %q", got)
	}
}
