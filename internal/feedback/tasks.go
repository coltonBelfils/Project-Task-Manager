package feedback

import (
	"context"
	"fmt"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// PromoteInput turns one or more feedback entries into a single task in the main database.
type PromoteInput struct {
	IDs        []int64
	ProjectKey string // the project the task goes in
	Title      string // default: the first entry's summary
	ParentRef  string // optional parent task
	ActorRole  model.OwnerRole
	ActorName  string
}

// PromoteResult is the created task and the entries now linked to it.
type PromoteResult struct {
	Task    model.Task `json:"task"`
	Entries []Entry    `json:"feedback"`
}

// Promote creates a task from feedback and links each entry to it (status planned). The two
// databases cannot share a transaction: the task is created first, and if linking fails the
// error names the task so nothing is lost.
func (s *Store) Promote(ctx context.Context, v Viewer, main *store.Store, in PromoteInput) (PromoteResult, error) {
	if len(in.IDs) == 0 {
		return PromoteResult{}, validation("no feedback ids given", "Pass one or more ids from `ptm feedback list`.")
	}
	if strings.TrimSpace(in.ProjectKey) == "" {
		return PromoteResult{}, validation("a project is required", "Pass -p KEY: the project the task belongs in.")
	}
	entries := make([]Entry, 0, len(in.IDs))
	seen := map[int64]bool{}
	for _, id := range in.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		e, err := s.Get(ctx, v, id)
		if err != nil {
			return PromoteResult{}, err
		}
		if e.TaskRef != "" {
			return PromoteResult{}, model.NewAppError(model.ErrCodeConflict,
				fmt.Sprintf("feedback %d is already linked to %s", id, e.TaskRef),
				"Leave it out, or clear the link first with `ptm feedback set-status --task \"\"`.")
		}
		entries = append(entries, e)
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = entries[0].Summary
	}
	task, err := main.CreateTask(ctx, store.CreateTaskInput{
		ProjectKey:                in.ProjectKey,
		ParentRef:                 in.ParentRef,
		Title:                     title,
		Description:               promotedDescription(entries),
		Tags:                      []string{"feedback"},
		DisableAutoDiscoveredFrom: true,
		ActorRole:                 in.ActorRole,
		ActorName:                 in.ActorName,
	})
	if err != nil {
		return PromoteResult{}, err
	}
	planned := "planned"
	out := PromoteResult{Task: task}
	for _, e := range entries {
		linked, err := s.Triage(ctx, v, e.ID, Update{Status: &planned, TaskRef: &task.Key})
		if err != nil {
			return out, fmt.Errorf("created %s but could not link feedback %d to it: %w", task.Key, e.ID, err)
		}
		out.Entries = append(out.Entries, linked)
	}
	return out, nil
}

func promotedDescription(entries []Entry) string {
	var b strings.Builder
	b.WriteString("From agent feedback (`ptm feedback show <id>`):\n")
	for _, e := range entries {
		fmt.Fprintf(&b, "\n### Feedback %d: %s\n", e.ID, e.Summary)
		meta := []string{e.Category, e.Severity}
		if e.Tool != "" {
			meta = append(meta, e.Tool)
		}
		if e.Count > 1 {
			meta = append(meta, fmt.Sprintf("reported %d times", e.Count))
		}
		if e.ClientName != "" {
			meta = append(meta, strings.TrimSpace(e.ClientName+" "+e.ClientVersion))
		}
		fmt.Fprintf(&b, "_%s_\n", strings.Join(meta, " · "))
		if e.Details != "" {
			fmt.Fprintf(&b, "\n%s\n", e.Details)
		}
		if e.Suggestion != "" {
			fmt.Fprintf(&b, "\n**Suggestion:** %s\n", e.Suggestion)
		}
		if e.Example != "" {
			fmt.Fprintf(&b, "\n**Example:** %s\n", e.Example)
		}
	}
	return b.String()
}

// SyncTasks updates planned entries from the tasks they are linked to: a finished task marks
// its feedback done, a cancelled one returns it to acknowledged. Each link is followed in the
// store of the user who made it, since another user can have a task with the same key. Entries
// whose task is gone are left alone. It returns how many changed.
func (s *Store) SyncTasks(ctx context.Context, v Viewer, main *store.Store) (int, error) {
	q := `SELECT id, CASE WHEN task_user_id > 0 THEN task_user_id ELSE user_id END, task_ref FROM feedback WHERE status = 'planned' AND task_ref != ''`
	args := []any{}
	if !v.Admin {
		q += ` AND user_id = ?`
		args = append(args, v.UserID)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	type taskKey struct {
		userID int64
		ref    string
	}
	type link struct {
		id   int64
		task taskKey
	}
	var links []link
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.id, &l.task.userID, &l.task.ref); err != nil {
			_ = rows.Close()
			return 0, err
		}
		links = append(links, l)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	status := map[taskKey]model.Status{}
	changed := 0
	for _, l := range links {
		st, ok := status[l.task]
		if !ok {
			t, err := store.ForUser(main.DB(), l.task.userID).GetTask(ctx, "", l.task.ref)
			if err != nil {
				status[l.task] = ""
				continue
			}
			st = t.Status
			status[l.task] = st
		}
		var next string
		switch st {
		case model.StatusDone:
			next = "done"
		case model.StatusCancelled:
			next = "acknowledged"
		default:
			continue
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE feedback SET status = ?, updated_at = ? WHERE id = ? AND status = 'planned'`,
			next, now(), l.id); err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}
