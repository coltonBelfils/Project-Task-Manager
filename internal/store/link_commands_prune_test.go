package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

func TestPruneLinkCommands(t *testing.T) {
	s, ctx := setupProject(t)
	tk := add(t, s, ctx, CreateTaskInput{Title: "Work"})
	open, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "RV", TaskKey: tk.Key, Machine: "mac", Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	for _, c := range []struct {
		id, status string
		age        time.Duration
		run        int64
	}{
		{"fresh", model.CommandSucceeded, 29 * day, 0},
		{"old", model.CommandSucceeded, 31 * day, 0},
		{"old-failed", model.CommandFailed, 31 * day, 0},
		{"old-open-run", model.CommandSucceeded, 100 * day, open.ID},
		{"ancient", model.CommandCancelled, 91 * day, 0},
		{"queued", "", 100 * day, 0},
		{"sent", "dispatched", 100 * day, 0},
	} {
		cmd := model.LinkCommand{ID: c.id, Machine: "mac", Kind: model.LinkCmdVerifyRun, Payload: json.RawMessage(`{"prompt":"secret plan"}`), RunID: c.run}
		if _, err := s.EnqueueLinkCommand(ctx, cmd); err != nil {
			t.Fatal(err)
		}
		at := now.Add(-c.age).Format(time.RFC3339Nano)
		if c.status != "" && c.status != "dispatched" {
			if _, err := s.CompleteLinkCommand(ctx, c.id, c.status, json.RawMessage(`{"out":"long output"}`), "it said this", 5); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE link_commands SET finished_at = ? WHERE id = ?`, at, c.id); err != nil {
				t.Fatal(err)
			}
		}
		if c.status == "dispatched" {
			if _, err := s.db.Exec(`UPDATE link_commands SET status = 'dispatched', dispatched_at = ? WHERE id = ?`, at, c.id); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.db.Exec(`UPDATE link_commands SET created_at = ? WHERE id = ?`, at, c.id); err != nil {
			t.Fatal(err)
		}
	}
	other := ForUser(s.db, s.userID+1)
	if b, d, err := other.PruneLinkCommands(ctx, now); err != nil || b != 0 || d != 0 {
		t.Fatalf("another user's prune: %d %d %v", b, d, err)
	}
	if b, d, err := s.PruneLinkCommands(ctx, now); err != nil || b != 2 || d != 1 {
		t.Fatalf("blanked %d deleted %d %v, want 2 and 1", b, d, err)
	}
	if b, d, err := s.PruneLinkCommands(ctx, now); err != nil || b != 0 || d != 0 {
		t.Fatalf("second prune: %d %d %v", b, d, err)
	}
	for id, blank := range map[string]bool{"fresh": false, "old": true, "old-failed": true, "old-open-run": false, "queued": false, "sent": false} {
		c, err := s.GetLinkCommand(ctx, id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if got := !strings.Contains(string(c.Payload), "secret plan") && len(c.Result) == 0 && c.Error == ""; got != blank {
			t.Errorf("%s: blank %v, want %v: %+v", id, got, blank, c)
		}
		if blank && (c.Kind != model.LinkCmdVerifyRun || c.FinishedAt == "" || c.DurationMS != 5) {
			t.Errorf("%s lost what ran and when: %+v", id, c)
		}
	}
	if _, err := s.GetLinkCommand(ctx, "ancient"); appCode(err) != model.ErrCodeNotFound {
		t.Errorf("ancient command: %v", err)
	}
}
