package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"ptm/internal/model"
)

// SplitSubtaskInput defines one subtask for SplitTaskRich; JSON accepts either a string title or a rich object.
type SplitSubtaskInput struct {
	TmpID              string                `json:"tmp_id,omitempty"`
	Title              string                `json:"title"`
	Description        string                `json:"description,omitempty"`
	AcceptanceCriteria string                `json:"acceptance_criteria,omitempty"`
	Kind               model.Kind            `json:"kind,omitempty"`
	OwnerRole          model.OwnerRole       `json:"owner_role,omitempty"`
	Priority           *model.Priority       `json:"priority,omitempty"`
	Difficulty         model.Difficulty      `json:"difficulty,omitempty"`
	DifficultySet      bool                  `json:"-"`
	FileRefs           []string              `json:"file_refs,omitempty"`
	VerifyCmds         []string              `json:"verify_cmds,omitempty"`
	FileScopePolicy    model.FileScopePolicy `json:"file_scope_policy,omitempty"`
	Tags               []string              `json:"tags,omitempty"`
	DependsOn          []string              `json:"depends_on,omitempty"`
	Refs               []InlineRefInput      `json:"refs,omitempty"`
}

// UnmarshalJSON accepts either a plain JSON string (subtask title) or a rich subtask object.
func (s *SplitSubtaskInput) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return validationErr("subtask entry cannot be null")
	}
	if trimmed[0] == '"' {
		var title string
		if err := json.Unmarshal(trimmed, &title); err != nil {
			return err
		}
		*s = SplitSubtaskInput{Title: title}
		return nil
	}
	type rawSplit struct {
		TmpID              string           `json:"tmp_id"`
		Title              string           `json:"title"`
		Description        string           `json:"description"`
		AcceptanceCriteria string           `json:"acceptance_criteria"`
		Kind               model.Kind       `json:"kind"`
		OwnerRole          model.OwnerRole  `json:"owner_role"`
		Priority           *model.Priority  `json:"priority"`
		Difficulty         *string          `json:"difficulty"`
		FileRefs           []string         `json:"file_refs"`
		VerifyCmds         []string         `json:"verify_cmds"`
		FileScopePolicy    string           `json:"file_scope_policy"`
		Tags               []string         `json:"tags"`
		DependsOn          []string         `json:"depends_on"`
		Refs               []InlineRefInput `json:"refs"`
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var raw rawSplit
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("unexpected trailing data in subtask object")
	}
	out := SplitSubtaskInput{
		TmpID:              raw.TmpID,
		Title:              raw.Title,
		Description:        raw.Description,
		AcceptanceCriteria: raw.AcceptanceCriteria,
		Kind:               raw.Kind,
		OwnerRole:          raw.OwnerRole,
		Priority:           raw.Priority,
		FileRefs:           raw.FileRefs,
		VerifyCmds:         raw.VerifyCmds,
		FileScopePolicy:    model.FileScopePolicy(raw.FileScopePolicy),
		Tags:               raw.Tags,
		DependsOn:          raw.DependsOn,
		Refs:               raw.Refs,
	}
	if raw.Difficulty != nil {
		out.Difficulty = model.Difficulty(*raw.Difficulty)
		out.DifficultySet = true
	}
	*s = out
	return nil
}

// SplitTask breaks a task into atomic child subtasks, optionally chaining them sequentially.
func (s *Store) SplitTask(ctx context.Context, projectKey, ref string, titles []string, chain bool, ownerOverride *model.OwnerRole, actorRole model.OwnerRole, actorName string) ([]model.Task, error) {
	items := make([]SplitSubtaskInput, 0, len(titles))
	for _, raw := range titles {
		s := strings.TrimSpace(raw)
		if s != "" {
			items = append(items, SplitSubtaskInput{Title: s})
		}
	}
	if len(items) < 2 {
		return nil, model.NewAppError(model.ErrCodeValidation, "split requires at least 2 subtask titles", "Give at least two tasks.")
	}
	return s.SplitTaskRich(ctx, projectKey, ref, items, chain, ownerOverride, actorRole, actorName)
}

// validSplit is one validated SplitSubtaskInput.
type validSplit struct {
	item        SplitSubtaskInput
	tmpID       string
	title       string
	kind        model.Kind
	scopePolicy model.FileScopePolicy
	refs        []normalizedInlineRef
}

// validateSplitItems validates every subtask before the transaction opens.
func validateSplitItems(items []SplitSubtaskInput) ([]validSplit, error) {
	seenTmpIDs := make(map[string]bool)
	validated := make([]validSplit, len(items))
	for i, raw := range items {
		title := strings.TrimSpace(raw.Title)
		if title == "" {
			return nil, validationErr(fmt.Sprintf("subtasks[%d]: title cannot be empty", i))
		}
		// An empty kind is settled once the parent is loaded: a split decision or question
		// yields sub-decisions or sub-questions, anything else yields tasks.
		kind := raw.Kind
		if kind != "" && !kind.Valid() {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("subtasks[%d]: invalid kind %q", i, kind), "Valid kinds: task, decision, question, bug, chore, epic.")
		}
		if raw.OwnerRole != "" && !raw.OwnerRole.Valid() {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("subtasks[%d]: invalid owner_role %q", i, raw.OwnerRole), "Valid values: agent, user.")
		}
		if raw.Priority != nil && !raw.Priority.Valid() {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("subtasks[%d]: invalid priority %d", i, *raw.Priority), "Priority must be 0 (critical), 1 (high), 2 (medium), or 3 (low).")
		}
		if raw.DifficultySet || raw.Difficulty != "" {
			if _, err := model.NormalizeDifficulty(string(raw.Difficulty)); err != nil {
				return nil, err
			}
		}
		scopePolicy, err := model.NormalizeFileScopePolicy(string(raw.FileScopePolicy))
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
		validated[i] = validSplit{item: raw, tmpID: tmpID, title: title, kind: kind, scopePolicy: scopePolicy, refs: normRefs}
	}
	return validated, nil
}

// splitChild settles a subtask's fields: what it leaves out comes from the parent (owner,
// priority, difficulty) or, for kind, from whether the parent is a decision or question.
func splitChild(v validSplit, parent model.Task, defaultOwner model.OwnerRole, sortOrder float64) (validNewTask, error) {
	owner := defaultOwner
	if v.item.OwnerRole != "" {
		owner = v.item.OwnerRole
	}
	kind := v.kind
	if kind == "" {
		kind = model.KindTask
		if parent.Kind == model.KindDecision || parent.Kind == model.KindQuestion {
			kind = parent.Kind
		}
	}
	prio := parent.Priority
	if v.item.Priority != nil {
		prio = *v.item.Priority
	}
	diff := parent.Difficulty
	if v.item.DifficultySet || v.item.Difficulty != "" {
		d, err := model.NormalizeDifficulty(string(v.item.Difficulty))
		if err != nil {
			return validNewTask{}, err
		}
		diff = d
	}
	return validNewTask{
		title:       v.title,
		description: strings.TrimSpace(v.item.Description),
		acceptance:  strings.TrimSpace(v.item.AcceptanceCriteria),
		kind:        kind,
		owner:       owner,
		prio:        prio,
		diff:        diff,
		scopePolicy: v.scopePolicy,
		fileRefs:    v.item.FileRefs,
		verifyCmds:  v.item.VerifyCmds,
		sortOrder:   &sortOrder,
	}, nil
}

// insertSplitChildrenTx inserts the subtasks under parent, after its existing children, and
// returns the batch state the dependency and ref passes share with BatchCreateTasks.
func insertSplitChildrenTx(ctx context.Context, tx *Tx, proj model.Project, parent model.Task, validated []validSplit, defaultOwner model.OwnerRole, now string) (*batchCreate, error) {
	var maxSort float64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(sort_order), 0) FROM tasks WHERE parent_id = ?`, parent.ID).Scan(&maxSort); err != nil {
		return nil, err
	}
	b := &batchCreate{
		proj:        proj,
		items:       make([]batchItem, len(validated)),
		now:         now,
		createdIDs:  make([]int64, len(validated)),
		createdKeys: make([]string, len(validated)),
		tmpMap:      make(map[string]batchRefTarget),
	}
	for i, v := range validated {
		b.items[i] = batchItem{item: BatchTaskItem{DependsOn: v.item.DependsOn}, tmpID: v.tmpID, refs: v.refs}
		taskNum := b.proj.NextTaskNum
		b.proj.NextTaskNum++
		key := fmt.Sprintf("%s-%d", b.proj.Key, taskNum)
		child, err := splitChild(v, parent, defaultOwner, maxSort+float64(i+1))
		if err != nil {
			return nil, err
		}
		cid, err := insertNewTaskTx(ctx, tx, b.proj.ID, taskNum, key, parent.ID, child, now)
		if err != nil {
			return nil, err
		}
		b.createdIDs[i] = cid
		if err := reconcileInheritedStalenessTx(ctx, tx, cid, nil); err != nil {
			return nil, err
		}
		b.createdKeys[i] = key
		if v.tmpID != "" {
			b.tmpMap[v.tmpID] = batchRefTarget{id: cid, key: key, status: model.StatusTodo}
		}
		if len(v.item.Tags) > 0 {
			if err := setTaskTagsTx(ctx, tx, b.proj.ID, cid, v.item.Tags); err != nil {
				return nil, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE projects SET next_task_num = ?, updated_at = ? WHERE id = ?
	`, b.proj.NextTaskNum, now, b.proj.ID); err != nil {
		return nil, err
	}
	return b, nil
}

// wireSplitDependenciesTx chains the subtasks in order when chain, adds their own
// depends_on, and validates the combined graph.
func (b *batchCreate) wireSplitDependenciesTx(ctx context.Context, tx *Tx, chain bool) error {
	var newDeps [][2]int64
	if chain {
		for i := 1; i < len(b.createdIDs); i++ {
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO task_dependencies(task_id, depends_on_id, created_at) VALUES (?, ?, ?)
			`, b.createdIDs[i], b.createdIDs[i-1], b.now); err != nil {
				return err
			}
			newDeps = append(newDeps, [2]int64{b.createdIDs[i], b.createdIDs[i-1]})
		}
	}
	newDeps, err := b.insertDependenciesTx(ctx, tx, newDeps)
	if err != nil {
		return err
	}
	return validateBatchGraphTx(ctx, tx, b.createdIDs, newDeps)
}

// resetSplitParentTx moves an in-progress parent back to todo when none of its children is
// in progress: its work now lives in the subtasks.
func resetSplitParentTx(ctx context.Context, tx *Tx, parent model.Task, now string) error {
	if parent.Status != model.StatusInProgress {
		return nil
	}
	var inProgKids int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM tasks WHERE parent_id = ? AND status = 'in_progress'`, parent.ID).Scan(&inProgKids); err != nil {
		return err
	}
	if inProgKids > 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE tasks SET status = 'todo', version = version + 1, updated_at = ? WHERE id = ?
	`, now, parent.ID)
	return err
}

// SplitTaskRich breaks a task into 2 or more atomic child subtasks with full optional metadata,
// symbolic @tmp_id dependencies/refs, and optional sequential chaining.
func (s *Store) SplitTaskRich(ctx context.Context, projectKey, ref string, items []SplitSubtaskInput, chain bool, ownerOverride *model.OwnerRole, actorRole model.OwnerRole, actorName string) ([]model.Task, error) {
	if len(items) < 2 {
		return nil, model.NewAppError(model.ErrCodeValidation, "split requires at least 2 subtasks", "Pass at least 2 subtask titles or objects.")
	}
	if ownerOverride != nil && !ownerOverride.Valid() {
		return nil, validationErr(fmt.Sprintf("invalid owner_role %q", *ownerOverride))
	}
	validated, err := validateSplitItems(items)
	if err != nil {
		return nil, err
	}

	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var createdIDs []int64

	err = s.withTx(ctx, func(tx *Tx) error {
		parent, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := ensureNotInCancelledTx(ctx, tx, parent, "cannot split"); err != nil {
			return err
		}
		if err := guardHeldTx(ctx, tx, []int64{parent.ID}, actorRole, "split"); err != nil {
			return err
		}
		proj, err := resolveProjectTx(ctx, tx, parent.ProjectKey)
		if err != nil {
			return err
		}
		defaultOwner := parent.OwnerRole
		if ownerOverride != nil {
			defaultOwner = *ownerOverride
		}

		now := nowUTC()
		return keepUserQueueTx(ctx, tx, model.OwnerRole(roleStr), []int64{parent.ID}, func() error {
			b, err := insertSplitChildrenTx(ctx, tx, proj, parent, validated, defaultOwner, now)
			if err != nil {
				return err
			}
			if err := b.wireSplitDependenciesTx(ctx, tx, chain); err != nil {
				return err
			}
			if err := b.wireRefsTx(ctx, tx); err != nil {
				return err
			}
			if err := resetSplitParentTx(ctx, tx, parent, now); err != nil {
				return err
			}
			if _, _, err := syncAncestorsTx(ctx, tx, &parent.ID, roleStr, nameStr); err != nil {
				return err
			}
			createdIDs = b.createdIDs
			return logActivityTx(ctx, tx, proj.ID, &parent.ID, roleStr, nameStr, "task_split", map[string]any{
				"parent":   parent.Key,
				"children": b.createdKeys,
				"chained":  chain,
			})
		})
	})
	if err != nil {
		return nil, err
	}

	return s.loadTasksByIDsOrdered(ctx, createdIDs)
}
