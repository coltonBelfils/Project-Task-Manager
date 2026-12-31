package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

func boolp(b bool) *bool          { return &b }
func strsp(v ...string) *[]string { return &v }
func noteTitles(ns []model.Note) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = n.Title
	}
	return out
}

func TestNotesCRUD(t *testing.T) {
	s, ctx := setupProject(t)
	n, err := s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("Tests use t.TempDir()"), Body: strp("Never the real DB."),
		Tags: strsp("Testing", "testing"), FileRefs: strsp("internal/store/"), Pinned: boolp(true)}, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	if n.ID == 0 || n.ProjectKey != "RV" || !n.Pinned || len(n.Tags) != 1 || n.Tags[0] != "testing" {
		t.Fatalf("unexpected note: %+v", n)
	}
	if _, err := s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("  ")}, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("empty title: want validation, got %v", err)
	}
	other, _ := s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("Release steps"), Body: strp("make install")}, agent, "")

	up, err := s.UpdateNote(ctx, "RV", n.ID, NoteInput{Body: strp("Never ~/.local/share/ptm/ptm.db.")}, agent, "")
	if err != nil || up.Body != "Never ~/.local/share/ptm/ptm.db." || up.Title != n.Title {
		t.Fatalf("update: %+v %v", up, err)
	}

	all, _ := s.ListNotes(ctx, NoteFilter{ProjectKey: "RV"})
	if len(all) != 2 || all[0].ID != n.ID {
		t.Fatalf("pinned note should list first: %v", noteTitles(all))
	}
	if hits, _ := s.ListNotes(ctx, NoteFilter{ProjectKey: "RV", Query: "INSTALL"}); len(hits) != 1 || hits[0].ID != other.ID {
		t.Fatalf("query: %v", noteTitles(hits))
	}
	if hits, _ := s.ListNotes(ctx, NoteFilter{ProjectKey: "RV", Tag: "testing"}); len(hits) != 1 {
		t.Fatalf("tag filter: %v", noteTitles(hits))
	}

	if _, err := s.ArchiveNote(ctx, "RV", n.ID, agent, ""); err != nil {
		t.Fatal(err)
	}
	if live, _ := s.ListNotes(ctx, NoteFilter{ProjectKey: "RV"}); len(live) != 1 {
		t.Fatalf("archived note still listed: %v", noteTitles(live))
	}
	if withArch, _ := s.ListNotes(ctx, NoteFilter{ProjectKey: "RV", IncludeArchived: true}); len(withArch) != 2 {
		t.Fatalf("include archived: %v", noteTitles(withArch))
	}
	if _, err := s.GetNote(ctx, "RV", 9999); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("missing note: %v", err)
	}
}

func TestNoteSummary(t *testing.T) {
	s, ctx := setupProject(t)
	n, err := s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("Release"), Summary: strp("  make install, then restart  "), Body: strp("Details.")}, agent, "")
	if err != nil || n.Summary != "make install, then restart" {
		t.Fatalf("add: %+v %v", n, err)
	}
	if hits, _ := s.ListNotes(ctx, NoteFilter{ProjectKey: "RV", Query: "RESTART"}); len(hits) != 1 {
		t.Fatalf("query should match the summary: %v", noteTitles(hits))
	}
	long := strings.Repeat("é", MaxNoteSummaryRunes+1)
	if _, err := s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("x"), Summary: &long}, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("long summary: want validation, got %v", err)
	}
	if _, err := s.UpdateNote(ctx, "RV", n.ID, NoteInput{Summary: strp("two\nlines")}, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("multi-line summary: want validation, got %v", err)
	}
	fits := strings.Repeat("é", MaxNoteSummaryRunes)
	if up, err := s.UpdateNote(ctx, "RV", n.ID, NoteInput{Summary: &fits}, agent, ""); err != nil || up.Summary != fits || up.Body != "Details." {
		t.Fatalf("update to the limit: %+v %v", up, err)
	}
	if up, err := s.UpdateNote(ctx, "RV", n.ID, NoteInput{Summary: strp("")}, agent, ""); err != nil || up.Summary != "" {
		t.Fatalf("clear: %+v %v", up, err)
	}
}

func TestNotesAreOwnerIsolated(t *testing.T) {
	ctx := context.Background()
	_, alice, bob := twoOwners(t)
	for _, st := range []*Store{alice, bob} {
		if _, err := st.CreateProject(ctx, CreateProjectInput{Key: "SAME", Name: "same"}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := alice.AddNote(ctx, NoteInput{ProjectKey: "SAME", Title: strp("alice secret")}, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bob.GetNote(ctx, "", n.ID); !isNotFound(err) {
		t.Fatalf("bob read alice's note: %v", err)
	}
	if _, err := bob.UpdateNote(ctx, "", n.ID, NoteInput{Title: strp("x")}, agent, ""); !isNotFound(err) {
		t.Fatalf("bob updated alice's note: %v", err)
	}
	if _, err := bob.ArchiveNote(ctx, "", n.ID, agent, ""); !isNotFound(err) {
		t.Fatalf("bob archived alice's note: %v", err)
	}
	if list, _ := bob.ListNotes(ctx, NoteFilter{ProjectKey: "SAME"}); len(list) != 0 {
		t.Fatalf("bob listed alice's notes: %v", noteTitles(list))
	}
}

func TestRelevantNotesInContextAndNext(t *testing.T) {
	s, ctx := setupProject(t)
	s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("Pinned rule"), Pinned: boolp(true)}, agent, "")
	s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("Parser gotcha"), FileRefs: strsp("internal/parser")}, agent, "")
	s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("UI tag note"), Tags: strsp("ui")}, agent, "")
	s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("Unrelated")}, agent, "")

	tk := add(t, s, ctx, CreateTaskInput{Title: "Fix parse", FileRefs: []string{"internal/parser/lex.go:Next"}, Tags: []string{"UI"}})
	d, err := s.GetContext(ctx, "RV", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, n := range d.Notes {
		got[n.Title] = true
	}
	if !got["Pinned rule"] || !got["Parser gotcha"] || !got["UI tag note"] || got["Unrelated"] {
		t.Fatalf("context notes: %v", noteTitles(d.Notes))
	}

	rep, err := s.GetNext(ctx, "rv", false, 5)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summary == nil || rep.Summary.Key != "RV" || rep.ProjectKey != "RV" || len(rep.Notes) != 1 || rep.Notes[0].Title != "Pinned rule" {
		t.Fatalf("next summary/notes: %+v notes=%v", rep.Summary, noteTitles(rep.Notes))
	}
}

func TestLogCompletedTask(t *testing.T) {
	s, ctx := setupProject(t) // project has no root_path
	parent := add(t, s, ctx, CreateTaskInput{Title: "Epic"})
	res, err := s.LogCompletedTask(ctx, CreateTaskInput{ProjectKey: "RV", ParentRef: parent.Key, Title: "Fix typo in README",
		FileRefs: []string{"README.md"}, ActorRole: agent}, "Fixed the install path typo.")
	if err != nil {
		t.Fatal(err)
	}
	if res.Task.Status != model.StatusDone || res.Task.Resolution != "Fixed the install path typo." || len(res.MissingFileRefs) != 0 {
		t.Fatalf("logged task: %+v", res)
	}
	if got := status(t, s, ctx, parent.Key).Status; got != model.StatusDone {
		t.Fatalf("only child logged done; parent should auto-complete, got %s", got)
	}
	if _, err := s.LogCompletedTask(ctx, CreateTaskInput{ProjectKey: "RV", Title: "No resolution", ActorRole: agent}, " "); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("missing resolution: %v", err)
	}
	if _, err := s.LogCompletedTask(ctx, CreateTaskInput{ProjectKey: "RV", Title: "User chore", OwnerRole: user, ActorRole: agent}, "done"); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("agent logging user work: %v", err)
	}
	// Nothing from the failed calls was left behind.
	if list, _ := s.ListTasks(ctx, ListTasksFilter{ProjectKey: "RV"}); len(list) != 2 {
		t.Fatalf("failed log calls left tasks behind: %d tasks", len(list))
	}
}

func TestCompleteReportsPossiblyStale(t *testing.T) {
	s, ctx := setupProject(t)
	work := add(t, s, ctx, CreateTaskInput{Title: "Rework lexer", FileRefs: []string{"internal/a.go:Foo"}})
	overlap := add(t, s, ctx, CreateTaskInput{Title: "Extend lexer", FileRefs: []string{"internal/a.go"}})
	dir := add(t, s, ctx, CreateTaskInput{Title: "Refactor internal", FileRefs: []string{"internal/"}})
	add(t, s, ctx, CreateTaskInput{Title: "Other file", FileRefs: []string{"internal/b.go"}})
	done := add(t, s, ctx, CreateTaskInput{Title: "Old", FileRefs: []string{"internal/a.go"}})
	if _, err := s.CompleteTask(ctx, "", done.Key, "", false, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	res, err := s.CompleteTask(ctx, "", work.Key, "done", false, false, false, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.PossiblyStale) != 1 || res.PossiblyStale[0].Key != overlap.Key {
		t.Fatalf("possibly_stale = %+v, want only %s", res.PossiblyStale, overlap.Key)
	}
	if len(res.PossiblyStaleDirs) != 1 || res.PossiblyStaleDirs[0].Key != dir.Key {
		t.Fatalf("possibly_stale_dirs = %+v, want only %s", res.PossiblyStaleDirs, dir.Key)
	}

	// Many broad directory-prefix tasks must not crowd out an exact-file match.
	for range 15 {
		add(t, s, ctx, CreateTaskInput{Title: "Broad tests task", FileRefs: []string{"tests/"}})
	}
	exactLater := add(t, s, ctx, CreateTaskInput{Title: "Exact foo test", FileRefs: []string{"tests/foo_test.go"}})
	doneTest := add(t, s, ctx, CreateTaskInput{Title: "Update foo test", FileRefs: []string{"tests/foo_test.go"}})
	res2, err := s.CompleteTask(ctx, "", doneTest.Key, "done", false, false, false, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.PossiblyStale) != 1 || res2.PossiblyStale[0].Key != exactLater.Key {
		t.Fatalf("exact match crowded out: possibly_stale = %+v", res2.PossiblyStale)
	}
	if len(res2.PossiblyStaleDirs) != 5 {
		t.Fatalf("possibly_stale_dirs len = %d, want 5", len(res2.PossiblyStaleDirs))
	}
}

func TestLintStaleReady(t *testing.T) {
	s, ctx := setupProject(t)
	old := add(t, s, ctx, CreateTaskInput{Title: "Old idea"})
	fresh := add(t, s, ctx, CreateTaskInput{Title: "Fresh idea"})
	past := time.Now().UTC().Add(-StaleReadyAfter - 24*time.Hour).Format(time.RFC3339Nano)
	if _, err := s.DB().Exec(`UPDATE tasks SET updated_at = ? WHERE key = ?`, past, old.Key); err != nil {
		t.Fatal(err)
	}
	issues, err := s.Lint(ctx, "RV", false)
	if err != nil {
		t.Fatal(err)
	}
	var flagged []string
	for _, is := range issues {
		if is.Code == "STALE_READY" {
			flagged = append(flagged, is.TaskKey)
		}
	}
	if len(flagged) != 1 || flagged[0] != old.Key {
		t.Fatalf("STALE_READY on %v, want only %s (not %s)", flagged, old.Key, fresh.Key)
	}
}

// A web editor passes the updated_at it opened, so it never overwrites a newer change (PTM-881).
func TestNoteWritesRefuseAStaleCopy(t *testing.T) {
	s, ctx := setupProject(t)
	n, err := s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("Release"), Body: strp("one")}, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	newer, err := s.UpdateNote(ctx, "RV", n.ID, NoteInput{Body: strp("two"), ExpectedUpdatedAt: n.UpdatedAt}, agent, "")
	if err != nil {
		t.Fatalf("update from the current copy: %v", err)
	}
	if _, err := s.UpdateNote(ctx, "RV", n.ID, NoteInput{Body: strp("mine"), ExpectedUpdatedAt: n.UpdatedAt}, agent, ""); appCode(err) != model.ErrCodeVersionMismatch {
		t.Fatalf("stale update: want version mismatch, got %v", err)
	}
	if _, err := s.ArchiveNoteAt(ctx, "RV", n.ID, n.UpdatedAt, agent, ""); appCode(err) != model.ErrCodeVersionMismatch {
		t.Fatalf("stale archive: want version mismatch, got %v", err)
	}
	if got, _ := s.GetNote(ctx, "RV", n.ID); got.Body != "two" || got.Archived {
		t.Fatalf("a refused write changed the note: %+v", got)
	}
	archived, err := s.ArchiveNoteAt(ctx, "RV", n.ID, newer.UpdatedAt, agent, "")
	if err != nil || !archived.Archived {
		t.Fatalf("archive from the current copy: %+v %v", archived, err)
	}
	if _, err := s.RestoreNoteAt(ctx, "RV", n.ID, n.UpdatedAt, agent, ""); appCode(err) != model.ErrCodeVersionMismatch {
		t.Fatalf("stale restore: want version mismatch, got %v", err)
	}
	if got, err := s.RestoreNoteAt(ctx, "RV", n.ID, archived.UpdatedAt, agent, ""); err != nil || got.Archived || got.Body != "two" {
		t.Fatalf("restore: %+v %v", got, err)
	}
	if list, _ := s.ListNotes(ctx, NoteFilter{ProjectKey: "RV"}); len(list) != 1 {
		t.Fatalf("a restored note is not listed: %+v", list)
	}
}

func TestGlobalNotesCRUDGuardrailsAndIsolation(t *testing.T) {
	ctx := context.Background()
	_, alice, bob := twoOwners(t)
	if _, err := alice.CreateProject(ctx, CreateProjectInput{Key: "AL", Name: "Alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.CreateProject(ctx, CreateProjectInput{Key: "BO", Name: "Bob"}); err != nil {
		t.Fatal(err)
	}
	leadAud := model.NoteAudienceLead
	// Agents cannot write global notes without by_user.
	if _, err := alice.AddNote(ctx, NoteInput{Global: true, Title: strp("Std"), Audience: &leadAud}, agent, ""); appCode(err) != model.ErrCodeForbidden {
		t.Fatalf("agent add global: want forbidden, got %v", err)
	}
	// Global and project are mutually exclusive.
	if _, err := alice.AddNote(ctx, NoteInput{Global: true, ProjectKey: "AL", Title: strp("Both"), ByUser: true}, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("global+project: want validation, got %v", err)
	}
	// Invalid audience rejected.
	badAud := model.NoteAudience("bogus")
	if _, err := alice.AddNote(ctx, NoteInput{Global: true, Title: strp("Bad"), Audience: &badAud, ByUser: true}, user, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("bad audience: want validation, got %v", err)
	}

	g, err := alice.AddNote(ctx, NoteInput{Global: true, Title: strp("Global lead"), Body: strp("lead-body"), Audience: &leadAud, Pinned: boolp(true)}, user, "alice")
	if err != nil || !g.Global || g.ProjectKey != "" || g.Audience != model.NoteAudienceLead || !g.Pinned {
		t.Fatalf("add global: %+v %v", g, err)
	}
	// Agent cannot update, archive, or restore global note without by_user.
	if _, err := alice.UpdateNote(ctx, "", g.ID, NoteInput{Body: strp("hack")}, agent, ""); appCode(err) != model.ErrCodeForbidden {
		t.Fatalf("agent update global: want forbidden, got %v", err)
	}
	if _, err := alice.ArchiveNote(ctx, "", g.ID, agent, ""); appCode(err) != model.ErrCodeForbidden {
		t.Fatalf("agent archive global: want forbidden, got %v", err)
	}
	// Update with project scope must not match a global note.
	if _, err := alice.UpdateNote(ctx, "AL", g.ID, NoteInput{Body: strp("x")}, user, "alice"); !isNotFound(err) {
		t.Fatalf("project-scoped update on global note: want not found, got %v", err)
	}
	// Owner isolation: Bob cannot read, list, update, or mute Alice's global note.
	if _, err := bob.GetNote(ctx, "", g.ID); !isNotFound(err) {
		t.Fatalf("bob read alice global note: %v", err)
	}
	if _, err := bob.UpdateNote(ctx, "", g.ID, NoteInput{Body: strp("x")}, user, "bob"); !isNotFound(err) {
		t.Fatalf("bob update alice global note: %v", err)
	}
	if _, err := bob.SetProjectNoteMute(ctx, "BO", g.ID, true, true, user, "bob"); !isNotFound(err) {
		t.Fatalf("bob mute alice global note: %v", err)
	}
	if list, _ := bob.ListNotes(ctx, NoteFilter{GlobalOnly: true}); len(list) != 0 {
		t.Fatalf("bob listed alice global note: %v", noteTitles(list))
	}

	// Archive and restore with by_user.
	arch, err := alice.ArchiveNoteWithOpts(ctx, "", g.ID, g.UpdatedAt, true, agent, "helper")
	if err != nil || !arch.Archived || arch.Pinned {
		t.Fatalf("archive global: %+v %v", arch, err)
	}
	if _, err := alice.RestoreNoteWithOpts(ctx, "", g.ID, arch.UpdatedAt, false, agent, "helper"); appCode(err) != model.ErrCodeForbidden {
		t.Fatalf("agent restore global: want forbidden, got %v", err)
	}
	rest, err := alice.RestoreNoteWithOpts(ctx, "", g.ID, arch.UpdatedAt, true, agent, "helper")
	if err != nil || rest.Archived {
		t.Fatalf("restore global: %+v %v", rest, err)
	}
}

func TestBuiltinNotesSeedUpgradeCustomizeResetAndMute(t *testing.T) {
	s, ctx := setupProject(t)
	if err := s.EnsureBuiltinNotes(ctx); err != nil {
		t.Fatal(err)
	}
	globals, err := s.ListNotes(ctx, NoteFilter{GlobalOnly: true})
	if err != nil || len(globals) < 3 {
		t.Fatalf("expected seeded built-ins, got %+v (%v)", noteTitles(globals), err)
	}
	var craft model.Note
	for _, n := range globals {
		if n.BuiltinKey == "engineering-craft" {
			craft = n
		}
	}
	if craft.ID == 0 || !craft.Pinned || craft.Customized || craft.Audience != model.NoteAudienceLead {
		t.Fatalf("unexpected craft builtin: %+v", craft)
	}

	// Uncustomized built-in refreshes on EnsureBuiltinNotes.
	if _, err := s.DB().Exec(`UPDATE notes SET body = 'old default' WHERE id = ?`, craft.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureBuiltinNotes(ctx); err != nil {
		t.Fatal(err)
	}
	refreshed, _ := s.GetNote(ctx, "", craft.ID)
	if refreshed.Body == "old default" || refreshed.Customized {
		t.Fatalf("uncustomized built-in did not upgrade: %+v", refreshed)
	}

	// Editing marks customized = true; EnsureBuiltinNotes preserves it.
	edited, err := s.UpdateNote(ctx, "", craft.ID, NoteInput{Body: strp("my custom posture")}, user, "u")
	if err != nil || !edited.Customized || edited.Body != "my custom posture" {
		t.Fatalf("edit builtin: %+v %v", edited, err)
	}
	if err := s.EnsureBuiltinNotes(ctx); err != nil {
		t.Fatal(err)
	}
	stillCustom, _ := s.GetNote(ctx, "", craft.ID)
	if stillCustom.Body != "my custom posture" || !stillCustom.Customized {
		t.Fatalf("customized built-in was overwritten: %+v", stillCustom)
	}

	// Reset restores canonical default and clears customized.
	if _, err := s.ResetBuiltinNote(ctx, craft.ID, false, agent, ""); appCode(err) != model.ErrCodeForbidden {
		t.Fatalf("agent reset builtin: want forbidden, got %v", err)
	}
	reset, err := s.ResetBuiltinNote(ctx, craft.ID, true, agent, "helper")
	if err != nil || reset.Customized || reset.Body == "my custom posture" || !reset.Pinned {
		t.Fatalf("reset builtin: %+v %v", reset, err)
	}

	// Non-builtin note cannot be reset.
	projNote, _ := s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("Local")}, agent, "")
	if _, err := s.ResetBuiltinNote(ctx, projNote.ID, true, user, "u"); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("reset project note: want validation, got %v", err)
	}

	// GetNext returns lead + all pinned notes (not worker or review).
	next, err := s.GetNext(ctx, "RV", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	titles := noteTitles(next.Notes)
	if len(titles) != 1 || titles[0] != "Engineering Craft & Ownership" {
		t.Fatalf("GetNext single project notes = %v, want only Engineering Craft & Ownership", titles)
	}
	nextAll, err := s.GetNext(ctx, "", true, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(nextAll.Notes) != 1 || nextAll.Notes[0].Title != "Engineering Craft & Ownership" {
		t.Fatalf("GetNext all_projects notes = %v, want only Engineering Craft & Ownership", noteTitles(nextAll.Notes))
	}

	// Muting a pinned global note as an agent raises a non-blocking review task and hides it from GetNext.
	muted, err := s.SetProjectNoteMute(ctx, "RV", craft.ID, true, false, agent, "bot")
	if err != nil || !muted.Muted {
		t.Fatalf("mute: %+v %v", muted, err)
	}
	listed, err := s.ListNotes(ctx, NoteFilter{GlobalOnly: true, ProjectKey: "RV"})
	if err != nil {
		t.Fatal(err)
	}
	var sawMuted bool
	for _, n := range listed {
		if n.ID == craft.ID {
			sawMuted = n.Muted
		}
	}
	if !sawMuted {
		t.Fatalf("expected GlobalOnly list with ProjectKey to mark muted=true")
	}
	nextAfterMute, _ := s.GetNext(ctx, "RV", false, 10)
	if len(nextAfterMute.Notes) != 0 {
		t.Fatalf("muted note still in GetNext: %v", noteTitles(nextAfterMute.Notes))
	}
	tasks, _ := s.ListTasks(ctx, ListTasksFilter{ProjectKey: "RV", OwnerRole: func() *model.OwnerRole { r := user; return &r }()})
	if len(tasks) != 1 || !strings.Contains(tasks[0].Title, "muted in RV") {
		t.Fatalf("expected agent mute review task, got %+v", tasks)
	}
	// Unmuting brings it back.
	if _, err := s.SetProjectNoteMute(ctx, "RV", craft.ID, false, false, agent, "bot"); err != nil {
		t.Fatal(err)
	}
	nextAfterUnmute, _ := s.GetNext(ctx, "RV", false, 10)
	if len(nextAfterUnmute.Notes) != 1 {
		t.Fatalf("unmuted note missing from GetNext: %v", noteTitles(nextAfterUnmute.Notes))
	}
	// Project notes cannot be muted.
	if _, err := s.SetProjectNoteMute(ctx, "RV", projNote.ID, true, true, user, "u"); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("mute project note: want validation, got %v", err)
	}
}
