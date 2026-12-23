package store

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"ptm/internal/model"
)

// BatchTaskItem defines one task inside BatchCreateTasksInput, supporting symbolic @tmp_id references.
type BatchTaskItem struct {
	TmpID              string                `json:"tmp_id,omitempty"`
	ParentRef          string                `json:"parent,omitempty"`
	Title              string                `json:"title"`
	Description        string                `json:"description,omitempty"`
	AcceptanceCriteria string                `json:"acceptance_criteria,omitempty"`
	Kind               model.Kind            `json:"kind,omitempty"`
	OwnerRole          model.OwnerRole       `json:"owner_role,omitempty"`
	Priority           *model.Priority       `json:"priority,omitempty"`
	Difficulty         model.Difficulty      `json:"difficulty,omitempty"`
	FileRefs           []string              `json:"file_refs,omitempty"`
	VerifyCmds         []string              `json:"verify_cmds,omitempty"`
	FileScopePolicy    model.FileScopePolicy `json:"file_scope_policy,omitempty"`
	Tags               []string              `json:"tags,omitempty"`
	DependsOn          []string              `json:"depends_on,omitempty"`
	Refs               []InlineRefInput      `json:"refs,omitempty"`
	SortOrder          *float64              `json:"sort_order,omitempty"`
}

// BatchCreateTasksInput defines inputs for atomic batch graph creation.
type BatchCreateTasksInput struct {
	ProjectKey string          `json:"project_key,omitempty"`
	Tasks      []BatchTaskItem `json:"tasks"`
	ActorRole  model.OwnerRole `json:"-"`
	ActorName  string          `json:"-"`
}

// BatchCreateResult reports created tasks and symbolic tmp_id -> canonical key mapping.
type BatchCreateResult struct {
	Tasks []model.Task      `json:"tasks"`
	IDMap map[string]string `json:"id_map,omitempty"`
}

type batchRefTarget struct {
	id     int64
	key    string
	status model.Status
}

func validateTmpID(raw string, seen map[string]bool) (string, error) {
	tmpID := strings.TrimSpace(raw)
	if tmpID == "" {
		return "", nil
	}
	if strings.HasPrefix(tmpID, "@") {
		return "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid tmp_id %q: omit the leading '@' when defining tmp_id", raw), "Define tmp_id: \"foo\" and reference it as \"@foo\".")
	}
	if seen[tmpID] {
		return "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("duplicate tmp_id %q", tmpID), "Each tmp_id in a batch must be unique.")
	}
	seen[tmpID] = true
	return tmpID, nil
}

// resolveSymbolicRefTx resolves an @tmp_id from this batch or an existing task key. With
// writable (dependency targets), an existing task in an archived project is refused, as
// AddDependency does.
func resolveSymbolicRefTx(ctx context.Context, tx *Tx, projKey, ref string, tmpMap map[string]batchRefTarget, writable bool) (int64, string, model.Status, error) {
	trimmed := strings.TrimSpace(ref)
	if strings.HasPrefix(trimmed, "@") {
		sym := strings.TrimSpace(strings.TrimPrefix(trimmed, "@"))
		if sym == "" {
			return 0, "", "", validationErr("empty symbolic reference '@'")
		}
		ent, ok := tmpMap[sym]
		if !ok {
			return 0, "", "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown tmp_id reference %q", trimmed), "Ensure the referenced task defines a matching tmp_id.")
		}
		return ent.id, ent.key, ent.status, nil
	}
	resolve := resolveTaskTx
	if writable {
		resolve = resolveWritableTaskTx
	}
	t, err := resolve(ctx, tx, projKey, trimmed)
	if err != nil {
		return 0, "", "", err
	}
	return t.ID, t.Key, t.Status, nil
}

func (s *Store) loadTasksByIDsOrdered(ctx context.Context, ids []int64) ([]model.Task, error) {
	if len(ids) == 0 {
		return []model.Task{}, nil
	}
	var ordered []model.Task
	err := s.withReadTx(ctx, func(tx *Tx) error {
		loaded, err := queryTasksTx(ctx, tx, `
			SELECT `+taskSelectCols+taskFromJoins+`
			WHERE t.id IN (SELECT value FROM json_each(?))
		`, idList(ids))
		if err != nil {
			return err
		}
		if err := loadTagsForTasksTx(ctx, tx, loaded); err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, loaded); err != nil {
			return err
		}
		byID := make(map[int64]model.Task, len(loaded))
		for _, t := range loaded {
			byID[t.ID] = t
		}
		ordered = make([]model.Task, 0, len(ids))
		for _, id := range ids {
			if t, ok := byID[id]; ok {
				ordered = append(ordered, t)
			}
		}
		return nil
	})
	return ordered, err
}

// batchItem is one validated BatchTaskItem.
type batchItem struct {
	item  BatchTaskItem
	tmpID string
	v     validNewTask
	refs  []normalizedInlineRef
}

// batchCreate carries one BatchCreateTasks transaction's state between its passes.
type batchCreate struct {
	proj              model.Project
	items             []batchItem
	now               string
	createdIDs        []int64
	createdKeys       []string
	tmpMap            map[string]batchRefTarget
	idMap             map[string]string
	externalParentIDs []int64
}

// validateBatchItems validates every item before the transaction opens.
func validateBatchItems(tasks []BatchTaskItem) ([]batchItem, error) {
	seenTmpIDs := make(map[string]bool)
	items := make([]batchItem, len(tasks))
	for i, raw := range tasks {
		v, err := validateNewTask(newTaskFields{
			Title: raw.Title, Description: raw.Description, AcceptanceCriteria: raw.AcceptanceCriteria,
			Kind: raw.Kind, OwnerRole: raw.OwnerRole, Priority: raw.Priority, Difficulty: raw.Difficulty,
			FileRefs: raw.FileRefs, VerifyCmds: raw.VerifyCmds, FileScopePolicy: raw.FileScopePolicy, SortOrder: raw.SortOrder,
		}, fmt.Sprintf("tasks[%d]: ", i))
		if err != nil {
			return nil, err
		}
		tmpID, err := validateTmpID(raw.TmpID, seenTmpIDs)
		if err != nil {
			return nil, err
		}
		normRefs, err := normalizeInlineRefs(raw.Refs)
		if err != nil {
			return nil, err
		}
		items[i] = batchItem{item: raw, tmpID: tmpID, v: v, refs: normRefs}
	}
	return items, nil
}

// resolveExternalParentTx resolves a non-symbolic parent ref of a batch item, remembering
// each distinct parent so its ancestors are synced at the end.
func (b *batchCreate) resolveExternalParentTx(ctx context.Context, tx *Tx, parRef string, seen map[int64]bool) (int64, error) {
	par, err := resolveTaskTx(ctx, tx, b.proj.Key, parRef)
	if err != nil {
		return 0, err
	}
	if par.ProjectID != b.proj.ID {
		return 0, model.NewAppError(
			model.ErrCodeValidation,
			fmt.Sprintf("parent %s belongs to project %s, not %s", par.Key, par.ProjectKey, b.proj.Key),
			"Subtasks must belong to the same project as their parent.",
		)
	}
	if err := ensureNotInCancelledTx(ctx, tx, par, "cannot add subtask under"); err != nil {
		return 0, err
	}
	if !seen[par.ID] {
		seen[par.ID] = true
		b.externalParentIDs = append(b.externalParentIDs, par.ID)
	}
	return par.ID, nil
}

// existingParentsTx returns the parents that exist already. insertTasksTx reports bad ones.
func (b *batchCreate) existingParentsTx(ctx context.Context, tx *Tx) []int64 {
	var ids []int64
	for _, v := range b.items {
		if ref := strings.TrimSpace(v.item.ParentRef); ref != "" && !strings.HasPrefix(ref, "@") {
			if par, err := resolveTaskTx(ctx, tx, b.proj.Key, ref); err == nil {
				ids = append(ids, par.ID)
			}
		}
	}
	return ids
}

// insertTasksTx is pass 1: allocate keys, insert tasks, attach tags, and resolve existing
// non-symbolic parents.
func (b *batchCreate) insertTasksTx(ctx context.Context, tx *Tx) error {
	b.externalParentIDs = nil
	seenExtParents := make(map[int64]bool)
	for i, v := range b.items {
		var parentID any
		parRef := strings.TrimSpace(v.item.ParentRef)
		if parRef != "" && !strings.HasPrefix(parRef, "@") {
			id, err := b.resolveExternalParentTx(ctx, tx, parRef, seenExtParents)
			if err != nil {
				return err
			}
			parentID = id
		}

		taskNum := b.proj.NextTaskNum
		b.proj.NextTaskNum++
		key := fmt.Sprintf("%s-%d", b.proj.Key, taskNum)
		taskID, err := insertNewTaskTx(ctx, tx, b.proj.ID, taskNum, key, parentID, v.v, b.now)
		if err != nil {
			return err
		}
		b.createdIDs[i] = taskID
		b.createdKeys[i] = key
		if v.tmpID != "" {
			b.tmpMap[v.tmpID] = batchRefTarget{id: taskID, key: key, status: model.StatusTodo}
			b.idMap[v.tmpID] = key
		}
		if len(v.item.Tags) > 0 {
			if err := setTaskTagsTx(ctx, tx, b.proj.ID, taskID, v.item.Tags); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE projects SET next_task_num = ?, updated_at = ? WHERE id = ?
	`, b.proj.NextTaskNum, b.now, b.proj.ID)
	return err
}

// wireSymbolicParentsTx sets the parents given as @tmp_id.
func (b *batchCreate) wireSymbolicParentsTx(ctx context.Context, tx *Tx) error {
	for i, v := range b.items {
		parRef := strings.TrimSpace(v.item.ParentRef)
		if !strings.HasPrefix(parRef, "@") {
			continue
		}
		parID, _, _, err := resolveSymbolicRefTx(ctx, tx, b.proj.Key, parRef, b.tmpMap, false)
		if err != nil {
			return err
		}
		if parID == b.createdIDs[i] {
			return model.NewAppError(model.ErrCodeCycle, "a task cannot be its own parent", "")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET parent_id = ? WHERE id = ?`, parID, b.createdIDs[i]); err != nil {
			return err
		}
	}
	return nil
}

// wireDependenciesTx inserts every item's depends_on and validates the combined graph.
func (b *batchCreate) wireDependenciesTx(ctx context.Context, tx *Tx) error {
	newDeps, err := b.insertDependenciesTx(ctx, tx, nil)
	if err != nil {
		return err
	}
	return validateBatchGraphTx(ctx, tx, b.createdIDs, newDeps)
}

// insertDependenciesTx inserts every item's depends_on and returns them appended to newDeps.
func (b *batchCreate) insertDependenciesTx(ctx context.Context, tx *Tx, newDeps [][2]int64) ([][2]int64, error) {
	for i, v := range b.items {
		for _, depRef := range v.item.DependsOn {
			if strings.TrimSpace(depRef) == "" {
				continue
			}
			depID, depKey, depStatus, err := resolveSymbolicRefTx(ctx, tx, b.proj.Key, depRef, b.tmpMap, true)
			if err != nil {
				return nil, err
			}
			if depStatus == model.StatusCancelled {
				return nil, model.NewAppError(
					model.ErrCodeValidation,
					fmt.Sprintf("cannot depend on cancelled task %s", depKey),
					"Reopen the prerequisite task first or remove it from depends_on.",
				)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO task_dependencies(task_id, depends_on_id, created_at)
				VALUES (?, ?, ?)
			`, b.createdIDs[i], depID, b.now); err != nil {
				return nil, err
			}
			newDeps = append(newDeps, [2]int64{b.createdIDs[i], depID})
		}
	}
	return newDeps, nil
}

// wireRefsTx records every item's inline refs.
func (b *batchCreate) wireRefsTx(ctx context.Context, tx *Tx) error {
	for i, v := range b.items {
		for _, r := range v.refs {
			toID, _, _, err := resolveSymbolicRefTx(ctx, tx, b.proj.Key, r.to, b.tmpMap, false)
			if err != nil {
				return err
			}
			if err := upsertReferenceTx(ctx, tx, b.createdIDs[i], toID, b.createdKeys[i], r.rt, r.note, b.now); err != nil {
				return err
			}
		}
	}
	return nil
}

// linkDiscoveredFromTx records that the batch was found while working on the task current (0:
// none): on its top-level tasks only, as their subtasks follow from them, and not on one that
// names its own origin (PTM-941).
func (b *batchCreate) linkDiscoveredFromTx(ctx context.Context, tx *Tx, current int64) error {
	if current == 0 {
		return nil
	}
	for i, v := range b.items {
		if strings.TrimSpace(v.item.ParentRef) != "" ||
			slices.ContainsFunc(v.refs, func(r normalizedInlineRef) bool { return r.rt == model.RelDiscoveredFrom }) {
			continue
		}
		if err := insertDiscoveredFromTx(ctx, tx, b.createdIDs[i], current, b.now); err != nil {
			return err
		}
	}
	return nil
}

// BatchCreateTasks atomically creates multiple tasks in one transaction, resolving symbolic @tmp_id
// references for parent, depends_on, and refs, and validating the combined graph for cycles.
func (s *Store) BatchCreateTasks(ctx context.Context, in BatchCreateTasksInput) (BatchCreateResult, error) {
	if len(in.Tasks) == 0 {
		return BatchCreateResult{}, model.NewAppError(model.ErrCodeValidation, "tasks list cannot be empty", "Pass at least one task object in tasks.")
	}
	items, err := validateBatchItems(in.Tasks)
	if err != nil {
		return BatchCreateResult{}, err
	}

	actorRole, actorName := normalizeActor(in.ActorRole, in.ActorName)
	b := &batchCreate{
		items:       items,
		createdIDs:  make([]int64, len(items)),
		createdKeys: make([]string, len(items)),
		tmpMap:      make(map[string]batchRefTarget),
		idMap:       make(map[string]string),
	}

	err = s.withTx(ctx, func(tx *Tx) error {
		proj, err := resolveWritableProjectTx(ctx, tx, in.ProjectKey)
		if err != nil {
			return err
		}
		b.proj = proj
		b.now = nowUTC()

		parents := b.existingParentsTx(ctx, tx)
		if err := guardHeldTx(ctx, tx, parents, model.OwnerRole(actorRole), "add a subtask to"); err != nil {
			return err
		}
		return keepUserQueueTx(ctx, tx, model.OwnerRole(actorRole), parents, func() error {
			// Read before the batch can put a subtask under the task in progress.
			current := int64(0)
			if model.OwnerRole(actorRole) == model.OwnerAgent {
				if current, err = currentLeafTx(ctx, tx, proj.ID, 0); err != nil {
					return err
				}
			}
			if err := b.insertTasksTx(ctx, tx); err != nil {
				return err
			}
			// Pass 2: wire symbolic @tmp_id parents, dependencies, combined graph validation, and refs.
			if err := b.wireSymbolicParentsTx(ctx, tx); err != nil {
				return err
			}
			if err := b.wireDependenciesTx(ctx, tx); err != nil {
				return err
			}
			if err := b.wireRefsTx(ctx, tx); err != nil {
				return err
			}
			if err := b.linkDiscoveredFromTx(ctx, tx, current); err != nil {
				return err
			}

			for _, pid := range b.externalParentIDs {
				pidCopy := pid
				if _, _, err := syncAncestorsTx(ctx, tx, &pidCopy, actorRole, actorName); err != nil {
					return err
				}
			}
			for _, id := range b.createdIDs {
				if err := reconcileInheritedStalenessTx(ctx, tx, id, nil); err != nil {
					return err
				}
			}
			return logActivityTx(ctx, tx, proj.ID, nil, actorRole, actorName, "tasks_batch_created", map[string]any{
				"count": len(b.createdKeys),
				"keys":  b.createdKeys,
			})
		})
	})
	if err != nil {
		return BatchCreateResult{}, err
	}

	tasks, err := s.loadTasksByIDsOrdered(ctx, b.createdIDs)
	if err != nil {
		return BatchCreateResult{}, err
	}
	res := BatchCreateResult{Tasks: tasks}
	if len(b.idMap) > 0 {
		res.IDMap = b.idMap
	}
	return res, nil
}
