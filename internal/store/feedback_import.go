package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"

	"ptm/internal/model"
)

// oldFeedback is a report in the database that feedback had of its own until PTM-936.
type oldFeedback struct {
	model.NewFeedback
	id, userID, linkedBy  int64 // linkedBy is whose task taskRef names
	count                 int
	status, taskRef, note string
	duplicateOf           sql.NullInt64
	context               string
	createdAt, updatedAt  string
}

// ImportFeedback copies the reports in the old feedback database at path into this one, once: it
// does nothing when that has happened, when there is no such file, or while the receiving project
// does not exist. A report keeps the task it was linked to. One without a task gets one: waiting
// for review if the report was open, closed with the same outcome if it was not. The file stays.
func (s *Store) ImportFeedback(ctx context.Context, path, receiver string) (imported int, err error) {
	var done bool
	seen := func(tx *Tx) error {
		return tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM feedback_import)`).Scan(&done)
	}
	if err := s.withReadTx(ctx, seen); err != nil || done {
		return 0, err
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	old, err := readOldFeedback(ctx, path)
	if err != nil {
		return 0, fmt.Errorf("read the old feedback database %s: %w", path, err)
	}
	err = s.withTx(ctx, func(tx *Tx) error {
		if err := seen(tx); err != nil || done { // another server was faster
			return err
		}
		now := nowUTC()
		box, err := feedbackInboxTx(ctx, tx, receiver)
		if err != nil || box == nil {
			return err
		}
		if err := importFeedbackTx(ctx, tx, box, old, now); err != nil {
			return err
		}
		imported = len(old)
		_, err = tx.ExecContext(ctx, `INSERT INTO feedback_import(id, entries, imported_at) VALUES (1, ?, ?)`, imported, now)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("import the old feedback database: %w", err)
	}
	return imported, nil
}

func importFeedbackTx(ctx context.Context, tx *Tx, box *feedbackInbox, old []oldFeedback, now string) error {
	byID := map[int64]oldFeedback{}
	newID, taskOf := map[int64]int64{}, map[int64]int64{}
	link := func(o oldFeedback, taskID int64) error {
		taskOf[o.id] = taskID
		_, err := tx.ExecContext(ctx, `UPDATE feedback SET task_id = ? WHERE id = ?`, taskID, newID[o.id])
		return err
	}
	for _, o := range old {
		byID[o.id] = o
		// A reporter whose account is gone is stood in for by the project's owner.
		res, err := tx.ExecContext(ctx, `INSERT INTO feedback(user_id, author_role, author_name, client_name, client_version, project_key,
			category, tool, severity, summary, details, suggestion, example, context, count, created_at, updated_at)
			VALUES (COALESCE((SELECT id FROM users WHERE id = ?), ?),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			o.userID, box.ownerID, o.AuthorRole, o.AuthorName, o.ClientName, o.ClientVersion, o.ProjectKey,
			o.Category, o.Tool, o.Severity, o.Summary, o.Details, o.Suggestion, o.Example, o.context, o.count, o.createdAt, o.updatedAt)
		if err != nil {
			return err
		}
		if newID[o.id], err = res.LastInsertId(); err != nil {
			return err
		}
		if o.taskRef == "" {
			continue
		}
		var taskID int64
		err = tx.QueryRowContext(ctx, `SELECT t.id FROM tasks t JOIN projects p ON p.id = t.project_id
			WHERE p.owner_id = ? AND t.key = ? COLLATE NOCASE`, o.linkedBy, o.taskRef).Scan(&taskID)
		if errors.Is(err, sql.ErrNoRows) {
			continue // the task was deleted
		}
		if err != nil {
			return err
		}
		if err := link(o, taskID); err != nil {
			return err
		}
	}

	// original follows duplicate_of to a report that is not a duplicate itself.
	original := func(o oldFeedback) int64 {
		for range old {
			next, ok := byID[o.duplicateOf.Int64]
			if o.status != "duplicate" || !ok {
				break
			}
			o = next
		}
		return o.id
	}
	for _, duplicates := range []bool{false, true} { // originals first, so that they have a task
		for _, o := range old {
			if (o.status == "duplicate") != duplicates || taskOf[o.id] != 0 {
				continue
			}
			taskID := taskOf[original(o)]
			if taskID == 0 {
				var err error
				if taskID, err = box.fileTx(ctx, tx, newID[o.id], o.NewFeedback, now); err != nil {
					return err
				}
				if err := closeImportedTx(ctx, tx, taskID, o); err != nil {
					return err
				}
			}
			if err := link(o, taskID); err != nil {
				return err
			}
		}
	}
	for _, o := range old {
		if o.note == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_comments(task_id, author_user_id, author_role, author_name, body, created_at)
			VALUES (?, ?, 'user', '', ?, ?)`, taskOf[o.id], box.ownerID, fmt.Sprintf("Note on the feedback %q: %s", o.Summary, o.note), o.updatedAt); err != nil {
			return err
		}
	}
	return nil
}

// closeImportedTx gives the new task of a report that was closed its outcome.
func closeImportedTx(ctx context.Context, tx *Tx, taskID int64, o oldFeedback) error {
	status := model.StatusCancelled
	switch o.status {
	case "done":
		status = model.StatusDone
	case "wont_fix", "duplicate":
	default:
		return nil // still open: it waits for review
	}
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET status = ?, review = '', resolution = ?, completed_at = ? WHERE id = ?`,
		string(status), cmp.Or(o.note, "Feedback that was closed as "+o.status+"."), o.updatedAt, taskID)
	return err
}

func readOldFeedback(ctx context.Context, path string) (out []oldFeedback, err error) {
	conn, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String()+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var known bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info('feedback') WHERE name = 'task_user_id')`).Scan(&known); err != nil {
		return nil, err
	}
	linkedBy := "user_id" // before the column, a link was taken to be the reporter's
	if known {
		linkedBy = "CASE WHEN task_user_id > 0 THEN task_user_id ELSE user_id END"
	}
	rows, err := conn.QueryContext(ctx, `SELECT id, user_id, `+linkedBy+`, author_role, author_name, client_name, client_version, project_key,
		category, tool, severity, summary, details, suggestion, example, context, status, count, task_ref, duplicate_of, triage_note, created_at, updated_at
		FROM feedback ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var o oldFeedback
		if err := rows.Scan(&o.id, &o.userID, &o.linkedBy, &o.AuthorRole, &o.AuthorName, &o.ClientName, &o.ClientVersion, &o.ProjectKey,
			&o.Category, &o.Tool, &o.Severity, &o.Summary, &o.Details, &o.Suggestion, &o.Example, &o.context, &o.status, &o.count, &o.taskRef,
			&o.duplicateOf, &o.note, &o.createdAt, &o.updatedAt); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}
