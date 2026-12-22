package feedback

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ptm-feedback.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var ae *model.AppError
	if !errors.As(err, &ae) || ae.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func add(t *testing.T, s *Store, in Input) Entry {
	t.Helper()
	e, _, err := s.Add(context.Background(), in)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	return e
}

func TestOpenCreatesSeparateDatabaseWithOnlyFeedbackSchema(t *testing.T) {
	s, path := openTest(t)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("feedback db file not created: %v", err)
	}
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('tasks','projects','users')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("feedback db must not carry the main schema; found %d main tables", n)
	}
	// Reopening applies nothing new and keeps data.
	add(t, s, Input{UserID: 1, Category: "docs", Summary: "x"})
	_ = s.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := s2.List(context.Background(), Viewer{UserID: 1}, Filter{})
	if err != nil || len(got) != 1 {
		t.Fatalf("reopen: %v %v", got, err)
	}
}

func TestAddRoundTripAndDefaults(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	e := add(t, s, Input{
		UserID: 1, UserHandle: "local", AuthorName: " claude ", ClientName: "claude-code", ClientVersion: "2.1",
		ProjectKey: "PTM", Category: " Ergonomics ", Tool: "ptm_add", Summary: "  batch needs tmp ids  ",
		Details: "d", Suggestion: "s", Example: "ex", Context: json.RawMessage(`{"recent":[{"tool":"ptm_add"}]}`),
	})
	if e.ID == 0 || e.Category != "ergonomics" || e.Severity != "medium" || e.Status != "new" || e.Count != 1 ||
		e.AuthorRole != "agent" || e.AuthorName != "claude" || e.Summary != "batch needs tmp ids" {
		t.Fatalf("unexpected entry: %+v", e)
	}
	if !strings.Contains(string(e.Context), "ptm_add") {
		t.Fatalf("context lost: %s", e.Context)
	}
	got, err := s.Get(ctx, Viewer{UserID: 1}, e.ID)
	if err != nil || got.ClientName != "claude-code" || got.ProjectKey != "PTM" || got.Example != "ex" {
		t.Fatalf("Get: %+v %v", got, err)
	}
}

func TestAddValidation(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	base := Input{UserID: 1, Category: "bug", Summary: "ok"}
	cases := map[string]func(*Input){
		"missing category": func(in *Input) { in.Category = "" },
		"bad category":     func(in *Input) { in.Category = "rant" },
		"missing summary":  func(in *Input) { in.Summary = "  " },
		"long summary":     func(in *Input) { in.Summary = strings.Repeat("é", MaxSummary+1) },
		"long details":     func(in *Input) { in.Details = strings.Repeat("x", MaxText+1) },
		"bad severity":     func(in *Input) { in.Severity = "urgent" },
		"bad role":         func(in *Input) { in.AuthorRole = "robot" },
		"context array":    func(in *Input) { in.Context = json.RawMessage(`[1]`) },
		"context too big":  func(in *Input) { in.Context = json.RawMessage(`{"a":"` + strings.Repeat("x", MaxContext) + `"}`) },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			in := base
			mut(&in)
			_, _, err := s.Add(ctx, in)
			wantCode(t, err, model.ErrCodeValidation)
		})
	}
	// Exactly at the limit is fine.
	in := base
	in.Summary = strings.Repeat("é", MaxSummary)
	add(t, s, in)
}

func TestViewerScoping(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	a := add(t, s, Input{UserID: 2, Category: "docs", Summary: "alice"})
	b := add(t, s, Input{UserID: 3, Category: "docs", Summary: "bob"})

	alice := Viewer{UserID: 2}
	list, err := s.List(ctx, alice, Filter{})
	if err != nil || len(list) != 1 || list[0].ID != a.ID {
		t.Fatalf("alice sees only her own: %+v %v", list, err)
	}
	// A non-admin's user filter cannot widen the scope.
	list, _ = s.List(ctx, alice, Filter{UserID: 3})
	if len(list) != 1 || list[0].ID != a.ID {
		t.Fatalf("user filter must not leak: %+v", list)
	}
	_, err = s.Get(ctx, alice, b.ID)
	wantCode(t, err, model.ErrCodeNotFound)
	_, err = s.Triage(ctx, alice, b.ID, Update{Status: ptr("acknowledged")})
	wantCode(t, err, model.ErrCodeNotFound)

	admin := Viewer{UserID: 1, Admin: true}
	list, _ = s.List(ctx, admin, Filter{})
	if len(list) != 2 {
		t.Fatalf("admin sees all: %+v", list)
	}
	list, _ = s.List(ctx, admin, Filter{UserID: 3})
	if len(list) != 1 || list[0].ID != b.ID {
		t.Fatalf("admin user filter: %+v", list)
	}
	if _, err := s.Triage(ctx, admin, b.ID, Update{Status: ptr("acknowledged")}); err != nil {
		t.Fatalf("admin triage: %v", err)
	}
}

func TestListFilters(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	v := Viewer{UserID: 1}
	e1 := add(t, s, Input{UserID: 1, Category: "docs", Tool: "ptm_add", Summary: "1"})
	add(t, s, Input{UserID: 1, Category: "bug", Tool: "ptm_next", Summary: "2"})
	e3 := add(t, s, Input{UserID: 1, Category: "docs", Tool: "ptm_next", Summary: "3"})
	if _, err := s.Triage(ctx, v, e3.ID, Update{Status: ptr("done")}); err != nil {
		t.Fatal(err)
	}

	count := func(f Filter) int {
		t.Helper()
		l, err := s.List(ctx, v, f)
		if err != nil {
			t.Fatalf("List(%+v): %v", f, err)
		}
		return len(l)
	}
	if n := count(Filter{Category: "docs"}); n != 2 {
		t.Errorf("category: %d", n)
	}
	if n := count(Filter{Tool: "ptm_next"}); n != 2 {
		t.Errorf("tool: %d", n)
	}
	if n := count(Filter{Status: "open"}); n != 2 {
		t.Errorf("open: %d", n)
	}
	if n := count(Filter{Status: "done"}); n != 1 {
		t.Errorf("done: %d", n)
	}
	if n := count(Filter{Limit: 1}); n != 1 {
		t.Errorf("limit: %d", n)
	}
	if n := count(Filter{Since: "2999-01-01"}); n != 0 {
		t.Errorf("since: %d", n)
	}
	l, _ := s.List(ctx, v, Filter{})
	if l[len(l)-1].ID != e1.ID {
		t.Errorf("newest first expected")
	}
	_, err := s.List(ctx, v, Filter{Status: "closed"})
	wantCode(t, err, model.ErrCodeValidation)
	_, err = s.List(ctx, v, Filter{Category: "nope"})
	wantCode(t, err, model.ErrCodeValidation)
}

func TestTriage(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	v := Viewer{UserID: 1}
	a := add(t, s, Input{UserID: 1, Category: "docs", Summary: "a"})
	b := add(t, s, Input{UserID: 1, Category: "docs", Summary: "b"})

	e, err := s.Triage(ctx, v, a.ID, Update{Status: ptr("planned"), TaskRef: ptr("ptm-170"), TriageNote: ptr(" soon ")})
	if err != nil || e.Status != "planned" || e.TaskRef != "PTM-170" || e.TriageNote != "soon" {
		t.Fatalf("triage: %+v %v", e, err)
	}
	_, err = s.Triage(ctx, v, b.ID, Update{Status: ptr("duplicate")})
	wantCode(t, err, model.ErrCodeValidation)
	e, err = s.Triage(ctx, v, b.ID, Update{DuplicateOf: &a.ID})
	if err != nil || e.Status != "duplicate" || e.DuplicateOf == nil || *e.DuplicateOf != a.ID {
		t.Fatalf("duplicate: %+v %v", e, err)
	}
	_, err = s.Triage(ctx, v, a.ID, Update{DuplicateOf: &a.ID})
	wantCode(t, err, model.ErrCodeValidation)
	_, err = s.Triage(ctx, v, a.ID, Update{Status: ptr("closed")})
	wantCode(t, err, model.ErrCodeValidation)
	_, err = s.Triage(ctx, v, a.ID, Update{})
	wantCode(t, err, model.ErrCodeValidation)
	_, err = s.Triage(ctx, v, 999, Update{Status: ptr("done")})
	wantCode(t, err, model.ErrCodeNotFound)
}

func ptr[T any](v T) *T { return &v }

func TestAddFoldsDuplicates(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	in := Input{UserID: 1, Category: "efficiency", Tool: "ptm_next", Summary: "Too verbose"}
	first, dup, err := s.Add(ctx, in)
	if err != nil || dup {
		t.Fatalf("first: %v dup=%v", err, dup)
	}
	in.Summary = "  too VERBOSE "
	again, dup, err := s.Add(ctx, in)
	if err != nil || !dup || again.ID != first.ID || again.Count != 2 {
		t.Fatalf("duplicate not folded: %+v dup=%v err=%v", again, dup, err)
	}
	// Different tool, other user, or a closed earlier entry: stored separately.
	other := []Input{
		{UserID: 1, Category: "efficiency", Tool: "ptm_find", Summary: "too verbose"},
		{UserID: 2, Category: "efficiency", Tool: "ptm_next", Summary: "too verbose"},
		{UserID: 1, Category: "docs", Tool: "ptm_next", Summary: "too verbose"},
	}
	for _, o := range other {
		if _, dup, _ := s.Add(ctx, o); dup {
			t.Errorf("%+v folded into another entry", o)
		}
	}
	if _, err := s.Triage(ctx, Viewer{UserID: 1}, first.ID, Update{Status: ptr("done")}); err != nil {
		t.Fatal(err)
	}
	if e, dup, _ := s.Add(ctx, in); dup || e.ID == first.ID {
		t.Fatalf("a report after the earlier one was closed must be new: %+v", e)
	}
	// Old entries outside the window are not folded.
	if _, err := s.DB().Exec(`UPDATE feedback SET created_at = '2000-01-01T00:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	if _, dup, _ := s.Add(ctx, in); dup {
		t.Fatal("entry outside the dedup window was folded")
	}
	n, err := s.CountSince(ctx, 1, time.Now().Add(-time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("CountSince = %d, %v", n, err)
	}
}

// Task keys are unique per user only, so a link is followed in the store of the user who made
// it (PTM-828).
func TestSyncTasksFollowsTheLinkersTask(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	conn, err := db.Open(filepath.Join(t.TempDir(), "ptm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Exec(`INSERT INTO users(id, handle, created_at, updated_at) VALUES (2, 'boss', 'n', 'n'), (3, 'bob', 'n', 'n')`); err != nil {
		t.Fatal(err)
	}
	adminStore, bobStore := store.ForUser(conn, 2), store.ForUser(conn, 3)
	admin, bob := Viewer{UserID: 2, Admin: true}, Viewer{UserID: 3}
	for _, st := range []*store.Store{adminStore, bobStore} {
		if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "APP", Name: "App"}); err != nil {
			t.Fatal(err)
		}
	}
	promote := func(v Viewer, st *store.Store, summary string) (int64, string) {
		t.Helper()
		e := add(t, s, Input{UserID: 3, Category: "docs", Summary: summary})
		res, err := s.Promote(ctx, v, st, PromoteInput{IDs: []int64{e.ID}, ProjectKey: "APP", ActorRole: model.OwnerUser})
		if err != nil {
			t.Fatal(err)
		}
		return e.ID, res.Task.Key
	}
	status := func(id int64, want string) {
		t.Helper()
		if e, err := s.Get(ctx, admin, id); err != nil || e.Status != want {
			t.Fatalf("feedback %d: status %q, want %q (%v)", id, e.Status, want, err)
		}
	}
	sync := func(v Viewer, st *store.Store) {
		t.Helper()
		if _, err := s.SyncTasks(ctx, v, st); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(st *store.Store, key string) {
		t.Helper()
		if _, err := st.CompleteTask(ctx, "APP", key, "ok", true, false, false, model.OwnerUser, ""); err != nil {
			t.Fatal(err)
		}
	}

	// Both of Bob's entries are linked to an APP-1: his own, and the admin's.
	byBob, bobTask := promote(bob, bobStore, "bob's own")
	byAdmin, adminTask := promote(admin, adminStore, "taken by the admin")
	if bobTask != "APP-1" || adminTask != "APP-1" {
		t.Fatalf("want the same key twice, got %s and %s", bobTask, adminTask)
	}
	finish(adminStore, "APP-1")
	sync(admin, adminStore)
	status(byBob, "planned")
	status(byAdmin, "done")

	finish(bobStore, "APP-1")
	sync(admin, adminStore)
	status(byBob, "done")

	// Bob sees the outcome of the admin's task without having access to it.
	byAdmin2, key := promote(admin, adminStore, "taken as well")
	finish(adminStore, key)
	sync(bob, bobStore)
	status(byAdmin2, "done")

	// A link made before the linker was recorded belongs to the entry's author.
	old, key := promote(bob, bobStore, "older link")
	if _, err := s.DB().Exec(`UPDATE feedback SET task_user_id = 0 WHERE id = ?`, old); err != nil {
		t.Fatal(err)
	}
	finish(bobStore, key)
	sync(admin, adminStore)
	status(old, "done")
}
