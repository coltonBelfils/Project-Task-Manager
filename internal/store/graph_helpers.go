package store

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"math/bits"
	"slices"
	"sort"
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
}

// graphSnapshot is a user's task graph as one transaction read it. It is shared by everything
// that asks for it (loadGraphTx) and never changes; setParent and addDependency work on a
// clone.
type graphSnapshot struct {
	byID         map[int64]lightTask
	childrenOf   map[int64][]int64 // parent id -> child ids
	depsOf       map[int64][]int64 // task id -> the ids it depends on
	dependentsOf map[int64][]int64 // task id -> the ids that depend on it
}

// clone returns a copy that can be changed through setParent and addDependency.
func (g *graphSnapshot) clone() *graphSnapshot {
	return &graphSnapshot{byID: maps.Clone(g.byID), childrenOf: maps.Clone(g.childrenOf),
		depsOf: maps.Clone(g.depsOf), dependentsOf: maps.Clone(g.dependentsOf)}
}

// withLink adds id to m[key]. The lists are shared with the snapshot m was cloned from, so
// they are replaced, not appended to in place.
func withLink(m map[int64][]int64, key, id int64) {
	m[key] = append(slices.Clip(m[key]), id)
}

// setParent moves a task under another (0: to the top level). Only on a clone.
func (g *graphSnapshot) setParent(id, parentID int64) {
	lt := g.byID[id]
	if lt.parentID != nil {
		old := *lt.parentID
		g.childrenOf[old] = slices.DeleteFunc(slices.Clone(g.childrenOf[old]), func(c int64) bool { return c == id })
	}
	lt.parentID = nil
	if parentID > 0 {
		lt.parentID = &parentID
		withLink(g.childrenOf, parentID, id)
	}
	g.byID[id] = lt
}

// addDependency makes a task depend on another. Only on a clone.
func (g *graphSnapshot) addDependency(id, dependsOn int64) {
	withLink(g.depsOf, id, dependsOn)
	withLink(g.dependentsOf, dependsOn, id)
}

// loadGraphTx loads the principal's whole task graph (every project they own). Parents,
// dependencies and references never cross owners (enforced by triggers), so this graph is
// closed: graph walks over it cannot reach or reveal another user's tasks.
//
// The result is shared by every call in the transaction until it writes.
func loadGraphTx(ctx context.Context, tx *Tx) (*graphSnapshot, error) {
	if tx.graph != nil {
		return tx.graph, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT t.id, t.key, t.title, t.status, t.owner_role, t.kind, t.priority, t.difficulty, t.parent_id, t.needs_update
		FROM tasks t
		JOIN projects p ON p.id = t.project_id
		WHERE p.owner_id = ?
	`, tx.userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	g := &graphSnapshot{byID: map[int64]lightTask{}, childrenOf: map[int64][]int64{},
		depsOf: map[int64][]int64{}, dependentsOf: map[int64][]int64{}}
	for rows.Next() {
		var lt lightTask
		var parentID sql.NullInt64
		var nu int
		var st, own, knd, diff string
		var prio int
		if err := rows.Scan(&lt.id, &lt.key, &lt.title, &st, &own, &knd, &prio, &diff, &parentID, &nu); err != nil {
			return nil, err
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
			g.childrenOf[v] = append(g.childrenOf[v], lt.id)
		}
		g.byID[lt.id] = lt
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	depRows, err := tx.QueryContext(ctx, `
		SELECT td.task_id, td.depends_on_id
		FROM task_dependencies td
		JOIN tasks t ON t.id = td.task_id
		JOIN projects p ON p.id = t.project_id
		WHERE p.owner_id = ?
	`, tx.userID)
	if err != nil {
		return nil, err
	}
	defer depRows.Close()
	for depRows.Next() {
		var tid, did int64
		if err := depRows.Scan(&tid, &did); err != nil {
			return nil, err
		}
		g.depsOf[tid] = append(g.depsOf[tid], did)
		g.dependentsOf[did] = append(g.dependentsOf[did], tid)
	}
	if err := depRows.Err(); err != nil {
		return nil, err
	}

	tx.graph = g
	return g, nil
}

// computeEffectiveStatesTx populates IsLeaf, ChildrenTotal/Done/Open, BlockingDeps,
// EffectiveState, and UnblocksCount for every task in the slice.
func computeEffectiveStatesTx(ctx context.Context, tx *Tx, tasks []model.Task) error {
	if len(tasks) == 0 {
		return nil
	}
	g, err := loadGraphTx(ctx, tx)
	if err != nil {
		return err
	}
	byID, childrenOf, depsOf, dependentsOf := g.byID, g.childrenOf, g.depsOf, g.dependentsOf

	uc := newUnblockCounter(byID, childrenOf, dependentsOf)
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
		if t.Status == model.StatusInProgress {
			if !t.IsLeaf {
				t.ClaimedBy = ""
				t.ClaimedLastActive = ""
			} else {
				if t.ClaimedBy == "" {
					t.ClaimedBy = "unnamed"
				}
				if t.ClaimedLastActive == "" {
					t.ClaimedLastActive = t.UpdatedAt
				}
			}
		}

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
			if cur.parentID == nil || depth > len(byID) { // depth bound: never loop on a corrupt cycle
				break
			}
			curID = *cur.parentID
			depth++
		}
		t.BlockingDeps = blockers

		// Compute effective state. Blockers win over needs_update so a stale task that is also
		// blocked is never reported as actionable; the needs_update flag stays visible on the task.
		switch {
		case t.Review != "":
			t.EffectiveState = model.EffectiveInReview
		case t.Status == model.StatusCancelled:
			t.EffectiveState = model.EffectiveCancelled
		case t.Status == model.StatusDone:
			t.EffectiveState = model.EffectiveDone
		case extBlocked:
			t.EffectiveState = model.EffectiveBlockedExternal
		case len(blockers) > 0:
			t.EffectiveState = model.EffectiveBlockedByDeps
		case t.NeedsUpdate:
			t.EffectiveState = model.EffectiveNeedsUpdate
		case !t.IsLeaf && t.ChildrenOpen > 0:
			if t.Status == model.StatusInProgress {
				t.EffectiveState = model.EffectiveInProgress
			} else {
				t.EffectiveState = model.EffectiveComposite
			}
		case t.Status == model.StatusInProgress:
			t.EffectiveState = model.EffectiveInProgress
		default:
			t.EffectiveState = model.EffectiveReady
		}

		// Compute UnblocksCount: transitive non-terminal tasks waiting on t (via dependents,
		// inherited down to descendants of dependents, plus ancestor completion cascade).
		if !t.Status.IsTerminal() {
			t.UnblocksCount = uc.count(t.ID)
		}
	}
	return nil
}

// unblockCounter computes countTransitiveUnblocked for many tasks at once. It memoizes a
// reachability bitset per node (node, its open children, and its open dependents, recursively),
// which turns the per-task BFS (O(N) each, O(N^2) per list) into a bitset union. If the
// reachability graph has a cycle it falls back to the plain BFS.
type unblockCounter struct {
	byID         map[int64]lightTask
	childrenOf   map[int64][]int64
	dependentsOf map[int64][]int64
	index        map[int64]int
	reach        map[int64][]uint64
	state        map[int64]uint8 // 1 = in progress, 2 = done
	cyclic       bool
}

func newUnblockCounter(byID map[int64]lightTask, childrenOf, dependentsOf map[int64][]int64) *unblockCounter {
	idx := make(map[int64]int, len(byID))
	for id := range byID {
		idx[id] = len(idx)
	}
	// Bitsets cost O(N^2/64) memory in the worst case; past ~20k tasks use the BFS instead.
	return &unblockCounter{byID: byID, childrenOf: childrenOf, dependentsOf: dependentsOf, index: idx,
		reach: map[int64][]uint64{}, state: map[int64]uint8{}, cyclic: len(idx) > 20000}
}

func (u *unblockCounter) words() int { return (len(u.index) + 63) / 64 }

func (u *unblockCounter) reachOf(id int64) []uint64 {
	if r, ok := u.reach[id]; ok {
		return r
	}
	if u.state[id] == 1 {
		u.cyclic = true
		return nil
	}
	u.state[id] = 1
	bits := make([]uint64, u.words())
	i := u.index[id]
	bits[i/64] |= 1 << (uint(i) % 64)
	next := append(append([]int64{}, u.childrenOf[id]...), u.dependentsOf[id]...)
	for _, n := range next {
		lt, ok := u.byID[n]
		if !ok || lt.status.IsTerminal() {
			continue
		}
		sub := u.reachOf(n)
		if u.cyclic {
			return nil
		}
		for w := range bits {
			bits[w] |= sub[w]
		}
	}
	u.state[id] = 2
	u.reach[id] = bits
	return bits
}

func (u *unblockCounter) count(startID int64) int {
	if !u.cyclic {
		acc := make([]uint64, u.words())
		sources := waitSources(startID, u.byID)
		for _, src := range sources {
			for _, d := range u.dependentsOf[src] {
				lt, ok := u.byID[d]
				if !ok || lt.status.IsTerminal() {
					continue
				}
				sub := u.reachOf(d)
				if u.cyclic {
					break
				}
				for w := range acc {
					acc[w] |= sub[w]
				}
			}
		}
		if !u.cyclic {
			for _, src := range sources {
				i := u.index[src]
				acc[i/64] &^= 1 << (uint(i) % 64)
			}
			n := 0
			for _, w := range acc {
				n += bits.OnesCount64(w)
			}
			return n
		}
	}
	return countTransitiveUnblocked(startID, u.byID, u.childrenOf, u.dependentsOf)
}

// waitSources returns startID plus its open ancestors. A dependency on a composite task
// waits for every open descendant, so whatever depends on an ancestor also waits on startID.
func waitSources(startID int64, byID map[int64]lightTask) []int64 {
	out := []int64{startID}
	seen := map[int64]bool{startID: true}
	cur, ok := byID[startID]
	for ok && cur.parentID != nil && !seen[*cur.parentID] {
		pid := *cur.parentID
		seen[pid] = true
		cur, ok = byID[pid]
		if !ok || cur.status.IsTerminal() {
			break
		}
		out = append(out, pid)
	}
	return out
}

func countTransitiveUnblocked(startID int64, byID map[int64]lightTask, childrenOf, dependentsOf map[int64][]int64) int {
	return len(transitiveWaiters(startID, byID, childrenOf, dependentsOf))
}

// transitiveWaiters returns, in visit order, the open tasks that wait on startID: the direct
// dependents of startID and of its open ancestors (waitSources), their open descendants, and
// everything downstream of those along dependency edges. The sources themselves are left out.
func transitiveWaiters(startID int64, byID map[int64]lightTask, childrenOf, dependentsOf map[int64][]int64) []int64 {
	sources := waitSources(startID, byID)
	isSource := make(map[int64]bool, len(sources))
	for _, src := range sources {
		isSource[src] = true
	}
	visited := make(map[int64]bool)
	var order, queue []int64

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
			if !isSource[cur] {
				order = append(order, cur)
			}
			subQ = append(subQ, childrenOf[cur]...)
		}
	}

	for _, src := range sources {
		for _, dep := range dependentsOf[src] {
			enqueueSubtree(dep)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nxt := range dependentsOf[cur] {
			enqueueSubtree(nxt)
		}
	}
	return order
}

// validateCombinedGraphTx checks that adding (proposedTaskID depends_on proposedDepID) or reparenting
// (proposedChildID -> proposedParentID) introduces no cycles or parent-child deadlocks in the combined
// waits-for graph:
//   - For every parent/child (p, c): p waits on c (p -> c)
//   - For every dependency (u depends_on v) and every x in {u} U descendants(u): x waits on v (x -> v)
func validateCombinedGraphTx(ctx context.Context, tx *Tx, proposedDep *[2]int64, proposedReparent *[2]int64) error {
	g, err := loadGraphTx(ctx, tx)
	if err != nil {
		return err
	}
	g = g.clone() // the proposed change is applied to the copy
	byID := g.byID

	if proposedReparent != nil {
		childID, newParentID := proposedReparent[0], proposedReparent[1]
		if childID == newParentID {
			return model.NewAppError(model.ErrCodeCycle, "a task cannot be its own parent", "")
		}
		g.setParent(childID, newParentID)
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
		g.addDependency(taskID, depID)
	}

	// Only cycles that pass through a node touched by the proposal are reported, so a
	// pre-existing cycle elsewhere in the database cannot block unrelated edits.
	var touched []int64
	if proposedDep != nil {
		touched = append(touched, proposedDep[1])
	}
	if proposedReparent != nil {
		touched = append(touched, collectSubtreeIDs(proposedReparent[0], g.childrenOf)...)
	}
	adj := buildWaitsForGraph(g)
	if cycle := findCycleThrough(adj, touched, byID); cycle != nil {
		return cycleError(cycle)
	}
	return nil
}

// validateReopenTx checks that reopening a cancelled/done task does not bring back a
// cycle that was ignored while the task was cancelled. Call it after the status update.
func validateReopenTx(ctx context.Context, tx *Tx, taskID int64) error {
	g, err := loadGraphTx(ctx, tx)
	if err != nil {
		return err
	}
	byID := g.byID
	adj := buildWaitsForGraph(g)
	if cycle := findCycleThrough(adj, []int64{taskID}, byID); cycle != nil {
		return cycleError(cycle)
	}
	return nil
}

// validateBatchGraphTx validates parent-child links and dependency edges after batch inserts/updates in tx.
func validateBatchGraphTx(ctx context.Context, tx *Tx, touchedIDs []int64, newDeps [][2]int64) error {
	if len(touchedIDs) == 0 && len(newDeps) == 0 {
		return nil
	}
	g, err := loadGraphTx(ctx, tx)
	if err != nil {
		return err
	}
	byID := g.byID

	// Check parent-child cycles starting from touched nodes.
	for _, id := range touchedIDs {
		seen := make(map[int64]bool)
		cur := id
		for {
			lt, ok := byID[cur]
			if !ok || lt.parentID == nil {
				break
			}
			if seen[cur] {
				return model.NewAppError(model.ErrCodeCycle, "parent-child cycle detected in batch", "")
			}
			seen[cur] = true
			cur = *lt.parentID
		}
	}

	// Validate each newly added dependency edge against self-dependency and ancestor/descendant deadlocks.
	for _, edge := range newDeps {
		taskID, depID := edge[0], edge[1]
		if taskID == depID {
			return model.NewAppError(model.ErrCodeCycle, "a task cannot depend on itself", "")
		}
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
	}

	adj := buildWaitsForGraph(g)
	if cycle := findCycleThrough(adj, touchedIDs, byID); cycle != nil {
		return cycleError(cycle)
	}
	return nil
}

func cycleError(cycle []string) error {
	return model.NewAppError(
		model.ErrCodeCycle,
		fmt.Sprintf("dependency cycle detected: %s", strings.Join(cycle, " -> ")),
		"Remove or reverse one of the dependencies or parent links in the cycle.",
	)
}

// buildWaitsForGraph builds the waits-for adjacency among non-cancelled tasks:
// parent -> child, and for u depends_on v, every x in {u} U descendants(u) -> v.
func buildWaitsForGraph(g *graphSnapshot) map[int64][]int64 {
	byID, childrenOf := g.byID, g.childrenOf
	adj := make(map[int64][]int64, len(byID))
	for pid, cids := range childrenOf {
		if byID[pid].status == model.StatusCancelled {
			continue
		}
		for _, cid := range cids {
			if byID[cid].status != model.StatusCancelled {
				adj[pid] = append(adj[pid], cid)
			}
		}
	}
	for u, vs := range g.depsOf {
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
					adj[x] = append(adj[x], v)
				}
			}
		}
	}
	return adj
}

// findCycleThrough returns the keys of a cycle that passes through one of the start nodes,
// as start -> ... -> start, or nil if there is none.
func findCycleThrough(adj map[int64][]int64, starts []int64, byID map[int64]lightTask) []string {
	for _, start := range starts {
		if lt, ok := byID[start]; !ok || lt.status == model.StatusCancelled {
			continue
		}
		prev := map[int64]int64{}
		seen := map[int64]bool{}
		queue := []int64{start}
		found := false
		var last int64
		for len(queue) > 0 && !found {
			cur := queue[0]
			queue = queue[1:]
			for _, nxt := range adj[cur] {
				if nxt == start {
					found, last = true, cur
					break
				}
				if !seen[nxt] {
					seen[nxt] = true
					prev[nxt] = cur
					queue = append(queue, nxt)
				}
			}
		}
		if !found {
			continue
		}
		path := []string{byID[start].key}
		var rev []string
		for cur := last; cur != start; cur = prev[cur] {
			rev = append(rev, byID[cur].key)
		}
		for i := len(rev) - 1; i >= 0; i-- {
			path = append(path, rev[i])
		}
		return append(path, byID[start].key)
	}
	return nil
}

// findAnyCycleTx reports a cycle in the waits-for graph (used by lint). With a non-nil
// scope it only reports a cycle that passes through one of those task ids, so linting one
// project never reports another (or an archived) project's cycle (PTM-66).
func findAnyCycleTx(ctx context.Context, tx *Tx, scope []int64) ([]string, error) {
	g, err := loadGraphTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	byID := g.byID
	adj := buildWaitsForGraph(g)
	color := make(map[int64]uint8, len(byID))
	var hit int64
	var dfs func(int64) bool
	dfs = func(u int64) bool {
		color[u] = 1
		for _, v := range adj[u] {
			if color[v] == 1 {
				hit = v
				return true
			}
			if color[v] == 0 && dfs(v) {
				return true
			}
		}
		color[u] = 2
		return false
	}
	for id, lt := range byID {
		if lt.status != model.StatusCancelled && color[id] == 0 && dfs(id) {
			if scope == nil {
				return findCycleThrough(adj, []int64{hit}, byID), nil
			}
			// There is a cycle somewhere: look for one through a task in scope.
			sorted := append([]int64(nil), scope...)
			sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
			return findCycleThrough(adj, sorted, byID), nil
		}
	}
	return nil, nil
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
