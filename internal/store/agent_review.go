package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// AgentChangeReviewTag marks the for:user tasks that ask the user to review an agent's change
// to a pinned note or a team setting.
const AgentChangeReviewTag = "agent-change-review"

const reviewBodyLimit = 2000

// flagAgentChangeTx asks the user to review a change an agent made to something that steers
// every future session (a pinned note, a team setting). It never blocks the change (user,
// 2026-12-10, PTM-289): it opens a non-blocking for:user task, or comments on the open one for
// the same subject, so the change shows in the user's queue until they resolve it.
func (s *Store) flagAgentChangeTx(ctx context.Context, tx *Tx, projectKey, role, name, subject, detail string) error {
	if role != string(model.OwnerAgent) {
		return nil
	}
	if a := AgentFrom(ctx); a != "" {
		name = a
	}
	who := "an agent"
	if name != "" {
		who = "agent " + name
	}
	title := "Review agent change: " + subject
	detail = fmt.Sprintf("Changed by %s at %s.\n\n%s", who, nowUTC(), detail)
	ctx = context.WithValue(ctx, sharedTxKey{}, tx)

	var key string
	err := tx.QueryRowContext(ctx, `
		SELECT t.project_key || '-' || t.task_num FROM (
			SELECT p.key AS project_key, tk.task_num, tk.id FROM tasks tk JOIN projects p ON p.id = tk.project_id
			WHERE p.owner_id = ? AND p.key = ? AND tk.title = ? AND tk.owner_role = 'user' AND tk.status IN ('todo', 'in_progress', 'blocked')
			ORDER BY tk.id DESC LIMIT 1) t`, tx.userID, projectKey, title).Scan(&key)
	switch {
	case err == nil:
		_, err = s.AddComment(ctx, projectKey, key, "Changed again.\n\n"+detail, model.OwnerAgent, name)
		return err
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	prio := model.Priority(1)
	_, err = s.CreateTask(ctx, CreateTaskInput{
		ProjectKey: projectKey,
		Title:      title,
		Description: detail + "\n\nNothing was blocked: the change is already live. " +
			"If it is right, resolve this task (ptm_resolve {by_user: true}). If not, say what to change back.",
		Kind:                      model.KindTask,
		OwnerRole:                 model.OwnerUser,
		Priority:                  &prio,
		Tags:                      []string{AgentChangeReviewTag},
		DisableAutoDiscoveredFrom: true,
		ActorRole:                 model.OwnerAgent,
		ActorName:                 name,
	})
	return err
}

// noteReviewDetail describes a pinned note change for the review task.
func noteReviewDetail(action string, before, after *model.Note) string {
	var b strings.Builder
	b.WriteString(action + "\n")
	show := func(label string, n *model.Note) {
		if n == nil {
			return
		}
		state := ""
		if !n.Pinned {
			state = " (not pinned)"
		}
		if n.Archived {
			state = " (archived)"
		}
		fmt.Fprintf(&b, "\n**%s%s:** %s\n", label, state, n.Title)
		if n.Summary != "" {
			fmt.Fprintf(&b, "\n_Summary:_ %s\n", n.Summary)
		}
		fmt.Fprintf(&b, "\n%s\n", clip(n.Body, reviewBodyLimit))
	}
	show("Before", before)
	show("After", after)
	return b.String()
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return clipBytes(s, n) + "…"
}
