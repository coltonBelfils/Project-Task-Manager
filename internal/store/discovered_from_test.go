package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestDiscoveredFromAutoAndExplicit(t *testing.T) {
	conn := openTestDB(t, filepath.Join(t.TempDir(), "df.db"))
	s := NewLocal(conn)
	ctx := context.Background()

	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "DF", Name: "Discovered From"}); err != nil {
		t.Fatal(err)
	}

	// 1. Zero in-progress tasks -> no auto discovered_from ref.
	epic, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DF", Title: "Epic", Kind: model.KindEpic})
	if err != nil {
		t.Fatal(err)
	}
	t1, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DF", ParentRef: epic.Key, Title: "Leaf 1"})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DF", Title: "Leaf 2"})
	if err != nil {
		t.Fatal(err)
	}
	d1, _ := s.GetTask(ctx, "DF", t1.Key)
	if len(d1.References) != 0 {
		t.Fatalf("expected 0 refs with 0 in-progress tasks, got %+v", d1.References)
	}

	// 2. Start Leaf 1 (which also bubbles Epic to in_progress).
	// Because Epic has an open child, only Leaf 1 is an in-progress leaf!
	if _, err := s.StartTask(ctx, "DF", t1.Key, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	found, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DF", Title: "Follow-up bug", Kind: model.KindBug})
	if err != nil {
		t.Fatal(err)
	}
	df, _ := s.GetTask(ctx, "DF", found.Key)
	if len(df.References) != 1 || df.References[0].RelationType != model.RelDiscoveredFrom || df.References[0].ToKey != t1.Key {
		t.Fatalf("expected auto discovered_from -> %s, got %+v", t1.Key, df.References)
	}

	// 3. LogCompletedTask while 1 task in-progress also links discovered_from.
	logged, err := s.LogCompletedTask(ctx, CreateTaskInput{ProjectKey: "DF", Title: "Quick fix"}, "Fixed typo")
	if err != nil {
		t.Fatal(err)
	}
	dl, _ := s.GetTask(ctx, "DF", logged.Task.Key)
	if len(dl.References) != 1 || dl.References[0].RelationType != model.RelDiscoveredFrom || dl.References[0].ToKey != t1.Key {
		t.Fatalf("expected LogCompletedTask auto discovered_from -> %s, got %+v", t1.Key, dl.References)
	}

	// 4. Start Leaf 2 -> now 2 in-progress leaves -> no auto link.
	if _, err := s.StartTask(ctx, "DF", t2.Key, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	ambig, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DF", Title: "Ambiguous follow-up"})
	if err != nil {
		t.Fatal(err)
	}
	da, _ := s.GetTask(ctx, "DF", ambig.Key)
	if len(da.References) != 0 {
		t.Fatalf("expected 0 refs with 2 in-progress leaves, got %+v", da.References)
	}

	// 5. Explicit discovered_from via AddReference and inline Refs works even with 2 in-progress tasks.
	if _, _, _, err := s.AddReference(ctx, "DF", ambig.Key, t2.Key, model.RelDiscoveredFrom, "Found in review", model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	da, _ = s.GetTask(ctx, "DF", ambig.Key)
	if len(da.References) != 1 || da.References[0].RelationType != model.RelDiscoveredFrom || da.References[0].ToKey != t2.Key {
		t.Fatalf("expected explicit discovered_from -> %s, got %+v", t2.Key, da.References)
	}

	explicitInline, err := s.CreateTask(ctx, CreateTaskInput{
		ProjectKey: "DF",
		Title:      "Explicit inline ref",
		Refs:       []InlineRefInput{{To: t1.Key, RelationType: model.RelDiscoveredFrom, Note: "Inline"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dei, _ := s.GetTask(ctx, "DF", explicitInline.Key)
	if len(dei.References) != 1 || dei.References[0].RelationType != model.RelDiscoveredFrom || dei.References[0].ToKey != t1.Key || dei.References[0].Note != "Inline" {
		t.Fatalf("expected explicit inline discovered_from, got %+v", dei.References)
	}
}

// A batch records where it came from on its top-level tasks only (PTM-941).
func TestDiscoveredFromInBatches(t *testing.T) {
	s, ctx := setupProject(t)
	other := add(t, s, ctx, CreateTaskInput{Title: "other"})
	held := add(t, s, ctx, CreateTaskInput{Title: "held"})
	if _, err := s.StartTask(ctx, "RV", held.Key, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	batch := func(role model.OwnerRole, items ...BatchTaskItem) []model.Task {
		t.Helper()
		res, err := s.BatchCreateTasks(ctx, BatchCreateTasksInput{ProjectKey: "RV", ActorRole: role, Tasks: items})
		if err != nil {
			t.Fatal(err)
		}
		return res.Tasks
	}
	from := func(tk model.Task) string {
		t.Helper()
		var keys []string
		for _, r := range status(t, s, ctx, tk.Key).References {
			if r.RelationType == model.RelDiscoveredFrom {
				keys = append(keys, r.ToKey)
			}
		}
		return strings.Join(keys, ",")
	}

	got := batch(model.OwnerAgent,
		BatchTaskItem{Title: "plan", TmpID: "p"},
		BatchTaskItem{Title: "step", ParentRef: "@p"},
		BatchTaskItem{Title: "single"},
		BatchTaskItem{Title: "explicit", Refs: []InlineRefInput{{To: other.Key, RelationType: model.RelDiscoveredFrom}}},
		BatchTaskItem{Title: "under other", ParentRef: other.Key})
	for i, want := range []string{held.Key, "", held.Key, other.Key, ""} {
		if g := from(got[i]); g != want {
			t.Errorf("%s: discovered_from %q, want %q", got[i].Title, g, want)
		}
	}
	if g := from(batch(model.OwnerUser, BatchTaskItem{Title: "the user's"})[0]); g != "" {
		t.Errorf("a user's batch got discovered_from %s", g)
	}
	// Subtasks of the held task itself need no ref, and do not hide it from the rest of the batch.
	got = batch(model.OwnerAgent, BatchTaskItem{Title: "subtask", ParentRef: held.Key}, BatchTaskItem{Title: "aside"})
	if a, b := from(got[0]), from(got[1]); a != "" || b != held.Key {
		t.Errorf("subtask %q, aside %q; want none and %s", a, b, held.Key)
	}
}
