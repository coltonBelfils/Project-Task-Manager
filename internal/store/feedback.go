package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"ptm/internal/model"
)

// feedbackRepeatWindow is how long an identical report about an accepted, still open task only
// raises its count. While the task waits for review, one always does.
const feedbackRepeatWindow = 24 * time.Hour

// AddFeedback stores a report about ptm and files it as a task that waits for review in the
// receiving project: the one with key receiver of the oldest admin who has it. The same report
// from the same user raises the count of the earlier one instead; repeated is then true.
func (s *Store) AddFeedback(ctx context.Context, receiver string, in model.NewFeedback) (fb model.Feedback, repeated bool, err error) {
	if err := normalizeFeedback(&in); err != nil {
		return fb, false, err
	}
	err = s.withTx(ctx, func(tx *Tx) error {
		now := nowUTC()
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT f.id FROM feedback f LEFT JOIN tasks t ON t.id = f.task_id
			WHERE f.user_id = ? AND f.tool = ? AND f.category = ? AND LOWER(f.summary) = LOWER(?)
			  AND (t.id IS NULL OR t.review = 'pending' OR (t.status NOT IN ('done', 'cancelled') AND f.created_at >= ?))
			ORDER BY f.id DESC LIMIT 1`, tx.userID, in.Tool, in.Category, in.Summary,
			time.Now().Add(-feedbackRepeatWindow).UTC().Format(time.RFC3339Nano)).Scan(&id)
		switch {
		case err == nil:
			repeated = true
			_, err = tx.ExecContext(ctx, `UPDATE feedback SET count = count + 1, updated_at = ? WHERE id = ?`, now, id)
		case errors.Is(err, sql.ErrNoRows):
			var res sql.Result
			res, err = tx.ExecContext(ctx, `INSERT INTO feedback(user_id, author_role, author_name, client_name, client_version, project_key,
				category, tool, severity, summary, details, suggestion, example, context, created_at, updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, tx.userID, in.AuthorRole, in.AuthorName, in.ClientName, in.ClientVersion, in.ProjectKey,
				in.Category, in.Tool, in.Severity, in.Summary, in.Details, in.Suggestion, in.Example, string(in.Context), now, now)
			if err == nil {
				id, err = res.LastInsertId()
			}
		}
		if err != nil {
			return err
		}
		if err := fileFeedbackTx(ctx, tx, receiver, now); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT f.id, f.count, COALESCE(CASE WHEN p.owner_id = f.user_id THEN t.key END, '')
			FROM feedback f LEFT JOIN tasks t ON t.id = f.task_id LEFT JOIN projects p ON p.id = t.project_id
			WHERE f.id = ?`, id).Scan(&fb.ID, &fb.Count, &fb.TaskKey)
	})
	return fb, repeated, err
}

// FeedbackToReview lists the reports whose task waits for the user's review, oldest first. An
// admin also gets the ones without a task: those that receiver does not exist for.
func (s *Store) FeedbackToReview(ctx context.Context, receiver string) ([]model.FeedbackReport, error) {
	out := []model.FeedbackReport{}
	read := func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT f.id, COALESCE(t.key, ''), f.count, u.handle, f.author_name, f.client_name, f.client_version,
			f.project_key, f.category, f.tool, f.severity, f.summary, f.details, f.suggestion, f.example, f.context, f.created_at, f.updated_at
			FROM feedback f JOIN users u ON u.id = f.user_id
			LEFT JOIN tasks t ON t.id = f.task_id LEFT JOIN projects p ON p.id = t.project_id
			WHERE (p.owner_id = ? AND t.review = 'pending')
			   OR (t.id IS NULL AND EXISTS (SELECT 1 FROM users me WHERE me.id = ? AND me.is_admin = 1))
			ORDER BY f.id`, tx.userID, tx.userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = out[:0]
		for rows.Next() {
			var r model.FeedbackReport
			var sessionContext string
			if err := rows.Scan(&r.ID, &r.TaskKey, &r.Count, &r.Reporter, &r.AuthorName, &r.ClientName, &r.ClientVersion,
				&r.ProjectKey, &r.Category, &r.Tool, &r.Severity, &r.Summary, &r.Details, &r.Suggestion, &r.Example,
				&sessionContext, &r.CreatedAt, &r.UpdatedAt); err != nil {
				return err
			}
			if sessionContext != "{}" {
				r.Context = json.RawMessage(sessionContext)
			}
			out = append(out, r)
		}
		return rows.Err()
	}
	if err := s.withReadTx(ctx, read); err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(out, func(r model.FeedbackReport) bool { return r.TaskKey == "" }) {
		return out, nil
	}
	err := s.withTx(ctx, func(tx *Tx) error { // the project may exist by now
		if err := fileFeedbackTx(ctx, tx, receiver, nowUTC()); err != nil {
			return err
		}
		return read(tx)
	})
	return out, err
}

// CountFeedbackSince is how many reports the user added at or after since (rate limiting).
func (s *Store) CountFeedbackSince(ctx context.Context, since time.Time) (n int, err error) {
	err = s.withReadTx(ctx, func(tx *Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM feedback WHERE user_id = ? AND created_at >= ?`,
			tx.userID, since.UTC().Format(time.RFC3339Nano)).Scan(&n)
	})
	return n, err
}

// feedbackInbox is the project that receives feedback.
type feedbackInbox struct {
	projectID, ownerID int64
	key                string
	nextNum            int64
}

// feedbackInboxTx finds the project with key receiver of the oldest admin who has it; nil if there
// is none.
func feedbackInboxTx(ctx context.Context, tx *Tx, receiver string) (*feedbackInbox, error) {
	var b feedbackInbox
	err := tx.QueryRowContext(ctx, `SELECT p.id, p.owner_id, p.key, p.next_task_num FROM projects p JOIN users u ON u.id = p.owner_id
		WHERE p.key = ? COLLATE NOCASE AND p.archived = 0 AND u.is_admin = 1 AND u.disabled_at IS NULL
		ORDER BY u.id LIMIT 1`, strings.TrimSpace(receiver)).Scan(&b.projectID, &b.ownerID, &b.key, &b.nextNum)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &b, err
}

// fileTx makes a report a task that waits for review. It is the one place that writes into a
// project of another user.
func (b *feedbackInbox) fileTx(ctx context.Context, tx *Tx, feedbackID int64, in model.NewFeedback, now string) (taskID int64, err error) {
	key := fmt.Sprintf("%s-%d", b.key, b.nextNum)
	if taskID, err = insertNewTaskTx(ctx, tx, b.projectID, b.nextNum, key, nil, feedbackTask(in), now); err != nil {
		return 0, err
	}
	b.nextNum++
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE tasks SET status = 'cancelled', review = 'pending' WHERE id = ?`, []any{taskID}},
		{`UPDATE projects SET next_task_num = ?, updated_at = ? WHERE id = ?`, []any{b.nextNum, now, b.projectID}},
		{`UPDATE feedback SET task_id = ? WHERE id = ?`, []any{taskID, feedbackID}},
	} {
		if _, err := tx.ExecContext(ctx, q.sql, q.args...); err != nil {
			return 0, err
		}
	}
	if err := setTaskTagsTx(ctx, tx, b.projectID, taskID, []string{"feedback", in.Category}); err != nil {
		return 0, err
	}
	return taskID, logActivityTx(ctx, tx, b.projectID, &taskID, in.AuthorRole, in.AuthorName, "feedback_received", map[string]any{"key": key})
}

// fileFeedbackTx makes a task of every report that has none yet, if there is a receiving project.
func fileFeedbackTx(ctx context.Context, tx *Tx, receiver, now string) error {
	box, err := feedbackInboxTx(ctx, tx, receiver)
	if err != nil || box == nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, author_role, author_name, client_name, client_version, project_key, category, tool, severity,
		summary, details, suggestion, example FROM feedback WHERE task_id IS NULL ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type report struct {
		id int64
		in model.NewFeedback
	}
	var open []report
	for rows.Next() {
		var r report
		f := &r.in
		if err := rows.Scan(&r.id, &f.AuthorRole, &f.AuthorName, &f.ClientName, &f.ClientVersion, &f.ProjectKey, &f.Category, &f.Tool, &f.Severity,
			&f.Summary, &f.Details, &f.Suggestion, &f.Example); err != nil {
			return err
		}
		open = append(open, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range open {
		if _, err := box.fileTx(ctx, tx, r.id, r.in, now); err != nil {
			return err
		}
	}
	return nil
}

// feedbackTask is the task a report becomes.
func feedbackTask(in model.NewFeedback) validNewTask {
	kind := model.KindTask
	if in.Category == "bug" {
		kind = model.KindBug
	}
	var parts []string
	add := func(label, text string) {
		if text != "" {
			parts = append(parts, label+text)
		}
	}
	add("", in.Details)
	add("**Suggestion:** ", in.Suggestion)
	add("**Example:** ", in.Example)
	about := []string{in.Category, in.Severity + " severity"}
	for _, s := range []string{in.Tool, strings.TrimSpace(in.ClientName + " " + in.ClientVersion)} {
		if s != "" {
			about = append(about, s)
		}
	}
	if in.ProjectKey != "" {
		about = append(about, "while working in "+in.ProjectKey)
	}
	add("Agent feedback: ", strings.Join(about, ", ")+".")
	return validNewTask{
		title: in.Summary, description: strings.Join(parts, "\n\n"), kind: kind, owner: model.OwnerAgent,
		prio: model.Priority(3 - slices.Index(model.FeedbackSeverities, in.Severity)),
	}
}

// ReviewTask records the user's review of a task in review. An accepted one becomes an ordinary
// todo task; a rejected one stays cancelled, with reason as its resolution. Only the user reviews.
func (s *Store) ReviewTask(ctx context.Context, projectKey, ref string, accept bool, reason string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	role, name := normalizeActor(actorRole, actorName)
	reason = strings.TrimSpace(reason)
	var out model.Task
	err := s.RunInTx(ctx, func(ctx context.Context) error {
		return s.withTx(ctx, func(tx *Tx) error {
			t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
			if err != nil {
				return err
			}
			if t.Review == "" {
				return validationErr(fmt.Sprintf("%s is not waiting for review", t.Key))
			}
			if actorRole != model.OwnerUser {
				return inReviewError(t, "reviewed by an agent alone")
			}
			now := nowUTC()
			action := "feedback_accepted"
			if accept {
				_, err = tx.ExecContext(ctx, `UPDATE tasks SET review = '' WHERE id = ?`, t.ID)
			} else {
				if reason == "" {
					return model.NewAppError(model.ErrCodeValidation, "a rejection needs a reason", "Pass the user's reason as resolution.")
				}
				action = "feedback_rejected"
				_, err = tx.ExecContext(ctx, `UPDATE tasks SET review = '', resolution = ?, completed_at = ?, version = version + 1, updated_at = ? WHERE id = ?`,
					reason, now, now, t.ID)
			}
			if err != nil {
				return err
			}
			if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, role, name, action, map[string]any{"key": t.Key, "reason": reason}); err != nil {
				return err
			}
			if accept {
				if _, err := s.ReopenTask(ctx, t.ProjectKey, t.Key, actorRole, actorName); err != nil {
					return err
				}
			}
			d, err := s.GetTask(ctx, t.ProjectKey, t.Key)
			out = d.Task
			return err
		})
	})
	if err != nil {
		return model.Task{}, err
	}
	return out, nil
}

// guardInReview refuses to use a task that waits for the user's review as if it were work.
func guardInReview(t model.Task, verb string) error {
	if t.Review == "" {
		return nil
	}
	return inReviewError(t, verb)
}

func inReviewError(t model.Task, verb string) error {
	return model.NewAppError(model.ErrCodeGuardrailUserTask,
		fmt.Sprintf("%s is feedback that waits for the user's review and cannot be %s", t.Key, verb),
		fmt.Sprintf("Only the user accepts or rejects it. Record what they said with ptm_resolve {task: %q, approve, resolution, by_user: true}.", t.Key))
}

// normalizeFeedback trims and validates a report, and fills in defaults.
func normalizeFeedback(in *model.NewFeedback) error {
	for _, p := range []*string{&in.AuthorName, &in.ClientName, &in.ClientVersion, &in.ProjectKey, &in.Tool,
		&in.Summary, &in.Details, &in.Suggestion, &in.Example} {
		*p = strings.TrimSpace(*p)
	}
	for _, f := range []struct {
		field, def string
		v          *string
		allowed    []string
	}{
		{"author_role", "agent", &in.AuthorRole, []string{"agent", "user"}},
		{"category", "", &in.Category, model.FeedbackCategories},
		{"severity", "medium", &in.Severity, model.FeedbackSeverities},
	} {
		*f.v = nonEmptyOr(strings.ToLower(strings.TrimSpace(*f.v)), f.def)
		if !slices.Contains(f.allowed, *f.v) {
			msg := fmt.Sprintf("invalid %s %q", f.field, *f.v)
			if *f.v == "" {
				msg = f.field + " is required"
			}
			return model.NewAppError(model.ErrCodeValidation, msg, fmt.Sprintf("Valid %s values: %s.", f.field, strings.Join(f.allowed, ", ")))
		}
	}
	if in.Summary == "" {
		return model.NewAppError(model.ErrCodeValidation, "summary is required", "One sentence: what got in your way, or what you needed.")
	}
	for _, c := range []struct {
		field, v string
		max      int
	}{
		{"summary", in.Summary, model.MaxFeedbackSummary},
		{"details", in.Details, model.MaxFeedbackText},
		{"suggestion", in.Suggestion, model.MaxFeedbackText},
		{"example", in.Example, model.MaxFeedbackText},
		{"tool", in.Tool, model.MaxFeedbackField},
		{"project", in.ProjectKey, model.MaxFeedbackField},
		{"author_name", in.AuthorName, model.MaxFeedbackField},
		{"client_name", in.ClientName, model.MaxFeedbackField},
		{"client_version", in.ClientVersion, model.MaxFeedbackField},
	} {
		if n := utf8.RuneCountInString(c.v); n > c.max {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is too long (%d characters; max %d)", c.field, n, c.max),
				"Keep feedback short and concrete; put the essentials first.")
		}
	}
	if len(in.Context) == 0 {
		in.Context = json.RawMessage(`{}`)
	}
	if len(in.Context) > model.MaxFeedbackContext {
		return validationErr(fmt.Sprintf("context is too large (%d bytes; max %d)", len(in.Context), model.MaxFeedbackContext))
	}
	var obj map[string]any
	if err := json.Unmarshal(in.Context, &obj); err != nil || obj == nil {
		return validationErr("context must be a JSON object")
	}
	return nil
}
