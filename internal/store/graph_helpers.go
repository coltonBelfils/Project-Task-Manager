package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"ptm/internal/model"
)

type lightTask struct {
	id          int64
	key         string
	title       string
	status      model.Status
	ownerRole   model.OwnerRole
	kind        model.Kind
	priority    model.Priority
	difficulty  model.Difficulty
	parentID    *int64
	needsUpdate bool
	resolution  string
}

func loadAllTasksLightTx(ctx context.Context, tx *sql.Tx) (map[int64]lightTask, map[int64][]int64, map[int64][]int64, map[int64][]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, key, title, status, owner_role, kind, priority, difficulty, parent_id, needs_update, resolution
		FROM tasks
	`)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	defer rows.Close()

	byID := make(map[int64]lightTask)
	childrenOf := make(map[int64][]int64)
	for rows.Next() {
		var lt lightTask
		var parentID sql.NullInt64
		var nu int
		var st, own, knd, diff string
		var prio int
		if err := rows.Scan(&lt.id, &lt.key, &lt.title, &st, &own, &knd, &prio, &diff, &parentID, &nu, &lt.resolution); err != nil {
			return nil, nil, nil, nil, err
		}
		lt.status = model.Status(st)
		lt.ownerRole = model.OwnerRole(own)
		lt.kind = model.Kind(knd)
		lt.priority = model.Priority(prio)
		lt.difficulty = model.Difficulty(diff)
		lt.needsUpdate = nu != 0
		if parentID.Valid {
			v := parentID.Int64
			lt.parentID = &v
			childrenOf[v] = append(childrenOf[v], lt.id)
		}
		byID[lt.id] = lt
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, nil, err
	}

	depsOf := make(map[int64][]int64)       // task_id -> []depends_on_id
	dependentsOf := make(map[int64][]int64) // depends_on_id -> []task_id
	depRows, err := tx.QueryContext(ctx, `SELECT task_id, depends_on_id FROM task_dependencies`)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	defer depRows.Close()
	for depRows.Next() {
		var tid, did int64
		if err := depRows.Scan(&tid, &did); err != nil {
			return nil, nil, nil, nil, err
		}
		depsOf[tid] = append(depsOf[tid], did)
		dependentsOf[did] = append(dependentsOf[did], tid)
	}
	if err := depRows.Err(); err != nil {
		return nil, nil, nil, nil, err
	}

	return byID, childrenOf, depsOf, dependentsOf, nil
}

// computeEffectiveStatesTx populates IsLeaf, ChildrenTotal/Done/Open, BlockingDeps,
// EffectiveState, and UnblocksCount for every task in the slice.
func computeEffectiveStatesTx(ctx context.Context, tx *sql.Tx, tasks []model.Task) error {
	if len(tasks) == 0 {
		return nil
	}
	byID, childrenOf, depsOf, dependentsOf, err := loadAllTasksLightTx(ctx, tx)
	if err != nil {
		return err
	}

	// Precompute non-cancelled subtree counts per task.
	for i := range tasks {
		t := &tasks[i]
		var total, done, open int
		for _, cid := range childrenOf[t.ID] {
			c := byID[cid]
			if c.status == model.StatusCancelled {
				continue
			}
			total++
			if c.status == model.StatusDone {
				done++
			} else {
				open++
			}
		}
		t.ChildrenTotal = total
		t.ChildrenDone = done
		t.ChildrenOpen = open
		t.IsLeaf = total == 0

		// Collect blocking dependencies from self + ancestors, plus any externally blocked ancestor.
		var blockers []model.TaskRef
		seenBlocker := make(map[int64]struct{})
		extBlocked := t.Status == model.StatusBlocked

		// Walk self -> root.
		curID := t.ID
		depth := 0
		for curID != 0 {
			cur, ok := byID[curID]
			if !ok {
				break
			}
			if depth > 0 && cur.status == model.StatusBlocked {
				extBlocked = true
			}
			for _, depID := range depsOf[curID] {
				dep, ok := byID[depID]
				if !ok || dep.status == model.StatusDone {
					continue
				}
				if _, dup := seenBlocker[depID]; dup {
					continue
				}
				seenBlocker[depID] = struct{}{}
				ref := model.TaskRef{
					ID:         dep.id,
					Key:        dep.key,
					Title:      dep.title,
					Status:     dep.status,
					OwnerRole:  dep.ownerRole,
					Kind:       dep.kind,
					Priority:   dep.priority,
					Difficulty: dep.difficulty,
					Inherited:  depth > 0,
				}
				if depth > 0 {
					ref.ViaKey = cur.key
				}
				blockers = append(blockers, ref)
			}
			if cur.parentID == nil {
				break
			}
			curID = *cur.parentID
			depth++
		}
		t.BlockingDeps = blockers

		// Compute effective state.
		switch {
		case t.Status == model.StatusCancelled:
			t.EffectiveState = model.EffectiveCancelled
		case t.Status == model.StatusDone:
			t.EffectiveState = model.EffectiveDone
		case t.NeedsUpdate:
			t.EffectiveState = model.EffectiveNeedsUpdate
		case !t.IsLeaf:
			if extBlocked {
				t.EffectiveState = model.EffectiveBlockedExternal
			} else if len(blockers) > 0 {
				t.EffectiveState = model.EffectiveBlockedByDeps
			} else if t.Status == model.StatusInProgress {
				t.EffectiveState = model.EffectiveInProgress
			} else {
				t.EffectiveState = model.EffectiveComposite
			}
		case extBlocked:
			t.EffectiveState = model.EffectiveBlockedExternal
		case len(blockers) > 0:
			t.EffectiveState = model.EffectiveBlockedByDeps
		case t.Status == model.StatusInProgress:
			t.EffectiveState = model.EffectiveInProgress
		default:
			t.EffectiveState = model.EffectiveReady
		}

		// Compute UnblocksCount: transitive non-terminal tasks waiting on t (via dependents,
		// inherited down to descendants of dependents, plus ancestor completion cascade).
		if !t.Status.IsTerminal() {
			t.UnblocksCount = countTransitiveUnblocked(t.ID, byID, childrenOf, dependentsOf)
		}
	}
	return nil
}

func countTransitiveUnblocked(startID int64, byID map[int64]lightTask, childrenOf, dependentsOf map[int64][]int64) int {
	visited := make(map[int64]bool)
	queue := []int64{}

	enqueueSubtree := func(root int64) {
		subQ := []int64{root}
		for len(subQ) > 0 {
			cur := subQ[0]
			subQ = subQ[1:]
			if visited[cur] {
				continue
			}
			lt, ok := byID[cur]
			if !ok || lt.status.IsTerminal() {
				continue
			}
			visited[cur] = true
			queue = append(queue, cur)
			for _, cid := range childrenOf[cur] {
				subQ = append(subQ, cid)
			}
		}
	}

	// Direct dependents of startID (and their open descendants).
	for _, dep := range dependentsOf[startID] {
		enqueueSubtree(dep)
	}

	// BFS along downstream dependency edges.
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nxt := range dependentsOf[cur] {
			enqueueSubtree(nxt)
		}
	}

	delete(visited, startID)
	return len(visited)
}

// validateCombinedGraphTx checks that adding (proposedTaskID depends_on proposedDepID) or reparenting
// (proposedChildID -> proposedParentID) introduces no cycles or parent-child deadlocks in the combined
// waits-for graph:
//   - For every parent/child (p, c): p waits on c (p -> c)
//   - For every dependency (u depends_on v) and every x in {u} U descendants(u): x waits on v (x -> v)
func validateCombinedGraphTx(ctx context.Context, tx *sql.Tx, proposedDep *[2]int64, proposedReparent *[2]int64) error {
	byID, childrenOf, depsOf, _, err := loadAllTasksLightTx(ctx, tx)
	if err != nil {
		return err
	}

	// Apply proposed reparenting in memory if testing MoveTask.
	if proposedReparent != nil {
		childID := proposedReparent[0]
		newParentID := proposedReparent[1]
		if childID == newParentID {
			return model.NewAppError(model.ErrCodeCycle, "a task cannot be its own parent", "")
		}
		// Rebuild parent/children maps cleanly.
		lt := byID[childID]
		if lt.parentID != nil {
			oldPID := *lt.parentID
			filtered := childrenOf[oldPID][:0]
			for _, c := range childrenOf[oldPID] {
				if c != childID {
					filtered = append(filtered, c)
				}
			}
			childrenOf[oldPID] = filtered
		}
		if newParentID > 0 {
			lt.parentID = &newParentID
			childrenOf[newParentID] = append(childrenOf[newParentID], childID)
		} else {
			lt.parentID = nil
		}
		byID[childID] = lt
	}

	// Check parent-child tree cycle first (in case of reparent).
	for id := range byID {
		seen := make(map[int64]bool)
		cur := id
		for {
			lt, ok := byID[cur]
			if !ok || lt.parentID == nil {
				break
			}
			if seen[cur] {
				return model.NewAppError(model.ErrCodeCycle, "reparenting would create a parent-child cycle", "")
			}
			seen[cur] = true
			cur = *lt.parentID
		}
	}

	// Apply proposed dependency in memory.
	if proposedDep != nil {
		taskID := proposedDep[0]
		depID := proposedDep[1]
		if taskID == depID {
			return model.NewAppError(model.ErrCodeCycle, "a task cannot depend on itself", "")
		}
		// Reject child depending on ancestor (deadlock) or ancestor depending on descendant (redundant/deadlock).
		if isAncestorInMap(depID, taskID, byID) {
			return model.NewAppError(
				model.ErrCodeCycle,
				fmt.Sprintf("deadlock: %s cannot depend on its ancestor %s", byID[taskID].key, byID[depID].key),
				"A parent task already waits on its children to finish.",
			)
		}
		if isAncestorInMap(taskID, depID, byID) {
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("%s already waits on its descendant %s", byID[taskID].key, byID[depID].key),
				"Subtasks already gate parent completion; no explicit dependency is needed.",
			)
		}
		depsOf[taskID] = append(depsOf[taskID], depID)
	}

	// Build waits-for adjacency graph among all non-cancelled tasks.
	adj := make(map[int64][]int64, len(byID))
	addEdge := func(from, to int64) {
		adj[from] = append(adj[from], to)
	}

	// Parent -> Child edges.
	for pid, cids := range childrenOf {
		if byID[pid].status == model.StatusCancelled {
			continue
		}
		for _, cid := range cids {
			if byID[cid].status != model.StatusCancelled {
				addEdge(pid, cid)
			}
		}
	}

	// Dependency edges: u depends on v => {u} U descendants(u) -> v.
	for u, vs := range depsOf {
		if byID[u].status == model.StatusCancelled {
			continue
		}
		sub := collectSubtreeIDs(u, childrenOf)
		for _, v := range vs {
			if byID[v].status == model.StatusCancelled {
				continue
			}
			for _, x := range sub {
				if byID[x].status != model.StatusCancelled {
					addEdge(x, v)
				}
			}
		}
	}

	// Standard 3-color DFS cycle detection across waits-for graph.
	color := make(map[int64]uint8, len(byID)) // 0=unvisited, 1=visiting, 2=done
	parentTrace := make(map[int64]int64)
	var cycle []string

	var dfs func(int64) bool
	dfs = func(u int64) bool {
		color[u] = 1
		for _, v := range adj[u] {
			if color[v] == 1 {
				// Reconstruct cycle path.
				var keys []string
				keys = append(keys, byID[v].key)
				cur := u
				var rev []string
				for cur != v && cur != 0 {
					rev = append(rev, byID[cur].key)
					cur = parentTrace[cur]
				}
				for i := len(rev) - 1; i >= 0; i-- {
					keys = append(keys, rev[i])
				}
				keys = append(keys, byID[v].key)
				cycle = keys
				return true
			}
			if color[v] == 0 {
				parentTrace[v] = u
				if dfs(v) {
					return true
				}
			}
		}
		color[u] = 2
		return false
	}

	for id := range byID {
		if byID[id].status == model.StatusCancelled {
			continue
		}
		if color[id] == 0 {
			if dfs(id) {
				return model.NewAppError(
					model.ErrCodeCycle,
					fmt.Sprintf("dependency cycle detected: %s", strings.Join(cycle, " -> ")),
					"Remove or reverse one of the dependencies or parent links in the cycle.",
				)
			}
		}
	}
	return nil
}

func isAncestorInMap(candidateAncestor, node int64, byID map[int64]lightTask) bool {
	cur := node
	for {
		lt, ok := byID[cur]
		if !ok || lt.parentID == nil {
			return false
		}
		if *lt.parentID == candidateAncestor {
			return true
		}
		cur = *lt.parentID
	}
}

func collectSubtreeIDs(root int64, childrenOf map[int64][]int64) []int64 {
	var out []int64
	q := []int64{root}
	seen := make(map[int64]bool)
	for len(q) > 0 {
		cur := q[0]
		q = q[1:]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		out = append(out, cur)
		q = append(q, childrenOf[cur]...)
	}
	return out
}
