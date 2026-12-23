package store

import (
	"context"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// userGates is how the open for:user tasks stand in the graph: which work waits for each of
// them, and which of them wait for something an agent has to do first.
type userGates struct {
	waits  map[[2]int64]bool // {open agent task, open for:user task it waits for}
	hidden map[int64]bool    // open for:user tasks kept out of the user's queue by agent work
	asked  map[int64]bool    // open for:user tasks
}

// keepUserQueueTx is keepUserGatesTx for a change that puts new tasks under parents. Only an
// open for:user task among those and their ancestors can be hidden by it (PTM-965), so without
// one the graph is not loaded.
func keepUserQueueTx(ctx context.Context, tx *Tx, actorRole model.OwnerRole, parents []int64, change func() error) error {
	if actorRole == model.OwnerUser || len(parents) == 0 {
		return change()
	}
	var asked bool
	if err := tx.QueryRowContext(ctx, `
		WITH RECURSIVE up(id) AS (
			SELECT value FROM json_each(?)
			UNION SELECT t.parent_id FROM tasks t JOIN up ON t.id = up.id WHERE t.parent_id IS NOT NULL
		)
		SELECT EXISTS (SELECT 1 FROM tasks t JOIN up ON t.id = up.id
			WHERE t.owner_role = 'user' AND t.status NOT IN ('done', 'cancelled'))`, idList(parents)).Scan(&asked); err != nil {
		return err
	}
	if !asked {
		return change()
	}
	return keepUserGatesTx(ctx, tx, actorRole, change)
}

// keepUserGatesTx makes a change to the graph and refuses it, when an agent makes it, if it
// lets work go ahead without an open for:user task it waited for, or takes such a task out of
// the user's queue by putting agent work in front of it (PTM-893). The caller's transaction
// must roll back on the error.
func keepUserGatesTx(ctx context.Context, tx *Tx, actorRole model.OwnerRole, change func() error) error {
	if actorRole == model.OwnerUser {
		return change()
	}
	before, err := userGatesTx(ctx, tx)
	if err != nil {
		return err
	}
	if err := change(); err != nil {
		return err
	}
	after, err := userGatesTx(ctx, tx)
	if err != nil {
		return err
	}
	g, err := loadGraphTx(ctx, tx)
	if err != nil {
		return err
	}
	byID := g.byID
	var dropped *[2]int64 // the lowest ids, so the message does not vary
	for w := range before.waits {
		if after.waits[w] || byID[w[0]].status.IsTerminal() {
			continue
		}
		if dropped == nil || w[0] < dropped[0] || (w[0] == dropped[0] && w[1] < dropped[1]) {
			dropped = &w
		}
	}
	if dropped != nil {
		return model.NewAppError(model.ErrCodeGuardrailUserTask,
			fmt.Sprintf("%s waits for %s, which only the user can answer, and this change would let it go ahead without the answer", byID[dropped[0]].key, byID[dropped[1]].key),
			fmt.Sprintf("Ask the user. If the work really does not need %s, they can make this change.", byID[dropped[1]].key))
	}
	var hidden int64
	for id := range after.hidden {
		if before.asked[id] && !before.hidden[id] && (hidden == 0 || id < hidden) {
			hidden = id
		}
	}
	if hidden != 0 {
		return model.NewAppError(model.ErrCodeGuardrailUserTask,
			fmt.Sprintf("this change would take %s, which waits for the user, out of their queue until other work is done", byID[hidden].key),
			"Put the dependency on, or the subtask under, the work that needs it instead. If the question can only be answered later, tell the user; they can make this change.")
	}
	return nil
}

func userGatesTx(ctx context.Context, tx *Tx) (userGates, error) {
	g := userGates{waits: map[[2]int64]bool{}, hidden: map[int64]bool{}, asked: map[int64]bool{}}
	graph, err := loadGraphTx(ctx, tx)
	if err != nil {
		return g, err
	}
	byID, childrenOf, depsOf := graph.byID, graph.childrenOf, graph.depsOf
	open := func(id int64) bool { t, ok := byID[id]; return ok && !t.status.IsTerminal() }

	// Open for:user tasks at or below a prerequisite: it is not done before they are.
	userTasks := map[int64][]int64{}
	var below func(id int64) []int64
	below = func(id int64) []int64 {
		if got, ok := userTasks[id]; ok {
			return got
		}
		userTasks[id] = nil // never loop on a corrupt cycle
		var out []int64
		if open(id) && byID[id].ownerRole == model.OwnerUser {
			out = append(out, id)
		}
		for _, c := range childrenOf[id] {
			out = append(out, below(c)...)
		}
		userTasks[id] = out
		return out
	}

	for id, t := range byID {
		if !open(id) {
			continue
		}
		if t.ownerRole == model.OwnerUser {
			g.asked[id] = true
			// Open subtasks go before their parent. While one of them is the user's, they still
			// have something to answer.
			agents, users := false, false
			for _, c := range childrenOf[id] {
				if open(c) {
					users = users || byID[c].ownerRole == model.OwnerUser
					agents = agents || byID[c].ownerRole != model.OwnerUser
				}
			}
			if agents && !users {
				g.hidden[id] = true
			}
		}
		// A task waits for its own prerequisites and its ancestors'.
		for cur, depth := t, 0; depth <= len(byID); depth++ {
			if depth > 0 && cur.status == model.StatusBlocked && t.ownerRole == model.OwnerUser {
				g.hidden[id] = true
			}
			for _, dep := range depsOf[cur.id] {
				if !open(dep) {
					continue
				}
				if t.ownerRole == model.OwnerUser {
					if byID[dep].ownerRole != model.OwnerUser {
						g.hidden[id] = true
					}
					continue
				}
				for _, u := range below(dep) {
					g.waits[[2]int64{id, u}] = true
				}
			}
			if cur.parentID == nil {
				break
			}
			next, ok := byID[*cur.parentID]
			if !ok {
				break
			}
			cur = next
		}
	}
	return g, nil
}

const userTaskEdited = "user_task_edited"

// recordUserTaskEditTx keeps the text an agent replaced on an open for:user task, as a comment
// and in the activity log, so the user can see that the question they answer was changed.
func recordUserTaskEditTx(ctx context.Context, tx *Tx, before, after model.Task, role, name string) error {
	if before.OwnerRole != model.OwnerUser || before.Status.IsTerminal() || role != string(model.OwnerAgent) {
		return nil
	}
	var old strings.Builder
	for _, f := range []struct{ label, was, is string }{
		{"Title", before.Title, after.Title},
		{"Description", before.Description, after.Description},
		{"Acceptance criteria", before.AcceptanceCriteria, after.AcceptanceCriteria},
	} {
		if f.was == f.is {
			continue
		}
		was := f.was
		if was == "" {
			was = "(empty)"
		}
		fmt.Fprintf(&old, "\n\n**%s before:**\n\n%s", f.label, was)
	}
	if old.Len() == 0 {
		return nil
	}
	if a := AgentFrom(ctx); a != "" {
		name = a
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO task_comments(task_id, author_user_id, author_role, author_name, body, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, before.ID, tx.userID, role, name, "An agent changed the text of this task."+old.String(), nowUTC()); err != nil {
		return err
	}
	return logActivityTx(ctx, tx, before.ProjectID, &before.ID, role, name, userTaskEdited, map[string]any{"key": before.Key})
}

// loadUserTaskEditsTx fills EditedBy and EditedAt of the items an agent changed.
func loadUserTaskEditsTx(ctx context.Context, tx *Tx, items []model.UserQueueItem) error {
	at := make(map[int64]int, len(items))
	ids := make([]int64, len(items))
	for i := range items {
		at[items[i].ID], ids[i] = i, items[i].ID
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT task_id, actor_name, created_at FROM activity_log
		WHERE action = ? AND task_id IN (SELECT value FROM json_each(?)) ORDER BY id`, userTaskEdited, idList(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var by, when string
		if err := rows.Scan(&id, &by, &when); err != nil {
			return err
		}
		if by == "" {
			by = "an agent"
		}
		items[at[id]].EditedBy, items[at[id]].EditedAt = by, when
	}
	return rows.Err()
}
