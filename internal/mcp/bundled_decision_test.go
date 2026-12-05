package mcp

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestBundledDecisionReason(t *testing.T) {
	bundled := []struct{ title, desc string }{
		{"Which message-passing and synchronization primitives should std provide, and is select syntax or an API?", ""},
		{"Should we use SQLite? Which ORM?", ""},
		{"Pools vs threads, SIMD vs scalar, sync vs async", ""},
		{"Concurrency primitives for std", "- Should std ship channels?\n- Is select syntax or an API?\n- Do we need a barrier?"},
		{"Which DB should we use and whether to shard?", ""},
	}
	for _, c := range bundled {
		if bundledDecisionReason(c.title, c.desc) == "" {
			t.Errorf("expected %q to look bundled", c.title)
		}
	}
	atomic := []struct{ title, desc string }{
		{"Which storage engine?", "Affects deployment. SQLite is simpler; Postgres scales. Recommendation: SQLite."},
		{"SQLite vs Postgres for storage?", "Why does this matter? Deployment depends on it."},
		{"Should the cache key include is_admin?", ""},
		{"Name for the CLI", "Options:\n1) ptm\n2) tasks"},
		{"Use channels for the worker pool?", "Is this blocking? No."},
	}
	for _, c := range atomic {
		if r := bundledDecisionReason(c.title, c.desc); r != "" {
			t.Errorf("expected %q to look atomic, got %q", c.title, r)
		}
	}
}

func TestBundledDecisionWarnings(t *testing.T) {
	srv, _ := feedbackServer(t)
	var ask writeReply
	mustToolJSON(t, srv, "ptm_ask", map[string]any{"project": "FB",
		"question": "Which primitives should std provide, and is select syntax or an API?", "context": "Shapes the runtime."}, &ask)
	if len(ask.Warnings) != 1 || !strings.Contains(ask.Warnings[0], ask.Key+" may bundle several decisions") {
		t.Fatalf("ptm_ask: expected a bundled-decision warning, got %+v", ask.Warnings)
	}
	var single writeReply
	mustToolJSON(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "Which storage engine?", "context": "Affects deployment."}, &single)
	if len(single.Warnings) != 0 {
		t.Fatalf("ptm_ask: atomic decision should not warn, got %+v", single.Warnings)
	}

	add := addTask(t, srv, map[string]any{"title": "Use SQLite? Which ORM?", "kind": "decision", "owner_role": "user"})
	if len(add.Warnings) != 1 || !strings.Contains(add.Warnings[0], add.Key) {
		t.Fatalf("ptm_add decision: expected a warning, got %+v", add.Warnings)
	}
	plain := addTask(t, srv, map[string]any{"title": "Fix parser? Or rewrite?"})
	if len(plain.Warnings) != 0 {
		t.Fatalf("ptm_add task: only decisions and questions are checked, got %+v", plain.Warnings)
	}

	var batch multiWriteReply
	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "FB", "tasks": []map[string]any{
		{"title": "Write docs"},
		{"title": "Pools vs threads, SIMD vs scalar", "kind": "decision", "owner_role": "user"},
	}}, &batch)
	if len(batch.Warnings) != 1 || len(batch.Tasks) != 2 || !strings.Contains(batch.Warnings[0], batch.Tasks[1].Key+" may bundle") {
		t.Fatalf("batch: expected one warning naming %+v, got %+v", batch.Tasks, batch.Warnings)
	}
}

func TestSplitDecisionResolvesFromSubDecisions(t *testing.T) {
	srv, _ := feedbackServer(t)
	work := addTask(t, srv, map[string]any{"title": "Implement concurrency"})
	var ask writeReply
	mustToolJSON(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "Concurrency primitives for std",
		"context": "Several parts.", "blocks": []string{work.Key}}, &ask)

	var split multiWriteReply
	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "FB", "split": ask.Key,
		"tasks": []string{"Ship channels in std?", "Select as syntax or API?"}}, &split)
	if len(split.Tasks) != 2 {
		t.Fatalf("split: %+v", split)
	}
	for _, c := range split.Tasks {
		var d model.TaskDetail
		mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": c.Key}, &d)
		if d.Kind != model.KindDecision || d.OwnerRole != model.OwnerUser {
			t.Fatalf("split of a decision should yield for:user decisions, got %s %s", d.Kind, d.OwnerRole)
		}
	}

	var first writeReply
	mustToolJSON(t, srv, "ptm_resolve", map[string]any{"project": "FB", "task": split.Tasks[0].Key, "resolution": "Yes, bounded and unbounded", "by_user": true}, &first)
	if len(first.AutoCompleted) != 0 {
		t.Fatalf("parent must stay open while a sub-decision is open: %+v", first.WriteEffects)
	}
	var second writeReply
	mustToolJSON(t, srv, "ptm_resolve", map[string]any{"project": "FB", "task": split.Tasks[1].Key, "resolution": "An API", "by_user": true}, &second)
	if len(second.AutoCompleted) != 1 || second.AutoCompleted[0] != ask.Key {
		t.Fatalf("expected %s auto-resolved, got %+v", ask.Key, second.WriteEffects)
	}
	var parent model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": ask.Key}, &parent)
	if parent.Status != model.StatusDone || !strings.Contains(parent.Resolution, "Yes, bounded and unbounded") ||
		!strings.Contains(parent.Resolution, split.Tasks[1].Key+" Select as syntax or API?: An API") {
		t.Fatalf("parent: %s %q", parent.Status, parent.Resolution)
	}
	var w model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": work.Key}, &w)
	if w.EffectiveState != model.EffectiveReady {
		t.Fatalf("work blocked on the parent decision should be ready, got %s", w.EffectiveState)
	}
}
