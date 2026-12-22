package store

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"ptm/internal/model"
)

// Project keys are unique per user only: one user's open review task must not swallow another
// user's (PTM-828).
func TestAgentChangeReviewStaysWithItsOwner(t *testing.T) {
	_, alice, bob := twoOwners(t)
	ctx := context.Background()
	on, off := true, false
	reviews := func(st *Store) []model.Task {
		t.Helper()
		list, err := st.ListTasks(ctx, ListTasksFilter{ProjectKey: "APP", Tag: AgentChangeReviewTag})
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	for _, st := range []*Store{alice, bob} {
		if _, err := st.CreateProject(ctx, CreateProjectInput{Key: "APP", Name: "App"}); err != nil {
			t.Fatal(err)
		}
	}
	// Alice's review task gets a number Bob's project does not have.
	if _, err := alice.CreateTask(ctx, CreateTaskInput{ProjectKey: "APP", Title: "First"}); err != nil {
		t.Fatal(err)
	}
	if err := alice.SetTeamSettings(ctx, "APP", &on, nil, nil, model.OwnerAgent, "a"); err != nil {
		t.Fatal(err)
	}
	if err := bob.SetTeamSettings(ctx, "APP", &on, nil, nil, model.OwnerAgent, "b"); err != nil {
		t.Fatalf("bob's change failed on alice's review task: %v", err)
	}
	if a, b := reviews(alice), reviews(bob); len(a) != 1 || len(b) != 1 || a[0].ID == b[0].ID {
		t.Fatalf("review tasks: alice %+v, bob %+v", a, b)
	}
	// A second change comments on the user's own open review task.
	if err := bob.SetTeamSettings(ctx, "APP", &off, nil, nil, model.OwnerAgent, "b"); err != nil {
		t.Fatal(err)
	}
	b := reviews(bob)
	if len(b) != 1 {
		t.Fatalf("bob's review tasks: %+v", b)
	}
	d, err := bob.GetTask(ctx, "APP", b[0].Key)
	if err != nil || len(d.Comments) != 1 {
		t.Fatalf("comments: %+v %v", d.Comments, err)
	}
}

func TestNoteReviewDetailKeepsRunesWhole(t *testing.T) {
	body := "x" + strings.Repeat("é", reviewBodyLimit) // the byte limit falls inside an é
	got := noteReviewDetail("Edited", nil, &model.Note{Title: "T", Body: body, Pinned: true})
	if !utf8.ValidString(got) || !strings.Contains(got, "é…") {
		t.Fatalf("cut body is not valid UTF-8 ending in …: %q", got[len(got)-20:])
	}
}

func TestMarkRunEscalatedChecksOwner(t *testing.T) {
	_, alice, bob := twoOwners(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, alice)
	if _, err := alice.JoinTeam(ctx, model.JoinRequest{Project: "DSP", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.StartTask(WithAgent(ctx, "heron"), "DSP", task.Key, false, model.OwnerAgent, "heron"); err != nil {
		t.Fatal(err)
	}
	run, err := alice.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, AgentName: "heron", Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	escalated := func() bool {
		t.Helper()
		list, err := alice.ListTaskAttempts(ctx, "DSP", task.Key)
		if err != nil || len(list) != 1 {
			t.Fatalf("attempts: %+v %v", list, err)
		}
		return list[0].Escalated
	}
	if err := bob.MarkRunEscalated(ctx, run.ID, "nope"); appCode(err) != model.ErrCodeNotFound {
		t.Errorf("bob escalated alice's run: %v", err)
	}
	if escalated() {
		t.Fatal("bob changed alice's attempt")
	}
	if err := alice.MarkRunEscalated(ctx, run.ID, "verify failed"); err != nil || !escalated() {
		t.Fatalf("alice's own run: %v", err)
	}
}
