package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"ptm/internal/model"
)

// NoteInput creates or partially updates a note. Nil fields are left unchanged on update.
type NoteInput struct {
	ProjectKey string
	Title      *string
	Summary    *string // one line, at most MaxNoteSummaryRunes; "" clears it
	Body       *string
	Tags       *[]string
	FileRefs   *[]string
	Pinned     *bool
	// ExpectedUpdatedAt, when set, makes UpdateNote refuse if the note changed since this copy.
	ExpectedUpdatedAt string
}

// NoteFilter selects notes in one project.
type NoteFilter struct {
	ProjectKey      string
	Query           string // case-insensitive substring over title, summary, body and tags
	Tag             string
	PinnedOnly      bool
	IncludeArchived bool
	Limit           int
}

const noteCols = `n.id, p.key, n.title, n.summary, n.body, n.tags, n.file_refs, n.pinned, n.archived, n.author_role, n.created_at, n.updated_at`

func scanNote(sc interface{ Scan(...any) error }) (model.Note, error) {
	var n model.Note
	var tags, refs string
	var pinned, archived int
	if err := sc.Scan(&n.ID, &n.ProjectKey, &n.Title, &n.Summary, &n.Body, &tags, &refs, &pinned, &archived, &n.AuthorRole, &n.CreatedAt, &n.UpdatedAt); err != nil {
		return model.Note{}, err
	}
	_ = json.Unmarshal([]byte(tags), &n.Tags)
	_ = json.Unmarshal([]byte(refs), &n.FileRefs)
	n.Pinned = pinned != 0
	n.Archived = archived != 0
	return n, nil
}

// MaxNoteSummaryRunes caps a note's one-line summary, so a worker packet can list every note
// in about 2 KB (PTM-336).
const MaxNoteSummaryRunes = 160

// noteSummary trims a summary and checks it is one line of at most MaxNoteSummaryRunes.
func noteSummary(s string) (string, error) {
	s = strings.TrimSpace(s)
	if strings.ContainsAny(s, "\r\n") {
		return "", model.NewAppError(model.ErrCodeValidation, "a note summary must be one line", "Put the detail in body.")
	}
	if n := len([]rune(s)); n > MaxNoteSummaryRunes {
		return "", model.NewAppError(model.ErrCodeValidation,
			fmt.Sprintf("a note summary is at most %d characters (got %d)", MaxNoteSummaryRunes, n), "Shorten it; put the detail in body.")
	}
	return s, nil
}

func normalizeNoteTags(tags []string) string {
	clean := make([]string, 0, len(tags))
	seen := map[string]bool{}
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t != "" && !seen[t] {
			seen[t] = true
			clean = append(clean, t)
		}
	}
	b, _ := json.Marshal(clean)
	return string(b)
}

// getNoteTx loads a note that belongs to one of the principal's projects (projectKey optional).
func getNoteTx(ctx context.Context, tx *Tx, projectKey string, id int64) (model.Note, int64, error) {
	q := `SELECT ` + noteCols + `, p.id FROM notes n JOIN projects p ON p.id = n.project_id WHERE n.id = ? AND` + ownedBy
	args := []any{id, tx.userID}
	if strings.TrimSpace(projectKey) != "" {
		proj, err := resolveProjectTx(ctx, tx, projectKey)
		if err != nil {
			return model.Note{}, 0, err
		}
		q += ` AND p.id = ?`
		args = append(args, proj.ID)
	}
	row := tx.QueryRowContext(ctx, q, args...)
	var n model.Note
	var tags, refs string
	var pinned, archived int
	var projectID int64
	err := row.Scan(&n.ID, &n.ProjectKey, &n.Title, &n.Summary, &n.Body, &tags, &refs, &pinned, &archived, &n.AuthorRole, &n.CreatedAt, &n.UpdatedAt, &projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Note{}, 0, model.NewAppError(model.ErrCodeNotFound, fmt.Sprintf("note %d not found", id), "List notes with ptm_note (action: list).")
	}
	if err != nil {
		return model.Note{}, 0, err
	}
	_ = json.Unmarshal([]byte(tags), &n.Tags)
	_ = json.Unmarshal([]byte(refs), &n.FileRefs)
	n.Pinned, n.Archived = pinned != 0, archived != 0
	return n, projectID, nil
}

// AddNote creates a note in a project.
func (s *Store) AddNote(ctx context.Context, in NoteInput, actorRole model.OwnerRole, actorName string) (model.Note, error) {
	if in.Title == nil || strings.TrimSpace(*in.Title) == "" {
		return model.Note{}, model.NewAppError(model.ErrCodeValidation, "a note needs a title", "Give it a short, searchable title.")
	}
	summary := ""
	if in.Summary != nil {
		var err error
		if summary, err = noteSummary(*in.Summary); err != nil {
			return model.Note{}, err
		}
	}
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var id int64
	err := s.withTx(ctx, func(tx *Tx) error {
		proj, err := resolveWritableProjectTx(ctx, tx, in.ProjectKey)
		if err != nil {
			return err
		}
		body, tags, refs, pinned := "", "[]", "[]", 0
		if in.Body != nil {
			body = strings.TrimSpace(*in.Body)
		}
		if in.Tags != nil {
			tags = normalizeNoteTags(*in.Tags)
		}
		if in.FileRefs != nil {
			refs = marshalFileRefs(*in.FileRefs)
		}
		if in.Pinned != nil && *in.Pinned {
			pinned = 1
		}
		now := nowUTC()
		res, err := tx.ExecContext(ctx, `
			INSERT INTO notes(project_id, title, summary, body, tags, file_refs, pinned, user_id, author_role, author_name, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			proj.ID, strings.TrimSpace(*in.Title), summary, body, tags, refs, pinned, tx.userID, roleStr, nameStr, now, now)
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		// A new pinned note is routine and shows in every ptm_next; only edits to existing
		// standing rules are flagged for review (UpdateNote, ArchiveNote).
		return logActivityTx(ctx, tx, proj.ID, nil, roleStr, nameStr, "note_added", map[string]any{"note": id, "title": strings.TrimSpace(*in.Title)})
	})
	if err != nil {
		return model.Note{}, err
	}
	return s.GetNote(ctx, in.ProjectKey, id)
}

// GetNote returns one note.
func (s *Store) GetNote(ctx context.Context, projectKey string, id int64) (model.Note, error) {
	var n model.Note
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		n, _, err = getNoteTx(ctx, tx, projectKey, id)
		return err
	})
	return n, err
}

// checkNoteUnchanged refuses a write made from an older copy of a note; "" skips the check.
func checkNoteUnchanged(n model.Note, expectedUpdatedAt string) error {
	if expectedUpdatedAt == "" || n.UpdatedAt == expectedUpdatedAt {
		return nil
	}
	return model.NewAppError(model.ErrCodeVersionMismatch, fmt.Sprintf("note %d changed since you opened it", n.ID), "Read the latest note and retry.")
}

// UpdateNote applies the non-nil fields of in to a note.
func (s *Store) UpdateNote(ctx context.Context, projectKey string, id int64, in NoteInput, actorRole model.OwnerRole, actorName string) (model.Note, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	err := s.withTx(ctx, func(tx *Tx) error {
		before, projectID, err := getNoteTx(ctx, tx, projectKey, id)
		if err != nil {
			return err
		}
		if err := ensureWritableProjectIDTx(ctx, tx, projectID); err != nil {
			return err
		}
		if err := checkNoteUnchanged(before, in.ExpectedUpdatedAt); err != nil {
			return err
		}
		var sets []string
		var args []any
		if in.Title != nil {
			if strings.TrimSpace(*in.Title) == "" {
				return model.NewAppError(model.ErrCodeValidation, "a note needs a title", "")
			}
			sets, args = append(sets, "title = ?"), append(args, strings.TrimSpace(*in.Title))
		}
		if in.Summary != nil {
			summary, err := noteSummary(*in.Summary)
			if err != nil {
				return err
			}
			sets, args = append(sets, "summary = ?"), append(args, summary)
		}
		if in.Body != nil {
			sets, args = append(sets, "body = ?"), append(args, strings.TrimSpace(*in.Body))
		}
		if in.Tags != nil {
			sets, args = append(sets, "tags = ?"), append(args, normalizeNoteTags(*in.Tags))
		}
		if in.FileRefs != nil {
			sets, args = append(sets, "file_refs = ?"), append(args, marshalFileRefs(*in.FileRefs))
		}
		if in.Pinned != nil {
			v := 0
			if *in.Pinned {
				v = 1
			}
			sets, args = append(sets, "pinned = ?"), append(args, v)
		}
		if len(sets) == 0 {
			return model.NewAppError(model.ErrCodeValidation, "nothing to update", "Pass title, summary, body, tags, file_refs or pinned.")
		}
		sets, args = append(sets, "updated_at = ?"), append(args, nowUTC())
		args = append(args, id)
		if _, err := tx.ExecContext(ctx, `UPDATE notes SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...); err != nil {
			return err
		}
		if err := logActivityTx(ctx, tx, projectID, nil, roleStr, nameStr, "note_updated", map[string]any{"note": id}); err != nil {
			return err
		}
		after, _, err := getNoteTx(ctx, tx, before.ProjectKey, id)
		if err != nil || !(before.Pinned || after.Pinned) {
			return err
		}
		return s.flagAgentChangeTx(ctx, tx, before.ProjectKey, roleStr, nameStr, fmt.Sprintf("pinned note #%d", id),
			noteReviewDetail("Edited a pinned note.", &before, &after))
	})
	if err != nil {
		return model.Note{}, err
	}
	return s.GetNote(ctx, projectKey, id)
}

// ArchiveNote hides a note from listings and context (it stays searchable with IncludeArchived).
func (s *Store) ArchiveNote(ctx context.Context, projectKey string, id int64, actorRole model.OwnerRole, actorName string) (model.Note, error) {
	return s.ArchiveNoteAt(ctx, projectKey, id, "", actorRole, actorName)
}

// ArchiveNoteAt is ArchiveNote, refused if the note changed since the copy updated at expectedUpdatedAt.
func (s *Store) ArchiveNoteAt(ctx context.Context, projectKey string, id int64, expectedUpdatedAt string, actorRole model.OwnerRole, actorName string) (model.Note, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	err := s.withTx(ctx, func(tx *Tx) error {
		before, projectID, err := getNoteTx(ctx, tx, projectKey, id)
		if err != nil {
			return err
		}
		if err := ensureWritableProjectIDTx(ctx, tx, projectID); err != nil {
			return err
		}
		if err := checkNoteUnchanged(before, expectedUpdatedAt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notes SET archived = 1, pinned = 0, updated_at = ? WHERE id = ?`, nowUTC(), id); err != nil {
			return err
		}
		if err := logActivityTx(ctx, tx, projectID, nil, roleStr, nameStr, "note_archived", map[string]any{"note": id}); err != nil {
			return err
		}
		if !before.Pinned {
			return nil
		}
		return s.flagAgentChangeTx(ctx, tx, before.ProjectKey, roleStr, nameStr, fmt.Sprintf("pinned note #%d", id),
			noteReviewDetail("Archived a pinned note (it no longer reaches agents).", &before, nil))
	})
	if err != nil {
		return model.Note{}, err
	}
	return s.GetNote(ctx, projectKey, id)
}

// ListNotes returns a project's notes, pinned first, then most recently updated.
func (s *Store) ListNotes(ctx context.Context, f NoteFilter) ([]model.Note, error) {
	var out []model.Note
	err := s.withReadTx(ctx, func(tx *Tx) error {
		proj, err := resolveProjectTx(ctx, tx, f.ProjectKey)
		if err != nil {
			return err
		}
		var err2 error
		out, err2 = listNotesTx(ctx, tx, proj.ID, f)
		return err2
	})
	return out, err
}

func listNotesTx(ctx context.Context, tx *Tx, projectID int64, f NoteFilter) ([]model.Note, error) {
	where := []string{"n.project_id = ?", ownedBy}
	args := []any{projectID, tx.userID}
	if !f.IncludeArchived {
		where = append(where, "n.archived = 0")
	}
	if f.PinnedOnly {
		where = append(where, "n.pinned = 1")
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + escapeLike(strings.ToLower(q)) + "%"
		where = append(where, `(LOWER(n.title) LIKE ? ESCAPE '\' OR LOWER(n.summary) LIKE ? ESCAPE '\' OR LOWER(n.body) LIKE ? ESCAPE '\' OR LOWER(n.tags) LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like, like)
	}
	if tag := strings.ToLower(strings.TrimSpace(f.Tag)); tag != "" {
		where = append(where, `EXISTS (SELECT 1 FROM json_each(n.tags) WHERE json_each.value = ?)`)
		args = append(args, tag)
	}
	q := `SELECT ` + noteCols + ` FROM notes n JOIN projects p ON p.id = n.project_id WHERE ` +
		strings.Join(where, " AND ") + ` ORDER BY n.pinned DESC, n.updated_at DESC, n.id DESC`
	if f.Limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", f.Limit)
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Note{}
	for rows.Next() {
		n, err := scanNote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// RelevantNotes returns the notes an agent should see when working on t: pinned notes plus
// notes that share a tag or a file path with the task.
func (s *Store) RelevantNotes(ctx context.Context, t model.Task) ([]model.Note, error) {
	var out []model.Note
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		out, err = relevantNotesTx(ctx, tx, t.ProjectID, t.Tags, t.FileRefs)
		return err
	})
	return out, err
}

func relevantNotesTx(ctx context.Context, tx *Tx, projectID int64, tags, fileRefs []string) ([]model.Note, error) {
	relevant, _, err := partitionNotesTx(ctx, tx, projectID, tags, fileRefs)
	return relevant, err
}

// partitionNotesTx splits a project's active notes into those relevant to a task (pinned, or
// sharing a tag or file) and the rest, each in ListNotes order.
func partitionNotesTx(ctx context.Context, tx *Tx, projectID int64, tags, fileRefs []string) (relevant, other []model.Note, err error) {
	all, err := listNotesTx(ctx, tx, projectID, NoteFilter{})
	if err != nil {
		return nil, nil, err
	}
	tagSet := map[string]bool{}
	for _, t := range tags {
		tagSet[strings.ToLower(strings.TrimSpace(t))] = true
	}
	out := []model.Note{}
	for _, n := range all {
		match := n.Pinned || refsOverlap(n.FileRefs, fileRefs)
		for _, t := range n.Tags {
			if tagSet[t] {
				match = true
			}
		}
		if match {
			out = append(out, n)
		} else {
			other = append(other, n)
		}
	}
	return out, other, nil
}

// NoteOverlapsTask reports whether a note shares a tag or a file path with a task, the
// task-specific half of RelevantNotes (pinned notes match there regardless).
func NoteOverlapsTask(n model.Note, tags, fileRefs []string) bool {
	if refsOverlap(n.FileRefs, fileRefs) {
		return true
	}
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		for _, nt := range n.Tags {
			if nt == t {
				return true
			}
		}
	}
	return false
}

// fileRefPath reduces a file ref ("internal/a.go:Foo", "./web/js/#L3") to a clean path, or ""
// when it is not a path (a bare symbol, URL or glob).
func fileRefPath(ref string) string {
	p := strings.TrimSpace(ref)
	if p == "" || strings.Contains(p, "://") || strings.ContainsAny(p, "*?[") {
		return ""
	}
	if i := strings.Index(p, ":"); i > 0 {
		p = p[:i]
	}
	if i := strings.Index(p, "#"); i > 0 {
		p = p[:i]
	}
	if !strings.ContainsAny(p, "/.") {
		return ""
	}
	return strings.TrimSuffix(path.Clean(strings.ReplaceAll(p, "\\", "/")), "/")
}

// refsOverlap reports whether two file-ref lists touch the same file, or one names a
// directory that contains a file the other names.
func refsOverlap(a, b []string) bool {
	exact, dir := classifyRefsOverlap(a, b)
	return exact || dir
}

// classifyRefsOverlap distinguishes exact file matches from directory-prefix matches.
func classifyRefsOverlap(a, b []string) (exact, dir bool) {
	for _, x := range a {
		px := fileRefPath(x)
		if px == "" || px == "." {
			continue
		}
		for _, y := range b {
			py := fileRefPath(y)
			if py == "" || py == "." {
				continue
			}
			if px == py {
				return true, false
			}
			if strings.HasPrefix(py, px+"/") || strings.HasPrefix(px, py+"/") {
				dir = true
			}
		}
	}
	return false, dir
}

// Hub files: a file referenced by at least hubMinTasks tasks that are also at least
// hubMinShare of the project's tasks with file refs (SPECIFICATION.md, PLAN.md, the agent
// guide). Nearly every task touches one, so sharing it says little about whether another
// task's plan is stale (feedback #18).
const (
	hubMinTasks = 10
	hubMinShare = 0.08
)

// hubFilesTx returns the paths among refs that are hub files in the project.
func hubFilesTx(ctx context.Context, tx *Tx, projectID int64, refs []string) (map[string]bool, error) {
	want := map[string]int{}
	for _, r := range refs {
		if p := fileRefPath(r); p != "" && p != "." {
			want[p] = 0
		}
	}
	if len(want) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT file_refs FROM tasks WHERE project_id = ? AND file_refs != '[]'`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	total := 0
	for rows.Next() {
		var refsJSON string
		if err := rows.Scan(&refsJSON); err != nil {
			return nil, err
		}
		var other []string
		_ = json.Unmarshal([]byte(refsJSON), &other)
		total++
		seen := map[string]bool{}
		for _, r := range other {
			p := fileRefPath(r)
			if _, ok := want[p]; ok && !seen[p] {
				seen[p] = true
				want[p]++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	hubs := map[string]bool{}
	for p, n := range want {
		if n >= hubMinTasks && float64(n) >= hubMinShare*float64(total) {
			hubs[p] = true
		}
	}
	return hubs, nil
}

// possiblyStaleTx lists open, not-yet-flagged tasks in t's project (other than t and its
// ancestors and descendants) whose file_refs overlap t's. Exact-file matches (up to 10) are
// separated from directory-prefix matches (up to 5) so broad directory refs cannot crowd out
// exact file hits. Hub files (see hubFilesTx) do not count as overlap; they are returned so
// the reply can say they were skipped.
func possiblyStaleTx(ctx context.Context, tx *Tx, t model.Task) (exact, dirs []model.TaskRef, skippedHubs []string, err error) {
	if len(t.FileRefs) == 0 {
		return nil, nil, nil, nil
	}
	hubs, err := hubFilesTx(ctx, tx, t.ProjectID, t.FileRefs)
	if err != nil {
		return nil, nil, nil, err
	}
	refs := make([]string, 0, len(t.FileRefs))
	for _, r := range t.FileRefs {
		if p := fileRefPath(r); hubs[p] {
			skippedHubs = append(skippedHubs, p)
			continue
		}
		refs = append(refs, r)
	}
	if len(refs) == 0 {
		return nil, nil, skippedHubs, nil
	}
	skip := map[int64]bool{t.ID: true}
	anc, err := ancestorIDsTx(ctx, tx, t.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	desc, err := getDescendantIDsTx(ctx, tx, t.ID, true)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, id := range append(anc, desc...) {
		skip[id] = true
	}
	// Tasks planned after this one was started already know about the work (feedback #18:
	// an agent's own ptm_add from the same turn was listed). No start event: no cutoff.
	var startedAt string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(created_at), '') FROM activity_log WHERE task_id = ? AND action = 'task_started'`, t.ID).Scan(&startedAt); err != nil {
		return nil, nil, nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, key, title, status, owner_role, kind, priority, difficulty, file_refs
		FROM tasks
		WHERE project_id = ? AND status IN ('todo', 'in_progress', 'blocked')
		  AND needs_update = 0 AND file_refs != '[]'
		  AND (? = '' OR created_at <= ?)
		ORDER BY task_num`, t.ProjectID, startedAt, startedAt)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r model.TaskRef
		var refsJSON string
		if err := rows.Scan(&r.ID, &r.Key, &r.Title, &r.Status, &r.OwnerRole, &r.Kind, &r.Priority, &r.Difficulty, &refsJSON); err != nil {
			return nil, nil, nil, err
		}
		if skip[r.ID] {
			continue
		}
		var other []string
		_ = json.Unmarshal([]byte(refsJSON), &other)
		isExact, isDir := classifyRefsOverlap(refs, other)
		switch {
		case isExact && len(exact) < 10:
			exact = append(exact, r)
		case !isExact && isDir && len(dirs) < 5:
			dirs = append(dirs, r)
		}
		if len(exact) == 10 && len(dirs) == 5 {
			break
		}
	}
	return exact, dirs, skippedHubs, rows.Err()
}

// LogCompletedTask records work that was done without a planned task: it creates the task
// and completes it in one transaction, with the same guardrails as CompleteTask.
func (s *Store) LogCompletedTask(ctx context.Context, in CreateTaskInput, resolution string) (model.CompleteResult, error) {
	if strings.TrimSpace(resolution) == "" {
		return model.CompleteResult{}, model.NewAppError(model.ErrCodeValidation, "a resolution is required when logging completed work",
			"Say what was done and where, so later sessions can rely on it.")
	}
	var res model.CompleteResult
	err := s.RunInTx(ctx, func(ctx context.Context) error {
		t, err := s.CreateTask(ctx, in)
		if err != nil {
			return err
		}
		res, err = s.CompleteTask(ctx, "", t.Key, resolution, false, false, false, in.ActorRole, in.ActorName)
		return err
	})
	return res, err
}
