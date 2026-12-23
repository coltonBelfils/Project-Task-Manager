package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// AddDependency adds a blocking dependency (taskRef depends on dependsOnRef),
// validating against cycles and parent-child deadlocks across the combined graph.
// Returns the canonical task key and prerequisite key.
func (s *Store) AddDependency(ctx context.Context, projectKey, taskRef, dependsOnRef string, actorRole model.OwnerRole, actorName string) (string, string, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var taskKey, depKey string
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, taskRef)
		if err != nil {
			return err
		}
		dep, err := resolveWritableTaskTx(ctx, tx, projectKey, dependsOnRef)
		if err != nil {
			return err
		}
		taskKey = t.Key
		depKey = dep.Key
		if t.ID == dep.ID {
			return model.NewAppError(model.ErrCodeCycle, fmt.Sprintf("%s cannot depend on itself", t.Key), "")
		}
		for _, x := range []model.Task{t, dep} {
			if err := guardInReview(x, "used as a dependency or given one"); err != nil {
				return err
			}
		}
		if t.Status == model.StatusCancelled {
			// Cycle checks skip cancelled nodes, so an edge added here could close a cycle on reopen (PTM-92).
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("cannot add a dependency to cancelled task %s", t.Key),
				"Reopen it first if it should wait on something.",
			)
		}
		if dep.Status == model.StatusCancelled {
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("cannot depend on cancelled task %s", dep.Key),
				"Reopen the prerequisite task first or choose another dependency.",
			)
		}
		if t.Status == model.StatusDone && dep.Status != model.StatusDone {
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("done task %s cannot depend on unfinished task %s", t.Key, dep.Key),
				fmt.Sprintf("Reopen %s first or complete %s before adding this dependency.", t.Key, dep.Key),
			)
		}

		// Idempotent check if edge already exists.
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM task_dependencies WHERE task_id = ? AND depends_on_id = ?`, t.ID, dep.ID).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			return nil
		}

		if err := validateCombinedGraphTx(ctx, tx, &[2]int64{t.ID, dep.ID}, nil); err != nil {
			return err
		}

		if err := keepUserGatesTx(ctx, tx, actorRole, func() error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO task_dependencies(task_id, depends_on_id, created_at) VALUES (?, ?, ?)
			`, t.ID, dep.ID, nowUTC())
			return err
		}); err != nil {
			return err
		}

		return logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "dep_added", map[string]any{
			"task":       t.Key,
			"depends_on": dep.Key,
		})
	})
	return taskKey, depKey, err
}

// RemoveDependency removes a blocking dependency edge and returns canonical keys.
func (s *Store) RemoveDependency(ctx context.Context, projectKey, taskRef, dependsOnRef string, actorRole model.OwnerRole, actorName string) (string, string, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var taskKey, depKey string
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, taskRef)
		if err != nil {
			return err
		}
		dep, err := resolveTaskTx(ctx, tx, projectKey, dependsOnRef)
		if err != nil {
			return err
		}
		if !dep.Status.IsTerminal() {
			if err := guardUserOwned(dep, actorRole, "bypassed by removing a dependency on it"); err != nil {
				return err
			}
		}
		var affected int64
		if err := keepUserGatesTx(ctx, tx, actorRole, func() error {
			res, err := tx.ExecContext(ctx, `DELETE FROM task_dependencies WHERE task_id = ? AND depends_on_id = ?`, t.ID, dep.ID)
			if err != nil {
				return err
			}
			affected, _ = res.RowsAffected()
			return nil
		}); err != nil {
			return err
		}
		if affected == 0 {
			return notFoundErr(fmt.Sprintf("dependency %s -> %s not found", t.Key, dep.Key))
		}
		taskKey = t.Key
		depKey = dep.Key
		return logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "dep_removed", map[string]any{
			"task":       t.Key,
			"depends_on": dep.Key,
		})
	})
	return taskKey, depKey, err
}

// GetDependencyTree returns either upstream prerequisites ("up") or downstream dependents ("down").
func (s *Store) GetDependencyTree(ctx context.Context, projectKey, ref, direction string) (*model.DepTreeNode, error) {
	dir := strings.ToLower(strings.TrimSpace(direction))
	if dir == "" {
		dir = "up"
	}
	if dir != "up" && dir != "down" {
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid direction %q", direction), "Use 'up' or 'down'.")
	}

	var root *model.DepTreeNode
	err := s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		g, err := loadGraphTx(ctx, tx)
		if err != nil {
			return err
		}
		next := g.depsOf
		if dir == "down" {
			next = g.dependentsOf
		}
		root = g.depTree(t.ID, next, maxDepTreeNodes)
		return nil
	})
	return root, err
}

// maxDepTreeNodes bounds the reply for a very large graph.
const maxDepTreeNodes = 500

// depTree returns the tasks reachable from id over next. Each task is expanded once, where it
// is nearest to id; elsewhere it is a repeated node with only its key and status, because a
// graph has exponentially many paths (PTM-896). A node whose children did not fit in limit
// says how many it omits.
func (g *graphSnapshot) depTree(id int64, next map[int64][]int64, limit int) *model.DepTreeNode {
	node := func(id int64) *model.DepTreeNode {
		lt := g.byID[id]
		return &model.DepTreeNode{
			TaskRef: model.TaskRef{ID: lt.id, Key: lt.key, Title: lt.title, Status: lt.status, OwnerRole: lt.ownerRole,
				Kind: lt.kind, Priority: lt.priority, Difficulty: lt.difficulty},
			NeedsUpdate: lt.needsUpdate,
			Children:    []*model.DepTreeNode{},
		}
	}
	root := node(id)
	seen := map[int64]bool{id: true}
	count := 1
	for queue := []*model.DepTreeNode{root}; len(queue) > 0; queue = queue[1:] {
		n := queue[0]
		for _, cid := range next[n.ID] {
			lt, ok := g.byID[cid]
			switch {
			case !ok:
				continue
			case count >= limit:
				n.Omitted++
				continue
			case seen[cid]:
				n.Children = append(n.Children, &model.DepTreeNode{TaskRef: model.TaskRef{ID: lt.id, Key: lt.key, Status: lt.status}, Repeated: true})
			default:
				seen[cid] = true
				c := node(cid)
				n.Children = append(n.Children, c)
				queue = append(queue, c)
			}
			count++
		}
	}
	return root
}

// AddReference adds a typed, non-blocking reference between two tasks and returns canonical keys and normalized type.
func (s *Store) AddReference(ctx context.Context, projectKey, fromRef, toRef string, relType model.RelationType, note string, actorRole model.OwnerRole, actorName string) (string, string, model.RelationType, error) {
	if relType == "" {
		relType = model.RelRelated
	}
	if !relType.Valid() {
		return "", "", "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid relation type %q", relType), "Valid types: related, see_also, supersedes, informed_by, duplicates, discovered_from.")
	}
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var fromKey, toKey string

	err := s.withTx(ctx, func(tx *Tx) error {
		fromTask, err := resolveWritableTaskTx(ctx, tx, projectKey, fromRef)
		if err != nil {
			return err
		}
		toTask, err := resolveTaskTx(ctx, tx, projectKey, toRef)
		if err != nil {
			return err
		}
		if fromTask.ID == toTask.ID {
			return validationErr(fmt.Sprintf("%s cannot reference itself", fromTask.Key))
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_references(from_task_id, to_task_id, relation_type, note, created_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(from_task_id, to_task_id, relation_type) DO UPDATE SET note = excluded.note
		`, fromTask.ID, toTask.ID, string(relType), strings.TrimSpace(note), nowUTC()); err != nil {
			return err
		}

		fromKey = fromTask.Key
		toKey = toTask.Key
		return logActivityTx(ctx, tx, fromTask.ProjectID, &fromTask.ID, roleStr, nameStr, "ref_added", map[string]any{
			"from": fromTask.Key,
			"to":   toTask.Key,
			"type": relType,
		})
	})
	return fromKey, toKey, relType, err
}

// RemoveReference deletes a reference link between two tasks and returns canonical keys.
func (s *Store) RemoveReference(ctx context.Context, projectKey, fromRef, toRef string, relType model.RelationType, actorRole model.OwnerRole, actorName string) (string, string, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var fromKey, toKey string
	err := s.withTx(ctx, func(tx *Tx) error {
		fromTask, err := resolveWritableTaskTx(ctx, tx, projectKey, fromRef)
		if err != nil {
			return err
		}
		toTask, err := resolveTaskTx(ctx, tx, projectKey, toRef)
		if err != nil {
			return err
		}

		var res sql.Result
		if relType != "" {
			res, err = tx.ExecContext(ctx, `
				DELETE FROM task_references WHERE from_task_id = ? AND to_task_id = ? AND relation_type = ?
			`, fromTask.ID, toTask.ID, string(relType))
		} else {
			res, err = tx.ExecContext(ctx, `
				DELETE FROM task_references WHERE from_task_id = ? AND to_task_id = ?
			`, fromTask.ID, toTask.ID)
		}
		if err != nil {
			return err
		}
		affected, _ := res.RowsAffected()
		if affected == 0 {
			return notFoundErr(fmt.Sprintf("reference %s -> %s not found", fromTask.Key, toTask.Key))
		}
		fromKey = fromTask.Key
		toKey = toTask.Key
		return logActivityTx(ctx, tx, fromTask.ProjectID, &fromTask.ID, roleStr, nameStr, "ref_removed", map[string]any{
			"from": fromTask.Key,
			"to":   toTask.Key,
		})
	})
	return fromKey, toKey, err
}

// GetProjectGraph returns nodes and edges (parent, depends_on, reference) for the Web UI graph view.
// Dependencies and references that cross into another project are kept: the foreign endpoint is
// included as a node with External set so the UI can draw and label it instead of dropping the edge.
func (s *Store) GetProjectGraph(ctx context.Context, projectKey string) (model.GraphData, error) {
	var data model.GraphData
	err := s.withReadTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, projectKey)
		if err != nil {
			return err
		}
		data.ProjectKey = p.Key

		tasks, err := queryTasksTx(ctx, tx, `
			SELECT `+taskSelectCols+taskFromJoins+`
			WHERE t.project_id = ? AND t.rolled_up_into_id IS NULL
			ORDER BY t.sort_order ASC, t.task_num ASC
		`, p.ID)
		if err != nil {
			return err
		}

		rolledUp := map[string]bool{}
		rollRows, err := tx.QueryContext(ctx, `SELECT key FROM tasks WHERE project_id = ? AND rolled_up_into_id IS NOT NULL`, p.ID)
		if err != nil {
			return err
		}
		for rollRows.Next() {
			var k string
			if err := rollRows.Scan(&k); err != nil {
				rollRows.Close()
				return err
			}
			rolledUp[k] = true
		}
		if err := rollRows.Err(); err != nil {
			rollRows.Close()
			return err
		}
		rollRows.Close()

		known := make(map[string]bool, len(tasks))
		data.Edges = []model.GraphEdge{}
		for _, t := range tasks {
			known[t.Key] = true
			if t.ParentKey != "" && !rolledUp[t.ParentKey] {
				data.Edges = append(data.Edges, model.GraphEdge{From: t.ParentKey, To: t.Key, Type: "parent"})
			}
		}

		depRows, err := tx.QueryContext(ctx, `
			SELECT t.key, d.key
			FROM task_dependencies td
			JOIN tasks t ON t.id = td.task_id
			JOIN tasks d ON d.id = td.depends_on_id
			WHERE t.project_id = ? OR d.project_id = ?
			ORDER BY td.task_id, td.depends_on_id
		`, p.ID, p.ID)
		if err != nil {
			return err
		}
		for depRows.Next() {
			var taskKey, depKey string
			if err := depRows.Scan(&taskKey, &depKey); err != nil {
				depRows.Close()
				return err
			}
			if rolledUp[taskKey] || rolledUp[depKey] {
				continue
			}
			// Edge direction for graph readability: prerequisite -> dependent (depKey -> taskKey).
			data.Edges = append(data.Edges, model.GraphEdge{From: depKey, To: taskKey, Type: "depends_on"})
		}
		if err := depRows.Err(); err != nil {
			depRows.Close()
			return err
		}
		depRows.Close()

		refRows, err := tx.QueryContext(ctx, `
			SELECT f.key, t.key, r.relation_type, r.note
			FROM task_references r
			JOIN tasks f ON f.id = r.from_task_id
			JOIN tasks t ON t.id = r.to_task_id
			WHERE f.project_id = ? OR t.project_id = ?
			ORDER BY r.from_task_id, r.to_task_id
		`, p.ID, p.ID)
		if err != nil {
			return err
		}
		for refRows.Next() {
			var fk, tk, rt, note string
			if err := refRows.Scan(&fk, &tk, &rt, &note); err != nil {
				refRows.Close()
				return err
			}
			if rolledUp[fk] || rolledUp[tk] {
				continue
			}
			label := rt
			if note != "" {
				label = rt + ": " + note
			}
			data.Edges = append(data.Edges, model.GraphEdge{From: fk, To: tk, Type: "reference", Note: label})
		}
		if err := refRows.Err(); err != nil {
			refRows.Close()
			return err
		}
		refRows.Close()

		rules, err := queryRulesTx(ctx, tx, `WHERE t.project_id = ? OR w.project_id = ?`, p.ID, p.ID)
		if err != nil {
			return err
		}
		for _, r := range rules {
			if !rolledUp[r.WhenKey] && !rolledUp[r.TargetKey] {
				data.Edges = append(data.Edges, model.GraphEdge{From: r.WhenKey, To: r.TargetKey, Type: "makes_stale", Note: r.Reason})
			}
		}

		// Pull in foreign endpoints of cross-project dependency/reference edges.
		var extKeys []string
		seenExt := map[string]bool{}
		for _, e := range data.Edges {
			for _, k := range []string{e.From, e.To} {
				if !known[k] && !seenExt[k] {
					seenExt[k] = true
					extKeys = append(extKeys, k)
				}
			}
		}
		if len(extKeys) > 0 {
			// Task keys are unique per owner only, so the lookup must stay inside the owner.
			ext, err := queryTasksTx(ctx, tx, `
				SELECT `+taskSelectCols+taskFromJoins+`
				WHERE`+ownedBy+`AND t.key IN (SELECT value FROM json_each(?))
				ORDER BY p.key ASC, t.task_num ASC
			`, tx.userID, jsonList(extKeys))
			if err != nil {
				return err
			}
			tasks = append(tasks, ext...)
		}

		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}
		data.Nodes = make([]model.GraphNode, 0, len(tasks))
		for _, t := range tasks {
			data.Nodes = append(data.Nodes, model.GraphNode{
				ID:            t.ID,
				Key:           t.Key,
				ProjectKey:    t.ProjectKey,
				External:      t.ProjectID != p.ID,
				Title:         t.Title,
				Status:        t.Status,
				Effective:     t.EffectiveState,
				OwnerRole:     t.OwnerRole,
				Kind:          t.Kind,
				Priority:      t.Priority,
				Difficulty:    t.Difficulty,
				IsLeaf:        t.IsLeaf,
				NeedsUpdate:   t.NeedsUpdate,
				ParentKey:     t.ParentKey,
				ChildrenTotal: t.ChildrenTotal,
				ChildrenDone:  t.ChildrenDone,
			})
		}
		return nil
	})
	return data, err
}
