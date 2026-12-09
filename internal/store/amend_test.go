package store

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestUserAmendsAnsweredDecision(t *testing.T) {
	s, ctx := setupProject(t)
	dec := add(t, s, ctx, CreateTaskInput{Title: "Which colour?", Kind: model.KindDecision, OwnerRole: model.OwnerUser})
	open := add(t, s, ctx, CreateTaskInput{Title: "Paint it", DependsOn: []string{dec.Key}})
	finished := add(t, s, ctx, CreateTaskInput{Title: "Buy brushes", DependsOn: []string{dec.Key}})
	other := add(t, s, ctx, CreateTaskInput{Title: "Unrelated"})
	resolve := func(text string, byUser bool) (model.CompleteResult, error) {
		return s.CompleteTask(ctx, "", dec.Key, text, byUser, false, false, agent, "")
	}
	if _, err := resolve("Blue", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "", finished.Key, "bought", false, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	// Without the user's word an agent still cannot touch the answer.
	if _, err := resolve("Green", false); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("agent amend: %v", err)
	}
	if _, err := resolve("  ", true); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("empty amendment: %v", err)
	}
	res, err := resolve("Navy, not sky blue", true)
	if err != nil {
		t.Fatal(err)
	}
	got := res.Task.Resolution
	if !strings.HasPrefix(got, "Blue\n\nAmended ") || !strings.HasSuffix(got, ": Navy, not sky blue") || res.Task.Status != model.StatusDone {
		t.Fatalf("resolution: %q status %s", got, res.Task.Status)
	}
	for key, want := range map[string]bool{open.Key: true, finished.Key: false, other.Key: false} {
		d, err := s.GetTask(ctx, "", key)
		if err != nil {
			t.Fatal(err)
		}
		if d.Task.NeedsUpdate != want {
			t.Fatalf("%s needs_update = %v, want %v", key, d.Task.NeedsUpdate, want)
		}
		if want && !strings.Contains(d.Task.NeedsUpdateReason, "Navy") {
			t.Fatalf("reason: %q", d.Task.NeedsUpdateReason)
		}
	}
	// A second amendment stacks under the first.
	res, err = resolve("Matte finish", true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(res.Task.Resolution, "Amended ") != 2 || !strings.HasPrefix(res.Task.Resolution, "Blue\n\n") {
		t.Fatalf("second amendment: %q", res.Task.Resolution)
	}
	// Agent-owned tasks keep the old rule: done is done.
	if _, err := s.CompleteTask(ctx, "", finished.Key, "again", true, false, false, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("agent task: %v", err)
	}
}
