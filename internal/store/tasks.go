package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"ptm/internal/model"
)

// Parts of hints: each takes a task key.
const (
	resolveHint = "ptm_resolve {task: %q, resolution, by_user: true}"
	reopenHint  = "ptm_update {task: %q, action: \"reopen\"}"
)

// InlineRefInput defines a non-blocking reference attached during task creation, update, batch add, or split.
type InlineRefInput struct {
	To           string             `json:"to"`
	RelationType model.RelationType `json:"relation_type,omitempty"`
	Note         string             `json:"note,omitempty"`
}

// CreateTaskInput defines inputs for creating a task.
type CreateTaskInput struct {
	ProjectKey                string                `json:"project_key"`
	ParentRef                 string                `json:"parent,omitempty"`
	Title                     string                `json:"title"`
	Description               string                `json:"description,omitempty"`
	AcceptanceCriteria        string                `json:"acceptance_criteria,omitempty"`
	Kind                      model.Kind            `json:"kind,omitempty"`
	OwnerRole                 model.OwnerRole       `json:"owner_role,omitempty"`
	Priority                  *model.Priority       `json:"priority,omitempty"`
	Difficulty                model.Difficulty      `json:"difficulty,omitempty"`
	FileRefs                  []string              `json:"file_refs,omitempty"`
	VerifyCmds                []string              `json:"verify_cmds,omitempty"`
	FileScopePolicy           model.FileScopePolicy `json:"file_scope_policy,omitempty"`
	Tags                      []string              `json:"tags,omitempty"`
	DependsOn                 []string              `json:"depends_on,omitempty"`
	Refs                      []InlineRefInput      `json:"refs,omitempty"`
	SortOrder                 *float64              `json:"sort_order,omitempty"`
	DisableAutoDiscoveredFrom bool                  `json:"-"`
	ActorRole                 model.OwnerRole       `json:"-"`
	ActorName                 string                `json:"-"`
}

// UpdateTaskInput defines partial updates for an existing task.
type UpdateTaskInput struct {
	Title              *string                `json:"title,omitempty"`
	Description        *string                `json:"description,omitempty"`
	AcceptanceCriteria *string                `json:"acceptance_criteria,omitempty"`
	Kind               *model.Kind            `json:"kind,omitempty"`
	OwnerRole          *model.OwnerRole       `json:"owner_role,omitempty"`
	Priority           *model.Priority        `json:"priority,omitempty"`
	Difficulty         *model.Difficulty      `json:"difficulty,omitempty"`
	FileRefs           *[]string              `json:"file_refs,omitempty"`
	VerifyCmds         *[]string              `json:"verify_cmds,omitempty"`
	FileScopePolicy    *model.FileScopePolicy `json:"file_scope_policy,omitempty"`
	Tags               *[]string              `json:"tags,omitempty"`
	Refs               []InlineRefInput       `json:"refs,omitempty"`
	Resolution         *string                `json:"resolution,omitempty"`
	SortOrder          *float64               `json:"sort_order,omitempty"`
	ClearUpdate        bool                   `json:"clear_update,omitempty"`
	ExpectedVersion    *int64                 `json:"expected_version,omitempty"`
	// ReviewAfter sets (YYYY-MM-DD) or clears ("") the review date of a blocked task.
	ReviewAfter *string         `json:"review_after,omitempty"`
	ActorRole   model.OwnerRole `json:"-"`
	ActorName   string          `json:"-"`
}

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
		return model.NewAppError(model.ErrCodeValidation, "subtask entry cannot be null", "")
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

// TreeOptions configures GetTreeWithOptions filtering and depth trimming.
type TreeOptions struct {
	ProjectKey      string
	RootRef         string
	MaxDepth        *int
	Status          *model.Status
	IncludeRolledUp bool
}

// ListTasksFilter defines filters for ListTasks.
type ListTasksFilter struct {
	ProjectKey      string
	AllProjects     bool
	Status          *model.Status
	OwnerRole       *model.OwnerRole
	Kind            *model.Kind
	ParentRef       string
	TopLevel        bool
	Tag             string
	NeedsUpdate     *bool
	ReadyOnly       bool
	BlockedOnly     bool
	LeavesOnly      bool
	Priority        *model.Priority
	Difficulty      *model.Difficulty
	IncludeRolledUp bool
}

// newTaskFields is what CreateTask and BatchCreateTasks validate for every new task.
type newTaskFields struct {
	Title              string
	Description        string
	AcceptanceCriteria string
	Kind               model.Kind
	OwnerRole          model.OwnerRole
	Priority           *model.Priority
	Difficulty         model.Difficulty
	FileRefs           []string
	VerifyCmds         []string
	FileScopePolicy    model.FileScopePolicy
	SortOrder          *float64
}

// validNewTask is a newTaskFields after defaults and validation.
type validNewTask struct {
	title, description, acceptance string
	kind                           model.Kind
	owner                          model.OwnerRole
	prio                           model.Priority
	diff                           model.Difficulty
	scopePolicy                    model.FileScopePolicy
	fileRefs, verifyCmds           []string
	sortOrder                      *float64
}

// validateNewTask applies defaults and validates f. prefix ("tasks[2]: ") names the batch
// item in error messages; it is empty for a single task.
func validateNewTask(f newTaskFields, prefix string) (validNewTask, error) {
	title := strings.TrimSpace(f.Title)
	if title == "" {
		msg := "task title is required"
		if prefix != "" {
			msg = prefix + "title is required"
		}
		return validNewTask{}, model.NewAppError(model.ErrCodeValidation, msg, "")
	}
	kind := f.Kind
	if kind == "" {
		kind = model.KindTask
	}
	if !kind.Valid() {
		return validNewTask{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%sinvalid kind %q", prefix, kind), "Valid kinds: task, decision, question, bug, chore, epic.")
	}
	owner := f.OwnerRole
	if owner == "" {
		owner = model.OwnerAgent
	}
	if !owner.Valid() {
		return validNewTask{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%sinvalid owner_role %q", prefix, owner), "Valid values: agent, user.")
	}
	prio := model.PriorityMedium
	if f.Priority != nil {
		prio = *f.Priority
	}
	if !prio.Valid() {
		return validNewTask{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%sinvalid priority %d", prefix, prio), "Priority must be 0 (critical), 1 (high), 2 (medium), or 3 (low).")
	}
	diff, err := model.NormalizeDifficulty(string(f.Difficulty))
	if err != nil {
		return validNewTask{}, err
	}
	scopePolicy, err := model.NormalizeFileScopePolicy(string(f.FileScopePolicy))
	if err != nil {
		return validNewTask{}, err
	}
	return validNewTask{
		title:       title,
		description: strings.TrimSpace(f.Description),
		acceptance:  strings.TrimSpace(f.AcceptanceCriteria),
		kind:        kind,
		owner:       owner,
		prio:        prio,
		diff:        diff,
		scopePolicy: scopePolicy,
		fileRefs:    f.FileRefs,
		verifyCmds:  f.VerifyCmds,
		sortOrder:   f.SortOrder,
	}, nil
}

// insertNewTaskTx inserts v as a todo task numbered taskNum (its sort order too, unless
// v sets one) and returns its id. The caller advances projects.next_task_num.
func insertNewTaskTx(ctx context.Context, tx *Tx, projID int64, taskNum int64, key string, parentID any, v validNewTask, now string) (int64, error) {
	sortOrder := float64(taskNum)
	if v.sortOrder != nil {
		sortOrder = *v.sortOrder
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO tasks(
			project_id, task_num, key, parent_id, title, description, acceptance_criteria,
			kind, status, owner_role, priority, difficulty, file_refs, verify_cmds, file_scope_policy, sort_order, version, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'todo', ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
	`, projID, taskNum, key, parentID, v.title, v.description, v.acceptance,
		string(v.kind), string(v.owner), int(v.prio), string(v.diff),
		marshalFileRefs(v.fileRefs), marshalVerifyCmds(v.verifyCmds), string(v.scopePolicy), sortOrder, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// resolveCreateTargetTx resolves the project and optional parent a new task goes in. With
// no project key the parent's project is used; the parent must be in the same project.
func resolveCreateTargetTx(ctx context.Context, tx *Tx, projectKey, parentRef string) (model.Project, *model.Task, error) {
	var proj model.Project
	var parentTask *model.Task
	if strings.TrimSpace(parentRef) != "" {
		par, err := resolveTaskTx(ctx, tx, projectKey, parentRef)
		if err != nil {
			return proj, nil, err
		}
		if err := ensureNotInCancelledTx(ctx, tx, par, "cannot add subtask under"); err != nil {
			return proj, nil, err
		}
		parentTask = &par
		if strings.TrimSpace(projectKey) == "" {
			if proj, err = resolveProjectTx(ctx, tx, par.ProjectKey); err != nil {
				return proj, nil, err
			}
		}
	}
	if proj.ID == 0 {
		p, err := resolveProjectTx(ctx, tx, projectKey)
		if err != nil {
			return proj, nil, err
		}
		proj = p
	}
	if err := ensureWritableProject(proj); err != nil {
		return proj, nil, err
	}
	if parentTask != nil && parentTask.ProjectID != proj.ID {
		return proj, nil, model.NewAppError(
			model.ErrCodeValidation,
			fmt.Sprintf("parent %s belongs to project %s, not %s", parentTask.Key, parentTask.ProjectKey, proj.Key),
			"Subtasks must belong to the same project as their parent.",
		)
	}
	return proj, parentTask, nil
}

// addCreateDependenciesTx makes the new task taskID depend on each of depRefs.
func addCreateDependenciesTx(ctx context.Context, tx *Tx, projKey string, taskID int64, depRefs []string, now string) error {
	for _, depRef := range depRefs {
		if strings.TrimSpace(depRef) == "" {
			continue
		}
		depTask, err := resolveWritableTaskTx(ctx, tx, projKey, depRef)
		if err != nil {
			return err
		}
		if depTask.Status == model.StatusCancelled {
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("cannot depend on cancelled task %s", depTask.Key),
				"Reopen the prerequisite task first or leave it out of depends_on.",
			)
		}
		if err := validateCombinedGraphTx(ctx, tx, &[2]int64{taskID, depTask.ID}, nil); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO task_dependencies(task_id, depends_on_id, created_at)
			VALUES (?, ?, ?)
		`, taskID, depTask.ID, now); err != nil {
			return err
		}
	}
	return nil
}

// addCreateRefsTx records the new task's inline refs and reports whether one of them is
// discovered_from.
func addCreateRefsTx(ctx context.Context, tx *Tx, projKey string, taskID int64, key string, refs []normalizedInlineRef, now string) (bool, error) {
	hasDiscoveredFrom := false
	for _, r := range refs {
		toTask, err := resolveTaskTx(ctx, tx, projKey, r.to)
		if err != nil {
			return false, err
		}
		if err := upsertReferenceTx(ctx, tx, taskID, toTask.ID, key, r.rt, r.note, now); err != nil {
			return false, err
		}
		if r.rt == model.RelDiscoveredFrom {
			hasDiscoveredFrom = true
		}
	}
	return hasDiscoveredFrom, nil
}

// CreateTask creates a new task (and optional tags/dependencies), reopening any done ancestors.
func (s *Store) CreateTask(ctx context.Context, in CreateTaskInput) (model.Task, error) {
	v, err := validateNewTask(newTaskFields{
		Title: in.Title, Description: in.Description, AcceptanceCriteria: in.AcceptanceCriteria,
		Kind: in.Kind, OwnerRole: in.OwnerRole, Priority: in.Priority, Difficulty: in.Difficulty,
		FileRefs: in.FileRefs, VerifyCmds: in.VerifyCmds, FileScopePolicy: in.FileScopePolicy, SortOrder: in.SortOrder,
	}, "")
	if err != nil {
		return model.Task{}, err
	}
	normRefs, err := normalizeInlineRefs(in.Refs)
	if err != nil {
		return model.Task{}, err
	}

	actorRole, actorName := normalizeActor(in.ActorRole, in.ActorName)

	var outKey string
	err = s.withTx(ctx, func(tx *Tx) error {
		proj, parentTask, err := resolveCreateTargetTx(ctx, tx, in.ProjectKey, in.ParentRef)
		if err != nil {
			return err
		}
		var parentID any
		var parents []int64
		if parentTask != nil {
			parentID, parents = parentTask.ID, []int64{parentTask.ID}
		}
		if err := guardHeldTx(ctx, tx, parents, model.OwnerRole(actorRole), "add a subtask to"); err != nil {
			return err
		}

		return keepUserQueueTx(ctx, tx, model.OwnerRole(actorRole), parents, func() error {
			taskNum := proj.NextTaskNum
			key := fmt.Sprintf("%s-%d", proj.Key, taskNum)
			now := nowUTC()

			if _, err := tx.ExecContext(ctx, `
			UPDATE projects SET next_task_num = next_task_num + 1, updated_at = ? WHERE id = ?
		`, now, proj.ID); err != nil {
				return err
			}

			taskID, err := insertNewTaskTx(ctx, tx, proj.ID, taskNum, key, parentID, v, now)
			if err != nil {
				return err
			}
			if err := reconcileInheritedStalenessTx(ctx, tx, taskID, nil); err != nil {
				return err
			}

			if len(in.Tags) > 0 {
				if err := setTaskTagsTx(ctx, tx, proj.ID, taskID, in.Tags); err != nil {
					return err
				}
			}

			if err := addCreateDependenciesTx(ctx, tx, proj.Key, taskID, in.DependsOn, now); err != nil {
				return err
			}
			hasDiscoveredFrom, err := addCreateRefsTx(ctx, tx, proj.Key, taskID, key, normRefs, now)
			if err != nil {
				return err
			}

			if !in.DisableAutoDiscoveredFrom && !hasDiscoveredFrom && model.OwnerRole(actorRole) == model.OwnerAgent {
				if err := autoLinkDiscoveredFromTx(ctx, tx, proj.ID, taskID, parentTask, now); err != nil {
					return err
				}
			}

			if parentTask != nil {
				if _, _, err := syncAncestorsTx(ctx, tx, &parentTask.ID, actorRole, actorName); err != nil {
					return err
				}
			}

			if err := logActivityTx(ctx, tx, proj.ID, &taskID, actorRole, actorName, "task_created", map[string]any{
				"key":        key,
				"title":      v.title,
				"owner":      v.owner,
				"kind":       v.kind,
				"difficulty": v.diff,
			}); err != nil {
				return err
			}

			outKey = key
			return nil
		})
	})
	if err != nil {
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, in.ProjectKey, outKey)
	if err != nil {
		return model.Task{}, err
	}
	return detail.Task, nil
}

type normalizedInlineRef struct {
	to   string
	rt   model.RelationType
	note string
}

func normalizeInlineRefs(refs []InlineRefInput) ([]normalizedInlineRef, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	out := make([]normalizedInlineRef, 0, len(refs))
	for _, r := range refs {
		to := strings.TrimSpace(r.To)
		if to == "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "reference target 'to' is required", "Pass a target task key (or @tmp_id in batch/split).")
		}
		rt := model.RelationType(strings.TrimSpace(string(r.RelationType)))
		if rt == "" {
			rt = model.RelRelated
		}
		if !rt.Valid() {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid relation type %q", r.RelationType), "Valid types: related, see_also, supersedes, informed_by, duplicates, discovered_from.")
		}
		out = append(out, normalizedInlineRef{to: to, rt: rt, note: strings.TrimSpace(r.Note)})
	}
	return out, nil
}

func autoLinkDiscoveredFromTx(ctx context.Context, tx *Tx, projectID, newTaskID int64, parentTask *model.Task, now string) error {
	current, err := currentLeafTx(ctx, tx, projectID, newTaskID)
	if err != nil || current == 0 || (parentTask != nil && parentTask.ID == current) {
		return err
	}
	return insertDiscoveredFromTx(ctx, tx, newTaskID, current, now)
}

// currentLeafTx returns the one leaf task in progress (the caller's own, when it is a named
// agent), leaving out the task exclude, or 0 when there is none or more than one.
func currentLeafTx(ctx context.Context, tx *Tx, projectID, exclude int64) (int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT t.id
		FROM tasks t
		WHERE t.project_id = ? AND t.status = 'in_progress' AND t.id != ?
		  AND NOT EXISTS (
		    SELECT 1 FROM tasks c WHERE c.parent_id = t.id AND c.status NOT IN ('done', 'cancelled')
		  )
		  AND (? = '' OR t.id IN (SELECT c.task_id FROM task_claims c JOIN agents a ON a.id = c.agent_id WHERE LOWER(a.name) = LOWER(?) AND a.left_at IS NULL))
		LIMIT 2
	`, projectID, exclude, AgentFrom(ctx), AgentFrom(ctx))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil || len(ids) != 1 {
		return 0, err
	}
	return ids[0], nil
}

func insertDiscoveredFromTx(ctx context.Context, tx *Tx, fromID, toID int64, now string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO task_references(from_task_id, to_task_id, relation_type, note, created_at)
		VALUES (?, ?, 'discovered_from', '', ?)
	`, fromID, toID, now)
	return err
}

func upsertReferenceTx(ctx context.Context, tx *Tx, fromID, toID int64, fromKey string, rt model.RelationType, note, now string) error {
	if fromID == toID {
		return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s cannot reference itself", fromKey), "")
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_references(from_task_id, to_task_id, relation_type, note, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(from_task_id, to_task_id, relation_type) DO UPDATE SET note = excluded.note
	`, fromID, toID, string(rt), note, now)
	return err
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
			return 0, "", "", model.NewAppError(model.ErrCodeValidation, "empty symbolic reference '@'", "")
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

// DescendantTasks returns every task under ref (not ref itself), parents before their
// children. The landing verify gate of a parent task runs their verify_cmds (PTM-533).
func (s *Store) DescendantTasks(ctx context.Context, projectKey, ref string) ([]model.Task, error) {
	var out []model.Task
	err := s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		out, err = queryTasksTx(ctx, tx, `
			WITH RECURSIVE sub(id, depth) AS (
				SELECT id, 1 FROM tasks WHERE parent_id = ?
				UNION SELECT c.id, sub.depth + 1 FROM tasks c JOIN sub ON c.parent_id = sub.id
			)
			SELECT `+taskSelectCols+taskFromJoins+` JOIN sub ON sub.id = t.id
			ORDER BY sub.depth, t.sort_order, t.task_num`, t.ID)
		return err
	})
	if out == nil {
		out = []model.Task{}
	}
	return out, err
}

// TaskAncestors returns the tasks above ref, nearest parent first (empty for a top-level
// task). Hierarchical task branches (PTM-529) build a child's branch chain from it.
func (s *Store) TaskAncestors(ctx context.Context, projectKey, ref string) ([]model.Task, error) {
	var out []model.Task
	err := s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		seen := map[int64]bool{t.ID: true}
		cur := t.ParentID
		for cur != nil && !seen[*cur] { // never loop on a corrupt cycle
			seen[*cur] = true
			anc, err := scanTaskByQuery(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.id = ?`, *cur)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return err
			}
			out = append(out, anc)
			cur = anc.ParentID
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []model.Task{}
	}
	return out, nil
}

// GetTask returns a task and its direct children, dependencies, dependents, references, and comments.
func (s *Store) GetTask(ctx context.Context, projectKey, ref string) (model.TaskDetail, error) {
	var detail model.TaskDetail
	err := s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		tasks := []model.Task{t}
		if err := loadTagsForTasksTx(ctx, tx, tasks); err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}
		if err := loadWaitChecksTx(ctx, tx, tasks); err != nil {
			return err
		}
		detail.Task = tasks[0]

		children, err := queryTasksTx(ctx, tx, `
			SELECT `+taskSelectCols+taskFromJoins+`
			WHERE t.parent_id = ?
			ORDER BY t.sort_order ASC, t.task_num ASC
		`, t.ID)
		if err != nil {
			return err
		}
		if err := loadTagsForTasksTx(ctx, tx, children); err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, children); err != nil {
			return err
		}
		if children == nil {
			children = []model.Task{}
		}
		detail.Children = children

		deps, err := loadDirectDependenciesTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		detail.Dependencies = deps

		dependents, err := loadDirectDependentsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		detail.Dependents = dependents

		refs, refBy, err := loadReferencesForTaskTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		detail.References = refs
		detail.ReferencedBy = refBy
		if detail.StaleWhen, detail.MakesStale, err = loadRulesForTaskTx(ctx, tx, t.ID); err != nil {
			return err
		}

		comments, err := loadCommentsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		detail.Comments = comments

		telemetry, err := loadTaskTelemetrySummaryTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		detail.Telemetry = telemetry
		return nil
	})
	return detail, err
}

// conditionsTx is the SQL for the filter's own fields, on t; the scope (ProjectKey, AllProjects)
// and IncludeRolledUp are the caller's. keep applies the rest.
func (f ListTasksFilter) conditionsTx(ctx context.Context, tx *Tx) (where []string, args []any, err error) {
	if f.Status != nil {
		where = append(where, "t.status = ?")
		args = append(args, string(*f.Status))
	}
	if f.OwnerRole != nil {
		where = append(where, "t.owner_role = ?")
		args = append(args, string(*f.OwnerRole))
	}
	if f.Kind != nil {
		where = append(where, "t.kind = ?")
		args = append(args, string(*f.Kind))
	}
	if f.Priority != nil {
		where = append(where, "t.priority = ?")
		args = append(args, int(*f.Priority))
	}
	if f.Difficulty != nil {
		where = append(where, "t.difficulty = ?")
		args = append(args, string(*f.Difficulty))
	}
	if f.NeedsUpdate != nil {
		if *f.NeedsUpdate {
			where = append(where, "t.needs_update = 1")
		} else {
			where = append(where, "t.needs_update = 0")
		}
	}
	if f.TopLevel {
		where = append(where, "t.parent_id IS NULL")
	} else if strings.TrimSpace(f.ParentRef) != "" {
		par, err := resolveTaskTx(ctx, tx, f.ProjectKey, f.ParentRef)
		if err != nil {
			return nil, nil, err
		}
		where = append(where, "t.parent_id = ?")
		args = append(args, par.ID)
	}
	if strings.TrimSpace(f.Tag) != "" {
		where = append(where, `EXISTS (
			SELECT 1 FROM task_tags tt JOIN tags tg ON tg.id = tt.tag_id
			WHERE tt.task_id = t.id AND LOWER(tg.name) = LOWER(?)
		)`)
		args = append(args, strings.TrimSpace(f.Tag))
	}
	return where, args, nil
}

// keep returns the tasks that pass the filters on computed state.
func (f ListTasksFilter) keep(tasks []model.Task) []model.Task {
	out := make([]model.Task, 0, len(tasks))
	for _, t := range tasks {
		if f.LeavesOnly && !t.IsLeaf {
			continue
		}
		if f.ReadyOnly && t.EffectiveState != model.EffectiveReady {
			continue
		}
		if f.BlockedOnly && t.EffectiveState != model.EffectiveBlockedByDeps && t.EffectiveState != model.EffectiveBlockedExternal {
			continue
		}
		out = append(out, t)
	}
	return out
}

// ListTasks returns tasks matching the provided filter criteria.
func (s *Store) ListTasks(ctx context.Context, f ListTasksFilter) ([]model.Task, error) {
	var out []model.Task
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where := []string{ownedBy}
		args := []any{tx.userID}

		if !f.AllProjects {
			if strings.TrimSpace(f.ProjectKey) == "" && strings.TrimSpace(f.ParentRef) != "" {
				par, err := resolveTaskTx(ctx, tx, "", f.ParentRef)
				if err != nil {
					return err
				}
				where = append(where, "t.project_id = ?")
				args = append(args, par.ProjectID)
			} else {
				p, err := resolveProjectTx(ctx, tx, f.ProjectKey)
				if err != nil {
					return err
				}
				where = append(where, "t.project_id = ?")
				args = append(args, p.ID)
			}
		} else {
			where = append(where, "p.archived = 0")
		}
		conds, condArgs, err := f.conditionsTx(ctx, tx)
		if err != nil {
			return err
		}
		where, args = append(where, conds...), append(args, condArgs...)
		if !f.IncludeRolledUp && strings.TrimSpace(f.ParentRef) == "" {
			where = append(where, "t.rolled_up_into_id IS NULL")
		}

		q := `SELECT ` + taskSelectCols + taskFromJoins
		if len(where) > 0 {
			q += " WHERE " + strings.Join(where, " AND ")
		}
		q += " ORDER BY t.priority ASC, t.sort_order ASC, t.task_num ASC"

		tasks, err := queryTasksTx(ctx, tx, q, args...)
		if err != nil {
			return err
		}
		if err := loadTagsForTasksTx(ctx, tx, tasks); err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}

		out = f.keep(tasks)
		return nil
	})
	return out, err
}

// GetTree builds the hierarchical task tree for a project (or rooted under a specific task).
func (s *Store) GetTree(ctx context.Context, projectKey string, rootRef string) ([]*model.TaskNode, error) {
	return s.GetTreeWithOptions(ctx, TreeOptions{
		ProjectKey: projectKey,
		RootRef:    rootRef,
	})
}

// GetTreeWithOptions builds the hierarchical task tree with optional status filtering and depth trimming.
func (s *Store) GetTreeWithOptions(ctx context.Context, opts TreeOptions) ([]*model.TaskNode, error) {
	if opts.MaxDepth != nil && *opts.MaxDepth < 0 {
		return nil, model.NewAppError(model.ErrCodeValidation, "max_depth must be >= 0", "")
	}
	if opts.Status != nil && !opts.Status.Valid() {
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid status %q", *opts.Status), "Valid: todo, in_progress, blocked, done, cancelled.")
	}

	var roots []*model.TaskNode
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var tasks []model.Task
		var rootParentID *int64

		if strings.TrimSpace(opts.RootRef) != "" {
			rootTask, err := resolveTaskTx(ctx, tx, opts.ProjectKey, opts.RootRef)
			if err != nil {
				return err
			}
			tasks, err = queryTasksTx(ctx, tx, `
				SELECT `+taskSelectCols+taskFromJoins+`
				WHERE t.project_id = ?
				ORDER BY t.sort_order ASC, t.task_num ASC
			`, rootTask.ProjectID)
			if err != nil {
				return err
			}
			rootParentID = &rootTask.ID
		} else {
			p, err := resolveProjectTx(ctx, tx, opts.ProjectKey)
			if err != nil {
				return err
			}
			extra := ""
			if !opts.IncludeRolledUp {
				extra = " AND t.rolled_up_into_id IS NULL"
			}
			tasks, err = queryTasksTx(ctx, tx, `
				SELECT `+taskSelectCols+taskFromJoins+`
				WHERE t.project_id = ?`+extra+`
				ORDER BY t.sort_order ASC, t.task_num ASC
			`, p.ID)
			if err != nil {
				return err
			}
		}

		if err := loadTagsForTasksTx(ctx, tx, tasks); err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}

		nodes := make(map[int64]*model.TaskNode, len(tasks))
		for _, t := range tasks {
			tc := t
			nodes[t.ID] = &model.TaskNode{Task: tc, Children: []*model.TaskNode{}}
		}
		for _, t := range tasks {
			node := nodes[t.ID]
			if t.ParentID != nil {
				if pNode, ok := nodes[*t.ParentID]; ok {
					pNode.Children = append(pNode.Children, node)
				}
			}
		}

		if rootParentID != nil {
			if n, ok := nodes[*rootParentID]; ok {
				roots = []*model.TaskNode{n}
			} else {
				roots = []*model.TaskNode{}
			}
		} else {
			roots = []*model.TaskNode{}
			for _, t := range tasks {
				if t.ParentID == nil {
					roots = append(roots, nodes[t.ID])
				}
			}
		}

		if opts.Status != nil {
			var filterByStatus func([]*model.TaskNode) []*model.TaskNode
			filterByStatus = func(list []*model.TaskNode) []*model.TaskNode {
				out := make([]*model.TaskNode, 0, len(list))
				for _, n := range list {
					keptChildren := filterByStatus(n.Children)
					if n.Status == *opts.Status || len(keptChildren) > 0 {
						n.Children = keptChildren
						out = append(out, n)
					}
				}
				return out
			}
			roots = filterByStatus(roots)
		}

		if opts.MaxDepth != nil {
			var trimDepth func([]*model.TaskNode, int)
			trimDepth = func(list []*model.TaskNode, depth int) {
				for _, n := range list {
					if depth >= *opts.MaxDepth {
						n.Children = []*model.TaskNode{}
						continue
					}
					trimDepth(n.Children, depth+1)
				}
			}
			trimDepth(roots, 0)
		}

		return nil
	})
	return roots, err
}

func checkVersion(t model.Task, expected int64) error {
	if t.Version == expected {
		return nil
	}
	return model.NewAppError(
		model.ErrCodeVersionMismatch,
		fmt.Sprintf("version conflict on %s: expected %d, actual %d", t.Key, expected, t.Version),
		"Fetch the latest task state and retry.",
	)
}

// CheckTaskVersion refuses with VERSION_MISMATCH when the task is not at version expected: the
// check of expected_version for a change made of several store calls.
func (s *Store) CheckTaskVersion(ctx context.Context, projectKey, ref string, expected int64) error {
	return s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		return checkVersion(t, expected)
	})
}

// checkTaskUpdateAllowed enforces expected_version and the for:user guardrails of UpdateTask.
func checkTaskUpdateAllowed(t model.Task, in UpdateTaskInput) error {
	if in.ExpectedVersion != nil {
		if err := checkVersion(t, *in.ExpectedVersion); err != nil {
			return err
		}
	}
	if in.Resolution != nil || in.Kind != nil {
		if err := guardUserOwned(t, in.ActorRole, "have its resolution or kind changed"); err != nil {
			return err
		}
	}
	if t.OwnerRole == model.OwnerUser && in.OwnerRole != nil && *in.OwnerRole != model.OwnerUser && in.ActorRole != model.OwnerUser {
		return model.NewAppError(
			model.ErrCodeGuardrailUserTask,
			fmt.Sprintf("%s is assigned to user and cannot be reassigned to %s by an agent", t.Key, *in.OwnerRole),
			"Only the user can reassign a for:user task.",
		)
	}
	return nil
}

// applyTaskUpdateFields validates the fields set in in and copies them onto t.
func applyTaskUpdateFields(t *model.Task, in UpdateTaskInput) error {
	if in.Title != nil {
		title := strings.TrimSpace(*in.Title)
		if title == "" {
			return model.NewAppError(model.ErrCodeValidation, "task title cannot be empty", "")
		}
		t.Title = title
	}
	if in.Description != nil {
		t.Description = strings.TrimSpace(*in.Description)
	}
	if in.AcceptanceCriteria != nil {
		t.AcceptanceCriteria = strings.TrimSpace(*in.AcceptanceCriteria)
	}
	if in.Kind != nil {
		if !in.Kind.Valid() {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid kind %q", *in.Kind), "")
		}
		t.Kind = *in.Kind
	}
	if in.OwnerRole != nil {
		if !in.OwnerRole.Valid() {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid owner_role %q", *in.OwnerRole), "")
		}
		t.OwnerRole = *in.OwnerRole
	}
	if in.Priority != nil {
		if !in.Priority.Valid() {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid priority %d", *in.Priority), "")
		}
		t.Priority = *in.Priority
	}
	if in.Difficulty != nil {
		d, err := model.NormalizeDifficulty(string(*in.Difficulty))
		if err != nil {
			return err
		}
		t.Difficulty = d
	}
	if in.FileRefs != nil {
		t.FileRefs = *in.FileRefs
	}
	if in.VerifyCmds != nil {
		t.VerifyCmds = *in.VerifyCmds
	}
	if in.FileScopePolicy != nil {
		p, err := model.NormalizeFileScopePolicy(string(*in.FileScopePolicy))
		if err != nil {
			return err
		}
		t.FileScopePolicy = p
	}
	if in.Resolution != nil {
		t.Resolution = strings.TrimSpace(*in.Resolution)
	}
	if in.SortOrder != nil {
		t.SortOrder = *in.SortOrder
	}
	if in.ReviewAfter != nil {
		d, err := NormalizeReviewDate(*in.ReviewAfter)
		if err != nil {
			return err
		}
		if d != "" && t.Status != model.StatusBlocked {
			return model.NewAppError(model.ErrCodeValidation,
				fmt.Sprintf("%s is %s; review_after only applies to blocked tasks", t.Key, t.Status),
				fmt.Sprintf("Block it with a reason and review date (ptm_update {task: %q, action: \"block\", reason, review_after}), or add a dependency on the work it waits for.", t.Key))
		}
		t.ReviewAfter = d
	}
	return nil
}

// writeUpdatedTaskTx stores t's editable columns, clearing needs_update when clearUpdate.
func writeUpdatedTaskTx(ctx context.Context, tx *Tx, t model.Task, clearUpdate bool, now string) error {
	needsUpdateInt := 0
	if t.NeedsUpdate {
		needsUpdateInt = 1
	}
	var staleSrc any
	if t.NeedsUpdateSource != "" {
		staleSrc = string(t.NeedsUpdateSource)
	}
	var originID any
	if t.NeedsUpdateOriginID != nil {
		originID = *t.NeedsUpdateOriginID
	}
	var staleAt any
	if t.NeedsUpdateAt != "" {
		staleAt = t.NeedsUpdateAt
	}
	if clearUpdate {
		needsUpdateInt = 0
		staleSrc = nil
		originID = nil
		t.NeedsUpdateReason = ""
		staleAt = nil
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET title = ?, description = ?, acceptance_criteria = ?, kind = ?, owner_role = ?,
		    priority = ?, difficulty = ?, file_refs = ?, verify_cmds = ?, file_scope_policy = ?, resolution = ?, sort_order = ?,
		    needs_update = ?, needs_update_source = ?, needs_update_origin_id = ?,
		    needs_update_reason = ?, needs_update_at = ?, review_after = ?,
		    version = version + 1, updated_at = ?
		WHERE id = ?
	`, t.Title, t.Description, t.AcceptanceCriteria, string(t.Kind), string(t.OwnerRole),
		int(t.Priority), string(t.Difficulty), marshalFileRefs(t.FileRefs), marshalVerifyCmds(t.VerifyCmds), string(t.FileScopePolicy), t.Resolution, t.SortOrder,
		needsUpdateInt, staleSrc, originID, t.NeedsUpdateReason, staleAt, t.ReviewAfter,
		now, t.ID); err != nil {
		return err
	}
	return nil
}

// taskUpdatedPayload is the activity log's record of an update: the fields that changed, and for
// those that hold the plan what they held before, so a careless overwrite can be undone (PTM-899).
type taskUpdatedPayload struct {
	Key         string         `json:"key"`
	ClearUpdate bool           `json:"clear_update"`
	Fields      []string       `json:"fields,omitempty"`
	Previous    map[string]any `json:"previous,omitempty"`
}

// taskTextChanges compares two versions of a task, but for its tags and references.
func taskTextChanges(before, after model.Task) (fields []string, previous map[string]any) {
	previous = map[string]any{}
	for _, f := range []struct {
		name     string
		was, is  any
		keepPrev bool
	}{
		{"title", before.Title, after.Title, true},
		{"description", before.Description, after.Description, true},
		{"acceptance_criteria", before.AcceptanceCriteria, after.AcceptanceCriteria, true},
		{"resolution", before.Resolution, after.Resolution, true},
		{"kind", before.Kind, after.Kind, false},
		{"owner_role", before.OwnerRole, after.OwnerRole, false},
		{"priority", before.Priority, after.Priority, false},
		{"difficulty", before.Difficulty, after.Difficulty, false},
		{"file_scope_policy", before.FileScopePolicy, after.FileScopePolicy, false},
		{"sort_order", before.SortOrder, after.SortOrder, false},
		{"review_after", before.ReviewAfter, after.ReviewAfter, false},
	} {
		if f.was == f.is {
			continue
		}
		fields = append(fields, f.name)
		if f.keepPrev {
			previous[f.name] = f.was
		}
	}
	for _, f := range []struct {
		name    string
		was, is []string
	}{{"file_refs", before.FileRefs, after.FileRefs}, {"verify_cmds", before.VerifyCmds, after.VerifyCmds}} {
		if !slices.Equal(f.was, f.is) {
			fields = append(fields, f.name)
			previous[f.name] = append([]string{}, f.was...)
		}
	}
	return fields, previous
}

// UpdateTask applies partial updates to a task, optionally clearing needs_update atomically.
func (s *Store) UpdateTask(ctx context.Context, projectKey, ref string, in UpdateTaskInput) (model.Task, error) {
	normRefs, err := normalizeInlineRefs(in.Refs)
	if err != nil {
		return model.Task{}, err
	}
	actorRole, actorName := normalizeActor(in.ActorRole, in.ActorName)
	var updatedKey string

	err = s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := checkTaskUpdateAllowed(t, in); err != nil {
			return err
		}
		before := t
		if err := applyTaskUpdateFields(&t, in); err != nil {
			return err
		}
		if err := recordUserTaskEditTx(ctx, tx, before, t, actorRole, actorName); err != nil {
			return err
		}
		now := nowUTC()
		if err := writeUpdatedTaskTx(ctx, tx, t, in.ClearUpdate, now); err != nil {
			return err
		}

		fields, previous := taskTextChanges(before, t)
		if in.Tags != nil {
			tagged := []model.Task{before, t}
			if err := loadTagsForTasksTx(ctx, tx, tagged[:1]); err != nil {
				return err
			}
			if err := setTaskTagsTx(ctx, tx, t.ProjectID, t.ID, *in.Tags); err != nil {
				return err
			}
			if err := loadTagsForTasksTx(ctx, tx, tagged[1:]); err != nil {
				return err
			}
			if !slices.Equal(tagged[0].Tags, tagged[1].Tags) {
				fields = append(fields, "tags")
			}
		}

		for _, r := range normRefs {
			toTask, err := resolveTaskTx(ctx, tx, t.ProjectKey, r.to)
			if err != nil {
				return err
			}
			if err := upsertReferenceTx(ctx, tx, t.ID, toTask.ID, t.Key, r.rt, r.note, now); err != nil {
				return err
			}
		}
		if len(normRefs) > 0 {
			fields = append(fields, "refs")
		}

		if in.ClearUpdate {
			if _, _, err := maybeAutoCompleteTaskTx(ctx, tx, t.ID, actorRole, actorName); err != nil {
				return err
			}
		}

		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, actorRole, actorName, "task_updated", taskUpdatedPayload{
			Key: t.Key, ClearUpdate: in.ClearUpdate, Fields: fields, Previous: previous,
		}); err != nil {
			return err
		}
		updatedKey = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, updatedKey)
	if err != nil {
		return model.Task{}, err
	}
	return detail.Task, nil
}

// StartTask moves a ready leaf task to in_progress, enforcing agent/user and staleness guardrails.
func (s *Store) StartTask(ctx context.Context, projectKey, ref string, ackStale bool, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		tasks := []model.Task{t}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}
		t = tasks[0]

		if !t.IsLeaf {
			return model.NewAppError(
				model.ErrCodeGuardrailComposite,
				fmt.Sprintf("%s is a composite parent with %d open child task(s)", t.Key, t.ChildrenOpen),
				fmt.Sprintf("Pick an actionable leaf subtask: ptm_find {ready: true, parent: %q}.", t.Key),
			)
		}
		if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is assigned to user (%s)", t.Key, t.Kind),
				fmt.Sprintf("Present this task/question to the user. Once answered, record it with "+resolveHint+".", t.Key),
			)
		}
		if t.NeedsUpdate && !ackStale {
			return model.NewAppError(
				model.ErrCodeGuardrailStaleTask,
				fmt.Sprintf("%s is marked needs_update (%s)", t.Key, t.NeedsUpdateReason),
				fmt.Sprintf("Review and update the task spec first (ptm_update {task: %q, clear_stale: true}), or pass ack_stale: true.", t.Key),
			)
		}
		if t.Status == model.StatusDone || t.Status == model.StatusCancelled {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is already %s", t.Key, t.Status), fmt.Sprintf("Reopen it first with "+reopenHint+".", t.Key))
		}
		if t.EffectiveState == model.EffectiveBlockedExternal {
			return model.NewAppError(model.ErrCodeGuardrailBlocked, fmt.Sprintf("%s is blocked externally", t.Key), fmt.Sprintf("Unblock it first with ptm_update {task: %q, action: \"unblock\"}.", t.Key))
		}
		if len(t.BlockingDeps) > 0 {
			var keys []string
			for _, b := range t.BlockingDeps {
				keys = append(keys, b.Key)
			}
			return model.NewAppError(
				model.ErrCodeGuardrailBlocked,
				fmt.Sprintf("%s is blocked by unfinished dependencies: %s", t.Key, strings.Join(keys, ", ")),
				fmt.Sprintf("Complete blocking tasks first (or inspect them with ptm_show {task: %q, detail: \"full\"}).", t.Key),
			)
		}

		if err := claimTaskTx(ctx, tx, t, actorRole); err != nil {
			return err
		}

		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'in_progress', version = version + 1, updated_at = ? WHERE id = ?
		`, now, t.ID); err != nil {
			return err
		}

		if t.ParentID != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}

		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_started", map[string]any{
			"key": t.Key,
		}); err != nil {
			return err
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, key)
	return detail.Task, err
}

// checkCompletableTx refuses to complete t when an agent holds a for:user task, the task is
// stale without ackStale, blocked externally, has open children without completeChildren,
// or waits on unfinished dependencies.
func checkCompletableTx(ctx context.Context, tx *Tx, t model.Task, actorRole model.OwnerRole, completeChildren, ackStale bool) error {
	if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
		return model.NewAppError(
			model.ErrCodeGuardrailUserTask,
			fmt.Sprintf("%s is assigned to user and cannot be completed autonomously by an agent", t.Key),
			fmt.Sprintf("Present this task/question to the user and record their answer with "+resolveHint+".", t.Key),
		)
	}

	if t.NeedsUpdate && !ackStale {
		return model.NewAppError(
			model.ErrCodeGuardrailStaleTask,
			fmt.Sprintf("%s is marked needs_update (%s)", t.Key, t.NeedsUpdateReason),
			fmt.Sprintf("Review and update the task spec first (ptm_update {task: %q, clear_stale: true}), or pass ack_stale: true.", t.Key),
		)
	}

	extBlocked, err := hasBlockedAncestorOrSelfTx(ctx, tx, t.ID)
	if err != nil {
		return err
	}
	// The user can answer a question whatever became of the work around it (PTM-950).
	answer := t.OwnerRole == model.OwnerUser && t.Status != model.StatusBlocked
	if (extBlocked || t.EffectiveState == model.EffectiveBlockedExternal) && !answer {
		return model.NewAppError(
			model.ErrCodeGuardrailBlocked,
			fmt.Sprintf("%s is blocked externally and cannot be completed", t.Key),
			fmt.Sprintf("Unblock it first with ptm_update {task: %q, action: \"unblock\"}.", t.Key),
		)
	}

	if !t.IsLeaf && t.ChildrenOpen > 0 && !completeChildren {
		return model.NewAppError(
			model.ErrCodeGuardrailComposite,
			fmt.Sprintf("%s still has %d open child task(s)", t.Key, t.ChildrenOpen),
			"Complete all child subtasks first, or pass complete_children: true to mark the whole subtree done.",
		)
	}

	if len(t.BlockingDeps) > 0 {
		var keys []string
		for _, b := range t.BlockingDeps {
			keys = append(keys, b.Key)
		}
		return model.NewAppError(
			model.ErrCodeGuardrailBlocked,
			fmt.Sprintf("%s cannot be completed while dependencies are unfinished: %s", t.Key, strings.Join(keys, ", ")),
			"Complete the blocking dependencies first.",
		)
	}
	return nil
}

// guardHeldForCompletionTx is guardHeldTx for completing t, and with children its subtree. An
// agent passing by_user finishes what the user owns or started, but not another agent's task.
func guardHeldForCompletionTx(ctx context.Context, tx *Tx, t model.Task, byUser, completeChildren bool, callerRole model.OwnerRole) error {
	ids := []int64{t.ID}
	if completeChildren {
		descIDs, err := getDescendantIDsTx(ctx, tx, t.ID, false)
		if err != nil {
			return err
		}
		ids = append(ids, descIDs...)
	}
	if byUser {
		ctx = context.WithValue(ctx, byUserCtxKey{}, true)
	}
	return guardHeldTx(ctx, tx, ids, callerRole, "complete")
}

// completeDescendantsTx marks every open descendant of taskID done (complete_children) and
// returns the descendant ids.
func completeDescendantsTx(ctx context.Context, tx *Tx, taskID int64, actorRole model.OwnerRole, ackStale bool, now string) ([]int64, error) {
	descIDs, err := getDescendantIDsTx(ctx, tx, taskID, false)
	if err != nil || len(descIDs) == 0 {
		return nil, err
	}
	if err := validateSubtreeForCompletionTx(ctx, tx, taskID, descIDs, actorRole, ackStale); err != nil {
		return nil, err
	}
	for _, cid := range descIDs {
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET status = 'done', blocked_reason = '', review_after = '', wait_kind = '', wait_target = '', wait_then = '',
			    completed_at = COALESCE(NULLIF(completed_at,''), ?),
			    needs_update = 0, needs_update_source = NULL, needs_update_origin_id = NULL,
			    needs_update_reason = '', needs_update_at = NULL,
			    version = version + 1, updated_at = ?
			WHERE id = ? AND status NOT IN ('done', 'cancelled')
		`, now, now, cid); err != nil {
			return nil, err
		}
	}
	return descIDs, nil
}

// closeCompletionAttemptsTx closes the open attempts of t and its completed descendants. An
// agent leaf done with no open attempt gets a closed one, so its work is still counted.
func closeCompletionAttemptsTx(ctx context.Context, tx *Tx, t model.Task, descIDs []int64, now string) error {
	for _, cid := range descIDs {
		if _, err := closeOpenAttemptsTx(ctx, tx, cid, model.AttemptDone, now); err != nil {
			return err
		}
	}
	closed, err := closeOpenAttemptsTx(ctx, tx, t.ID, model.AttemptDone, now)
	if err != nil {
		return err
	}
	if closed == 0 && t.OwnerRole != model.OwnerUser && t.IsLeaf {
		ag, err := liveAgentFromCtxTx(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := insertClosedAttemptTx(ctx, tx, t, ag, model.AttemptDone, now, now, now); err != nil {
			return err
		}
	}
	return nil
}

// completionFileChecksTx fills res with the task's file_refs missing from the agent's
// checkout and the open tasks that share its files.
func completionFileChecksTx(ctx context.Context, tx *Tx, t model.Task, res *model.CompleteResult) error {
	if !skipFileRefCheck(ctx) {
		var root string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(root_path, '') FROM projects WHERE id = ?`, t.ProjectID).Scan(&root); err != nil {
			return err
		}
		if name := AgentFrom(ctx); name != "" {
			var wt string
			if err := tx.QueryRowContext(ctx, `SELECT worktree FROM agents WHERE owner_id = ? AND LOWER(name) = LOWER(?) AND left_at IS NULL`, tx.userID, name).Scan(&wt); err == nil && strings.TrimSpace(wt) != "" {
				// The agent's checkout is the only folder that can answer. If this host cannot
				// see it, root_path here is some other copy: skip the check (feedback #17).
				root = ""
				if isLocalDir(wt) {
					root = wt
				}
			}
		}
		res.MissingFileRefs = missingFileRefs(root, t.FileRefs)
	}
	exact, dirs, hubs, err := possiblyStaleTx(ctx, tx, t)
	if err != nil {
		return err
	}
	res.PossiblyStale = exact
	res.PossiblyStaleDirs = dirs
	res.SkippedHubFiles = hubs
	return nil
}

// propagateCompletionTx syncs the ancestors of a just-completed task, fires invalidation
// rules for the tasks completed directly, and records what that flagged and unblocked in res.
func propagateCompletionTx(ctx context.Context, tx *Tx, t model.Task, descIDs []int64, roleStr, nameStr string, res *model.CompleteResult) error {
	completedIDs := append([]int64{t.ID}, descIDs...)
	direct := completedIDs
	flaggedBefore := len(tx.ruleFlagged)
	if t.ParentID != nil {
		autoKeys, autoIDs, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr)
		if err != nil {
			return err
		}
		res.AutoCompleted = autoKeys
		completedIDs = append(completedIDs, autoIDs...)
	}

	// Auto-completed ancestors already fired their rules.
	if err := fireInvalidationRulesTx(ctx, tx, direct, roleStr, nameStr); err != nil {
		return err
	}
	res.FlaggedStale = append([]string(nil), tx.ruleFlagged[flaggedBefore:]...)

	unblocked, err := findNewlyUnblockedTx(ctx, tx, completedIDs)
	if err != nil {
		return err
	}
	res.NewlyUnblocked = unblocked
	return nil
}

// completionPayload is the task_completed activity payload.
func completionPayload(key, resText, recordedBy, roleStr string, res model.CompleteResult, completedChildren int) map[string]any {
	payload := map[string]any{
		"key":            key,
		"resolution":     resText,
		"auto_completed": res.AutoCompleted,
	}
	if recordedBy != roleStr {
		// An agent recorded this on the user's behalf (--by-user); keep who actually ran it.
		payload["recorded_by"] = recordedBy
	}
	if len(res.FlaggedStale) > 0 {
		payload["flagged_stale"] = res.FlaggedStale
	}
	if completedChildren > 0 {
		payload["completed_children"] = completedChildren
	}
	return payload
}

// CompleteTask marks a task done, records its resolution, auto-completes eligible parents,
// and returns newly unblocked downstream tasks.
func (s *Store) CompleteTask(ctx context.Context, projectKey, ref, resolution string, byUser, completeChildren, ackStale bool, actorRole model.OwnerRole, actorName string) (model.CompleteResult, error) {
	recordedBy, _ := normalizeActor(actorRole, actorName)
	callerRole := actorRole
	if byUser {
		actorRole = model.OwnerUser
	}
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var res model.CompleteResult
	var targetKey string

	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, completeChildren); err != nil {
			return err
		}
		tasks := []model.Task{t}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}
		t = tasks[0]

		if t.Status == model.StatusCancelled {
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("%s is cancelled and cannot be completed", t.Key),
				fmt.Sprintf("Reopen it first with "+reopenHint+".", t.Key),
			)
		}
		if t.Status == model.StatusDone && t.OwnerRole == model.OwnerUser {
			if actorRole != model.OwnerUser {
				return model.NewAppError(
					model.ErrCodeGuardrailUserTask,
					fmt.Sprintf("%s is already answered, and only the user can change the answer", t.Key),
					"If the user changed or refined their answer, record it with ptm_resolve (by_user: true): it is added to the resolution as a dated amendment.",
				)
			}
			if err := amendResolutionTx(ctx, tx, t, resolution, recordedBy, roleStr, nameStr); err != nil {
				return err
			}
			targetKey = t.Key
			return nil
		}
		if t.Status == model.StatusDone {
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("%s is already done", t.Key),
				fmt.Sprintf("Reopen it first with "+reopenHint+", or change its resolution with ptm_update {task: %q, resolution}.", t.Key, t.Key),
			)
		}

		if err := checkCompletableTx(ctx, tx, t, actorRole, completeChildren, ackStale); err != nil {
			return err
		}
		if err := guardHeldForCompletionTx(ctx, tx, t, byUser, completeChildren, callerRole); err != nil {
			return err
		}

		now := nowUTC()
		var completedDescIDs []int64
		if completeChildren {
			if completedDescIDs, err = completeDescendantsTx(ctx, tx, t.ID, actorRole, ackStale, now); err != nil {
				return err
			}
		}

		resText := t.Resolution
		if strings.TrimSpace(resolution) != "" {
			resText = strings.TrimSpace(resolution)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET status = 'done', resolution = ?, blocked_reason = '', review_after = '',
			    wait_kind = '', wait_target = '', wait_then = '',
			    completed_at = ?, needs_update = 0, needs_update_source = NULL,
			    needs_update_origin_id = NULL, needs_update_reason = '', needs_update_at = NULL,
			    version = version + 1, updated_at = ?
			WHERE id = ?
		`, resText, now, now, t.ID); err != nil {
			return err
		}
		if err := closeCompletionAttemptsTx(ctx, tx, t, completedDescIDs, now); err != nil {
			return err
		}

		if err := propagateCompletionTx(ctx, tx, t, completedDescIDs, roleStr, nameStr, &res); err != nil {
			return err
		}

		payload := completionPayload(t.Key, resText, recordedBy, roleStr, res, len(completedDescIDs))
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_completed", payload); err != nil {
			return err
		}

		if err := completionFileChecksTx(ctx, tx, t, &res); err != nil {
			return err
		}

		targetKey = t.Key
		return nil
	})
	if err != nil {
		return model.CompleteResult{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, targetKey)
	if err != nil {
		return model.CompleteResult{}, err
	}
	res.Task = detail.Task
	return res, nil
}

// guardUserOwned refuses an agent action on a for:user task. verb completes
// "<key> is assigned to user and cannot be <verb> by an agent".
func guardUserOwned(t model.Task, actorRole model.OwnerRole, verb string) error {
	if t.OwnerRole != model.OwnerUser || actorRole == model.OwnerUser {
		return nil
	}
	return model.NewAppError(
		model.ErrCodeGuardrailUserTask,
		fmt.Sprintf("%s is assigned to user and cannot be %s by an agent", t.Key, verb),
		"Present this task to the user; record their answer with ptm_resolve (by_user: true) once they reply.",
	)
}

// BlockOptions configures an external block.
type BlockOptions struct {
	Reason string
	// ReviewAfter is an optional YYYY-MM-DD date after which the block is due for review.
	ReviewAfter string
	// WaitKind and WaitTarget configure an optional self-clearing wait (date, gh_pr, gh_run).
	WaitKind   model.WaitKind
	WaitTarget string
	// WaitThen is what clearing the wait does: "" unblocks the task, model.WaitThenDone
	// completes it (a task waiting on its own pull request, PTM-472). Needs WaitKind.
	WaitThen string
}

// NormalizeReviewDate validates a YYYY-MM-DD review date ("" means none).
func NormalizeReviewDate(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	d, err := time.Parse("2006-01-02", v)
	if err != nil {
		return "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid review date %q", raw), "Use YYYY-MM-DD, e.g. 2027-01-15.")
	}
	return d.Format("2006-01-02"), nil
}

// Today returns the UTC calendar date used to decide which blocks are due for review and
// which date waits have passed. UTC, like every stored timestamp, so the answer does not
// depend on the server's time zone: a date is reached at 00:00 UTC.
func Today() string { return dateUTC(time.Now()) }

func dateUTC(t time.Time) string { return t.UTC().Format("2006-01-02") }

// BlockTask marks a task externally blocked with a reason.
func (s *Store) BlockTask(ctx context.Context, projectKey, ref, reason string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	return s.BlockTaskWithOptions(ctx, projectKey, ref, BlockOptions{Reason: reason}, actorRole, actorName)
}

// BlockTaskWithOptions marks a task externally blocked with a reason and optional review date / self-clearing wait.
func (s *Store) BlockTaskWithOptions(ctx context.Context, projectKey, ref string, opts BlockOptions, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	reason := strings.TrimSpace(opts.Reason)
	reviewAfter, err := NormalizeReviewDate(opts.ReviewAfter)
	if err != nil {
		return model.Task{}, err
	}
	waitKind, waitTarget, err := normalizeWait(opts.WaitKind, opts.WaitTarget)
	if err != nil {
		return model.Task{}, err
	}
	if waitKind != "" && reason == "" {
		reason = defaultWaitReason(waitKind, waitTarget)
	}
	if reason == "" {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, "block needs a reason", "Say what the task waits for, or pass wait_kind and wait_target for a self-clearing wait.")
	}
	waitThen := strings.TrimSpace(opts.WaitThen)
	if waitThen != "" && (waitThen != model.WaitThenDone || waitKind == "") {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid wait_then %q", opts.WaitThen), "wait_then done needs a wait_kind.")
	}
	if waitKind == model.WaitDate && reviewAfter == "" {
		reviewAfter = waitTarget
	}
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	err = s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, false); err != nil {
			return err
		}
		if err := guardUserOwned(t, actorRole, "blocked"); err != nil {
			return err
		}
		if err := guardHeldTx(ctx, tx, []int64{t.ID}, actorRole, "block"); err != nil {
			return err
		}
		if t.Status.IsTerminal() {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("cannot block %s because it is %s", t.Key, t.Status), "")
		}
		now := nowUTC()
		// Note who holds the task before the block drops the claim, so an unblock (manual or
		// a self-clearing wait) can give it back to them (PTM-501).
		var holderID sql.NullInt64
		if t.Status == model.StatusInProgress {
			if err := tx.QueryRowContext(ctx, `SELECT agent_id FROM task_claims WHERE task_id = ?`, t.ID).Scan(&holderID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'blocked', blocked_reason = ?, review_after = ?, wait_kind = ?, wait_target = ?, wait_then = ?, version = version + 1, updated_at = ? WHERE id = ?
		`, reason, reviewAfter, string(waitKind), waitTarget, waitThen, now, t.ID); err != nil {
			return err
		}
		if t.Status == model.StatusInProgress {
			if _, err := closeOpenAttemptsTx(ctx, tx, t.ID, model.AttemptBlocked, now); err != nil {
				return err
			}
		}
		if t.ParentID != nil {
			// Blocking the only in-progress child should drop the parent back to todo.
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}
		// Remember what the task was doing so unblock can restore it (PTM-61). Re-blocking a
		// blocked task keeps the status from the original block.
		prevStatus := t.Status
		var prevHolder int64
		if holderID.Valid {
			prevHolder = holderID.Int64
		}
		if prevStatus == model.StatusBlocked {
			if prevStatus, prevHolder, err = preBlockStateTx(ctx, tx, t.ID); err != nil {
				return err
			}
		}
		payload := map[string]any{
			"key":             t.Key,
			"reason":          reason,
			"previous_status": prevStatus,
		}
		if prevHolder != 0 {
			payload["previous_holder_id"] = prevHolder
		}
		if reviewAfter != "" {
			payload["review_after"] = reviewAfter
		}
		if waitKind != "" {
			payload["wait_kind"] = waitKind
			payload["wait_target"] = waitTarget
		}
		if waitThen != "" {
			payload["wait_then"] = waitThen
		}
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_blocked", payload); err != nil {
			return err
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, key)
	return detail.Task, err
}

// preBlockStateTx returns the status a task had before its most recent block, as recorded in
// the task_blocked activity payload, and the agent that held it then. Blocks recorded before
// PTM-61 have no status (todo); before PTM-501, no holder (0).
func preBlockStateTx(ctx context.Context, tx *Tx, taskID int64) (model.Status, int64, error) {
	var payload string
	err := tx.QueryRowContext(ctx, `
		SELECT payload_json FROM activity_log
		WHERE task_id = ? AND action = 'task_blocked'
		ORDER BY id DESC LIMIT 1
	`, taskID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return model.StatusTodo, 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	var p struct {
		PreviousStatus   model.Status `json:"previous_status"`
		PreviousHolderID int64        `json:"previous_holder_id"`
	}
	if json.Unmarshal([]byte(payload), &p) != nil || p.PreviousStatus == "" || p.PreviousStatus == model.StatusBlocked {
		return model.StatusTodo, 0, nil
	}
	return p.PreviousStatus, p.PreviousHolderID, nil
}

// restoreAfterUnblockTx runs after a block is cleared (status already set to todo): a leaf
// that was in_progress when blocked goes back to in_progress, and ancestors are re-synced so
// the parent picks its in_progress state back up.
func restoreAfterUnblockTx(ctx context.Context, tx *Tx, taskID int64, actorRole, actorName string) error {
	prev, prevHolder, err := preBlockStateTx(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if prev == model.StatusInProgress {
		res, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'in_progress'
			WHERE id = ? AND status = 'todo'
			  AND NOT EXISTS (SELECT 1 FROM tasks c WHERE c.parent_id = tasks.id AND c.status != 'cancelled')
		`, taskID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			now := nowUTC()
			// The task goes back to the agent that held it when it was blocked, if that agent
			// is still on the team; otherwise to the agent unblocking it, if named (PTM-501).
			ag, err := liveAgentByIDTx(ctx, tx, prevHolder)
			if err != nil {
				return err
			}
			if ag == nil {
				if ag, err = liveAgentFromCtxTx(ctx, tx); err != nil {
					return err
				}
			}
			var agentID any
			holder := "unnamed"
			if ag != nil {
				agentID, holder = ag.ID, ag.Name
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO task_claims(task_id, agent_id, holder, claimed_at)
				VALUES (?, ?, ?, ?)
			`, taskID, agentID, holder, now); err != nil {
				return err
			}
			t, err := scanTaskByQuery(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.id = ?`, taskID)
			if err != nil {
				return err
			}
			if err := openAttemptTx(ctx, tx, t, ag, now); err != nil {
				return err
			}
		}
	}
	var parentID sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT parent_id FROM tasks WHERE id = ?`, taskID).Scan(&parentID); err != nil {
		return err
	}
	if parentID.Valid {
		pid := parentID.Int64
		if _, _, err := syncAncestorsTx(ctx, tx, &pid, actorRole, actorName); err != nil {
			return err
		}
	}
	return nil
}

// UnblockTask clears an external block and restores the status the task had before it was
// blocked (in_progress for a started leaf, otherwise todo).
func (s *Store) UnblockTask(ctx context.Context, projectKey, ref string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, false); err != nil {
			return err
		}
		if err := guardUserOwned(t, actorRole, "unblocked"); err != nil {
			return err
		}
		if t.Status != model.StatusBlocked {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is not externally blocked (status: %s)", t.Key, t.Status), "")
		}
		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'todo', blocked_reason = '', review_after = '', wait_kind = '', wait_target = '', wait_then = '', version = version + 1, updated_at = ? WHERE id = ?
		`, now, t.ID); err != nil {
			return err
		}
		if _, _, err := maybeAutoCompleteTaskTx(ctx, tx, t.ID, roleStr, nameStr); err != nil {
			return err
		}
		if err := restoreAfterUnblockTx(ctx, tx, t.ID, roleStr, nameStr); err != nil {
			return err
		}
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_unblocked", map[string]any{
			"key": t.Key,
		}); err != nil {
			return err
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, key)
	return detail.Task, err
}

// CancelTask cancels a task (and its open descendants), returning downstream dependents that may be affected.
func (s *Store) CancelTask(ctx context.Context, projectKey, ref, reason string, flagDependents bool, actorRole model.OwnerRole, actorName string) (model.Task, []model.TaskRef, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	var impacted []model.TaskRef

	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, true); err != nil {
			return err
		}
		if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is assigned to user and cannot be cancelled autonomously by an agent", t.Key),
				"Present this task to the user; only they can change it.",
			)
		}
		if t.Status.IsTerminal() {
			// Re-cancelling would overwrite the recorded resolution (e.g. a user's decision).
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is already %s", t.Key, t.Status), "Reopen it first if you need to change its outcome.")
		}
		now := nowUTC()
		resText := t.Resolution
		if strings.TrimSpace(reason) != "" {
			resText = strings.TrimSpace(reason)
		}

		// Cancel self and open descendants.
		descIDs, err := getDescendantIDsTx(ctx, tx, t.ID, false)
		if err != nil {
			return err
		}
		if actorRole != model.OwnerUser {
			if err := ensureNoUserOwnedInIDsTx(ctx, tx, descIDs, t.Key, "cancel"); err != nil {
				return err
			}
		}
		allIDs := append([]int64{t.ID}, descIDs...)
		if err := guardHeldTx(ctx, tx, allIDs, actorRole, "cancel"); err != nil {
			return err
		}
		for _, id := range allIDs {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET status = 'cancelled', completed_at = ?, resolution = CASE WHEN id = ? THEN ? ELSE resolution END, blocked_reason = '', review_after = '', wait_kind = '', wait_target = '', wait_then = '',
				    needs_update = 0, needs_update_source = NULL, needs_update_origin_id = NULL,
				    needs_update_reason = '', needs_update_at = NULL,
				    version = version + 1, updated_at = ?
				WHERE id = ? AND status != 'done'
			`, now, t.ID, resText, now, id); err != nil {
				return err
			}
			if _, err := closeOpenAttemptsTx(ctx, tx, id, model.AttemptCancelled, now); err != nil {
				return err
			}
		}

		impacted, err = findImpactedDependentsForSetTx(ctx, tx, allIDs)
		if err != nil {
			return err
		}
		if flagDependents && len(impacted) > 0 {
			flagReason := fmt.Sprintf("Dependency %s was cancelled", t.Key)
			if strings.TrimSpace(reason) != "" {
				flagReason += ": " + strings.TrimSpace(reason)
			}
			for _, dep := range impacted {
				if _, err := flagSubtreeTx(ctx, tx, dep.ID, dep.ID, flagReason, false, roleStr, nameStr); err != nil {
					return err
				}
			}
		}

		if t.ParentID != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}

		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_cancelled", map[string]any{
			"key":    t.Key,
			"reason": resText,
		}); err != nil {
			return err
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, nil, err
	}
	detail, err := s.GetTask(ctx, projectKey, key)
	return detail.Task, impacted, err
}

// amendResolutionTx records the user's change to the answer of a resolved for:user task: the
// amendment is appended to the resolution under a dated heading, so the original answer stays
// readable, and every open task that depends on it is flagged needs_update, because it was
// planned on the old answer.
func amendResolutionTx(ctx context.Context, tx *Tx, t model.Task, amendment, recordedBy, roleStr, nameStr string) error {
	amendment = strings.TrimSpace(amendment)
	if amendment == "" {
		return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is already answered; pass the amendment as resolution", t.Key), "")
	}
	now := nowUTC()
	resText := fmt.Sprintf("Amended %s: %s", now[:10], amendment)
	if prev := strings.TrimSpace(t.Resolution); prev != "" {
		resText = prev + "\n\n" + resText
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET resolution = ?, version = version + 1, updated_at = ? WHERE id = ?`, resText, now, t.ID); err != nil {
		return err
	}
	impacted, err := findImpactedDependentsForSetTx(ctx, tx, []int64{t.ID})
	if err != nil {
		return err
	}
	reason := fmt.Sprintf("The user amended the answer to %s: %s", t.Key, amendment)
	var flagged []string
	for _, dep := range impacted {
		res, err := flagSubtreeTx(ctx, tx, dep.ID, dep.ID, reason, false, roleStr, nameStr)
		if err != nil {
			return err
		}
		flagged = append(flagged, res.FlaggedKeys...)
	}
	payload := map[string]any{
		"key":                 t.Key,
		"amendment":           amendment,
		"previous_resolution": t.Resolution,
	}
	if recordedBy != roleStr {
		payload["recorded_by"] = recordedBy
	}
	if len(flagged) > 0 {
		payload["flagged_stale"] = flagged
	}
	return logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_resolution_amended", payload)
}

// ReopenOptions says what else reopening a task does.
type ReopenOptions struct {
	FlagDependents bool // flag the tasks built on it needs_update, done ones too, and their open subtasks
	KeepResolution bool // the work stands, as when ptm reopens a parent to wait for its pull request
}

// ReopenTask is ReopenTaskWithOptions without options, for callers that need only the task.
func (s *Store) ReopenTask(ctx context.Context, projectKey, ref string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	t, _, err := s.ReopenTaskWithOptions(ctx, projectKey, ref, ReopenOptions{}, actorRole, actorName)
	return t, err
}

// ReopenTaskWithOptions moves a done or cancelled task back to todo and syncs its ancestors. Its
// resolution moves to a comment. When the task was done it returns the tasks, done ones too,
// that depend on it or on an ancestor this reopened: they were planned or built on its outcome.
func (s *Store) ReopenTaskWithOptions(ctx context.Context, projectKey, ref string, opts ReopenOptions, actorRole model.OwnerRole, actorName string) (model.Task, []model.TaskRef, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	var dependents []model.TaskRef
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, false); err != nil {
			return err
		}
		if err := guardUserOwned(t, actorRole, "reopened"); err != nil {
			return err
		}
		if t.Status != model.StatusDone && t.Status != model.StatusCancelled {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is already open (status: %s)", t.Key, t.Status), "")
		}
		if anc, err := cancelledAncestorTx(ctx, tx, t.ParentID); err != nil {
			return err
		} else if anc != "" {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("cannot reopen %s while its ancestor %s is cancelled", t.Key, anc), "Reopen "+anc+" first.")
		}
		if t.ParentID != nil {
			if err := guardHeldTx(ctx, tx, []int64{*t.ParentID}, actorRole, "reopen a subtask of"); err != nil {
				return err
			}
		}
		ancestors, err := ancestorIDsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		doneBefore, err := doneAmongTx(ctx, tx, ancestors)
		if err != nil {
			return err
		}
		now := nowUTC()
		resolution := t.Resolution
		if !opts.KeepResolution {
			resolution = ""
			if err := keepOldResolutionTx(ctx, tx, t, roleStr, nameStr, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'todo', completed_at = NULL, resolution = ?, blocked_reason = '', review_after = '',
			       wait_kind = '', wait_target = '', wait_then = '', rolled_up_into_id = NULL,
			       version = version + 1, updated_at = ?
			WHERE id = ?
		`, resolution, now, t.ID); err != nil {
			return err
		}
		// A cancelled task is ignored by cycle checks, so reopening it can resurrect a cycle.
		if err := validateReopenTx(ctx, tx, t.ID); err != nil {
			return err
		}
		if t.ParentID != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}
		if t.Status == model.StatusDone {
			stillDone, err := doneAmongTx(ctx, tx, doneBefore)
			if err != nil {
				return err
			}
			reopened := append([]int64{t.ID}, slices.DeleteFunc(doneBefore, func(id int64) bool { return slices.Contains(stillDone, id) })...)
			if dependents, err = dependentsOfSetTx(ctx, tx, reopened, true); err != nil {
				return err
			}
			if opts.FlagDependents {
				for _, dep := range dependents {
					if _, err := flagSubtreeTx(ctx, tx, dep.ID, dep.ID, fmt.Sprintf("%s was reopened", t.Key), false, roleStr, nameStr); err != nil {
						return err
					}
				}
			}
		}
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_reopened", map[string]any{
			"key":                 t.Key,
			"previous_status":     t.Status,
			"previous_resolution": t.Resolution,
		}); err != nil {
			return err
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, nil, err
	}
	detail, err := s.GetTask(ctx, projectKey, key)
	return detail.Task, dependents, err
}

// ReopenWarning says which tasks were built on, or planned with, the outcome of a task that was
// reopened; "" when there are none.
func ReopenWarning(key string, dependents []model.TaskRef) string {
	var done, open []string
	for _, d := range dependents {
		if d.Status == model.StatusDone {
			done = append(done, d.Key)
		} else {
			open = append(open, d.Key)
		}
	}
	var parts []string
	if len(done) > 0 {
		parts = append(parts, "finished on its old outcome: "+strings.Join(done, ", "))
	}
	if len(open) > 0 {
		parts = append(parts, "waiting for it again: "+strings.Join(open, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("Other tasks depend on reopened %s; %s.", key, strings.Join(parts, "; "))
}

// keepOldResolutionTx copies the resolution of a task about to be reopened to a comment, where
// the next worker reads it.
func keepOldResolutionTx(ctx context.Context, tx *Tx, t model.Task, roleStr, nameStr, now string) error {
	old := strings.TrimSpace(t.Resolution)
	if old == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_comments(task_id, author_role, author_name, body, created_at)
		VALUES (?, ?, ?, ?, ?)
	`, t.ID, roleStr, nameStr, fmt.Sprintf("Reopened; it was %s with this resolution:\n\n%s", t.Status, old), now)
	return err
}

// doneAmongTx returns those of ids whose task is done.
func doneAmongTx(ctx context.Context, tx *Tx, ids []int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM tasks WHERE status = 'done' AND id IN (SELECT value FROM json_each(?))`, idList(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// DeleteTask deletes a task (refusing if it has non-cancelled children unless cascade=true)
// and returns the canonical task key, the descendants deleted with it, and the open tasks
// that depended on the deleted subtree: their dependency edges are removed with it, so they may become ready.
//
// Deleting a prerequisite drops its dependency edges, so open dependents may suddenly look
// ready. An agent must pass force to do that; users may, and both get the dependents back.
func (s *Store) DeleteTask(ctx context.Context, projectKey, ref string, cascade, force bool, actorRole model.OwnerRole, actorName string) (model.DeleteResult, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	out := model.DeleteResult{RemovedSubtasks: []string{}, ImpactedDependents: []model.TaskRef{}}
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, true); err != nil {
			return err
		}
		if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is assigned to user and cannot be deleted autonomously by an agent", t.Key),
				"Present this task to the user; only they can change it.",
			)
		}
		var childCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM tasks WHERE parent_id = ? AND status != 'cancelled'`, t.ID).Scan(&childCount); err != nil {
			return err
		}
		if childCount > 0 && !cascade {
			return model.NewAppError(
				model.ErrCodeGuardrailComposite,
				fmt.Sprintf("%s has %d child subtask(s)", t.Key, childCount),
				"Pass cascade: true to delete the entire subtree, or move/delete children first.",
			)
		}

		allDescIDs, err := getDescendantIDsTx(ctx, tx, t.ID, true)
		if err != nil {
			return err
		}
		if actorRole != model.OwnerUser {
			if err := ensureNoUserOwnedInIDsTx(ctx, tx, allDescIDs, t.Key, "delete"); err != nil {
				return err
			}
		}

		// Promote any surviving stale tasks whose needs_update_origin_id is being deleted so they are not orphaned.
		deletedIDs := append([]int64{t.ID}, allDescIDs...)
		if err := guardHeldTx(ctx, tx, deletedIDs, actorRole, "delete"); err != nil {
			return err
		}
		if err := promoteOrphanedStaleOriginsTx(ctx, tx, deletedIDs); err != nil {
			return err
		}
		impacted, err := findImpactedDependentsForSetTx(ctx, tx, deletedIDs)
		if err != nil {
			return err
		}
		if len(impacted) > 0 && actorRole != model.OwnerUser && !force {
			keys := make([]string, 0, len(impacted))
			for _, d := range impacted {
				keys = append(keys, d.Key)
			}
			return model.NewAppError(
				model.ErrCodeConflict,
				fmt.Sprintf("%s has open dependents that would lose this dependency: %s", t.Key, strings.Join(keys, ", ")),
				"Cancel it instead (they stay recorded and get flagged), remove the dependencies first, or pass force: true to delete anyway.",
			)
		}

		// The parent_id foreign key cascades, so every descendant goes with the task.
		for _, id := range allDescIDs {
			var key string
			if err := tx.QueryRowContext(ctx, `SELECT key FROM tasks WHERE id = ?`, id).Scan(&key); err != nil {
				return err
			}
			out.RemovedSubtasks = append(out.RemovedSubtasks, key)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, t.ID); err != nil {
			return err
		}
		if t.ParentID != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}
		out.Deleted = t.Key
		out.ImpactedDependents = append(out.ImpactedDependents, impacted...)
		impactedKeys := make([]string, 0, len(impacted))
		for _, d := range impacted {
			impactedKeys = append(impactedKeys, d.Key)
		}
		return logActivityTx(ctx, tx, t.ProjectID, nil, roleStr, nameStr, "task_deleted", map[string]any{
			"key":                 t.Key,
			"title":               t.Title,
			"cascade":             cascade,
			"force":               force,
			"impacted_dependents": impactedKeys,
			"removed_subtasks":    out.RemovedSubtasks,
		})
	})
	return out, err
}

// MoveTask changes a task's parent_id (or moves it to top-level when newParentRef is "" or "none"),
// checking for cycles/deadlocks in the combined graph and syncing both old and new ancestor chains.
func (s *Store) MoveTask(ctx context.Context, projectKey, ref, newParentRef string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string

	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, false); err != nil {
			return err
		}
		oldParentID := t.ParentID
		oldAncestors, err := ancestorIDsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		var newParentID int64
		var newParentVal any

		np := strings.TrimSpace(newParentRef)
		if np != "" && !strings.EqualFold(np, "none") && !strings.EqualFold(np, "root") {
			pTask, err := resolveWritableTaskTx(ctx, tx, projectKey, np)
			if err != nil {
				return err
			}
			if pTask.ProjectID != t.ProjectID {
				return model.NewAppError(model.ErrCodeValidation, "cannot move task across projects", "")
			}
			if err := ensureNotInCancelledTx(ctx, tx, pTask, "cannot move under"); err != nil {
				return err
			}
			if err := guardHeldTx(ctx, tx, []int64{pTask.ID}, actorRole, "move a task under"); err != nil {
				return err
			}
			newParentID = pTask.ID
			newParentVal = pTask.ID
		}

		if err := validateCombinedGraphTx(ctx, tx, nil, &[2]int64{t.ID, newParentID}); err != nil {
			return err
		}

		now := nowUTC()
		if err := keepUserGatesTx(ctx, tx, actorRole, func() error {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET parent_id = ?, version = version + 1, updated_at = ? WHERE id = ?
			`, newParentVal, now, t.ID); err != nil {
				return err
			}
			if err := reconcileInheritedStalenessTx(ctx, tx, t.ID, oldAncestors); err != nil {
				return err
			}
			if oldParentID != nil {
				if _, _, err := syncAncestorsTx(ctx, tx, oldParentID, roleStr, nameStr); err != nil {
					return err
				}
			}
			if newParentID > 0 {
				if _, _, err := syncAncestorsTx(ctx, tx, &newParentID, roleStr, nameStr); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}

		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_moved", map[string]any{
			"key":        t.Key,
			"new_parent": np,
		}); err != nil {
			return err
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, key)
	return detail.Task, err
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
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("subtasks[%d]: title cannot be empty", i), "")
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
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid owner_role %q", *ownerOverride), "")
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

// AddComment appends a comment to a task.
func (s *Store) AddComment(ctx context.Context, projectKey, ref, body string, authorRole model.OwnerRole, authorName string) (model.Comment, error) {
	var out model.Comment
	err := s.withTx(ctx, func(tx *Tx) (err error) {
		out, err = addCommentTx(ctx, tx, projectKey, ref, body, authorRole, authorName)
		return err
	})
	return out, err
}

func addCommentTx(ctx context.Context, tx *Tx, projectKey, ref, body string, authorRole model.OwnerRole, authorName string) (model.Comment, error) {
	clean := strings.TrimSpace(body)
	if clean == "" {
		return model.Comment{}, model.NewAppError(model.ErrCodeValidation, "comment body cannot be empty", "")
	}
	roleStr, nameStr := normalizeActor(authorRole, authorName)
	t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
	if err != nil {
		return model.Comment{}, err
	}
	now := nowUTC()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO task_comments(task_id, author_user_id, author_role, author_name, body, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, t.ID, tx.userID, roleStr, nameStr, clean, now)
	if err != nil {
		return model.Comment{}, err
	}
	id, _ := res.LastInsertId()
	out := model.Comment{
		ID:         id,
		TaskID:     t.ID,
		TaskKey:    t.Key,
		AuthorRole: model.OwnerRole(roleStr),
		AuthorName: nameStr,
		Body:       clean,
		CreatedAt:  now,
	}
	return out, logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "comment_added", map[string]any{
		"key": t.Key,
	})
}

// ListActivity returns recent activity events for a project (or across all projects). The text
// that updates replaced is left out: TaskActivity has it.
func (s *Store) ListActivity(ctx context.Context, projectKey string, allProjects bool, limit int) ([]model.ActivityEvent, error) {
	return s.listActivity(ctx, `CASE WHEN json_valid(a.payload_json) THEN json_remove(a.payload_json, '$.previous') ELSE a.payload_json END`, limit,
		func(tx *Tx) (string, []any, error) {
			if allProjects {
				return " AND p.archived = 0", nil, nil
			}
			p, err := resolveProjectTx(ctx, tx, projectKey)
			return " AND a.project_id = ?", []any{p.ID}, err
		})
}

// TaskActivity returns a task's recent activity events in full.
func (s *Store) TaskActivity(ctx context.Context, projectKey, ref string, limit int) ([]model.ActivityEvent, error) {
	return s.listActivity(ctx, `a.payload_json`, limit, func(tx *Tx) (string, []any, error) {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		// The log is indexed by project.
		return " AND a.project_id = ? AND a.task_id = ?", []any{t.ProjectID, t.ID}, err
	})
}

// listActivity returns the newest events that scope selects, with payload as their payload.
func (s *Store) listActivity(ctx context.Context, payload string, limit int, scope func(*Tx) (string, []any, error)) ([]model.ActivityEvent, error) {
	// A missing limit gets the default; an oversized one is capped, not reset (PTM-63).
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}
	out := []model.ActivityEvent{}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where, args, err := scope(tx)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT a.id, a.project_id, p.key, a.task_id, COALESCE(t.key, ''), a.actor_role, a.actor_name, a.action, `+payload+`, a.created_at
			FROM activity_log a
			JOIN projects p ON p.id = a.project_id
			LEFT JOIN tasks t ON t.id = a.task_id
			WHERE`+ownedBy+where+`
			ORDER BY a.id DESC
			LIMIT ?
		`, append(append([]any{tx.userID}, args...), limit)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ev model.ActivityEvent
			var tid sql.NullInt64
			var payloadStr string
			if err := rows.Scan(&ev.ID, &ev.ProjectID, &ev.ProjectKey, &tid, &ev.TaskKey, &ev.ActorRole, &ev.ActorName, &ev.Action, &payloadStr, &ev.CreatedAt); err != nil {
				return err
			}
			if tid.Valid {
				v := tid.Int64
				ev.TaskID = &v
			}
			ev.Payload = jsonRawOrString(payloadStr)
			out = append(out, ev)
		}
		return rows.Err()
	})
	return out, err
}

// --- Internal rollup & relation helpers used by tasks.go ---

// syncAncestorsTx walks upward from startParentID updating composite parent statuses:
// - If a parent has non-cancelled children:
//   - All children done & !needs_update => auto-complete parent (status='done')
//   - Any child open & parent was 'done' => auto-reopen parent (status='todo' or 'in_progress')
//   - Any child is 'in_progress' & parent is 'todo' => bubble up 'in_progress'
//
// - A parent left without children that nobody started itself goes from 'in_progress' to 'todo'.
//
// Returns auto-completed keys and IDs.
func syncAncestorsTx(ctx context.Context, tx *Tx, startParentID *int64, actorRole, actorName string) ([]string, []int64, error) {
	var autoKeys []string
	var autoIDs []int64

	curID := startParentID
	seen := map[int64]bool{}
	for curID != nil {
		// Defense in depth: the parent graph is acyclic by construction (MoveTask and the
		// ancestor checks refuse cycles), but never loop forever if that is ever violated.
		if seen[*curID] {
			return nil, nil, fmt.Errorf("store: parent cycle detected at task id %d", *curID)
		}
		seen[*curID] = true
		var parent model.Task
		var nextParent sql.NullInt64
		var nu int
		var st, owner, kind string
		err := tx.QueryRowContext(ctx, `
			SELECT id, project_id, key, parent_id, status, needs_update, owner_role, kind, resolution
			FROM tasks WHERE id = ?
		`, *curID).Scan(&parent.ID, &parent.ProjectID, &parent.Key, &nextParent, &st, &nu, &owner, &kind, &parent.Resolution)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		parent.Status = model.Status(st)
		parent.NeedsUpdate = nu != 0
		parent.OwnerRole = model.OwnerRole(owner)
		parent.Kind = model.Kind(kind)

		var total, doneCount, inProgressCount int
		err = tx.QueryRowContext(ctx, `
			SELECT
			  COUNT(CASE WHEN status != 'cancelled' THEN 1 END),
			  COUNT(CASE WHEN status = 'done' THEN 1 END),
			  COUNT(CASE WHEN status = 'in_progress' THEN 1 END)
			FROM tasks WHERE parent_id = ?
		`, parent.ID).Scan(&total, &doneCount, &inProgressCount)
		if err != nil {
			return nil, nil, err
		}

		// Cancelled parents stay cancelled, and externally blocked parents keep their block
		// until someone unblocks it.
		if total == 0 && parent.Status == model.StatusInProgress {
			// Its last open child is gone. Unless someone started the parent itself, nobody is
			// working on it: it is a leaf again and ready (PTM-895).
			now := nowUTC()
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET status = 'todo', version = version + 1, updated_at = ?
				WHERE id = ? AND NOT EXISTS (SELECT 1 FROM task_claims WHERE task_id = tasks.id)
			`, now, parent.ID); err != nil {
				return nil, nil, err
			}
		}
		if total > 0 && parent.Status != model.StatusCancelled && parent.Status != model.StatusBlocked {
			now := nowUTC()
			if doneCount == total && !parent.NeedsUpdate {
				// A for:user parent is never closed for the user: once its children are done it
				// waits in the user queue for an answer. The exception is a decision split into
				// sub-decisions the user answered one by one: their answers are the parent's answer.
				resolution := ""
				closeIt := parent.Status != model.StatusDone && parent.OwnerRole != model.OwnerUser
				if parent.Status != model.StatusDone && parent.OwnerRole == model.OwnerUser {
					var err error
					if resolution, closeIt, err = subDecisionRollupTx(ctx, tx, parent); err != nil {
						return nil, nil, err
					}
				}
				if closeIt {
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET status = 'done', completed_at = ?,
						  resolution = CASE WHEN TRIM(resolution) = '' THEN ? ELSE resolution END,
						  version = version + 1, updated_at = ? WHERE id = ?
					`, now, resolution, now, parent.ID); err != nil {
						return nil, nil, err
					}
					autoKeys = append(autoKeys, parent.Key)
					autoIDs = append(autoIDs, parent.ID)
					if err := logActivityTx(ctx, tx, parent.ProjectID, &parent.ID, "system", actorName, "auto_completed", map[string]any{
						"key": parent.Key,
					}); err != nil {
						return nil, nil, err
					}
				}
			} else if doneCount < total {
				if parent.Status == model.StatusDone {
					newStatus := model.StatusTodo
					if inProgressCount > 0 {
						newStatus = model.StatusInProgress
					}
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET status = ?, completed_at = NULL, version = version + 1, updated_at = ? WHERE id = ?
					`, string(newStatus), now, parent.ID); err != nil {
						return nil, nil, err
					}
					if err := logActivityTx(ctx, tx, parent.ProjectID, &parent.ID, "system", actorName, "auto_reopened", map[string]any{
						"key":    parent.Key,
						"status": newStatus,
					}); err != nil {
						return nil, nil, err
					}
				} else if parent.Status == model.StatusTodo && inProgressCount > 0 {
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET status = 'in_progress', version = version + 1, updated_at = ? WHERE id = ?
					`, now, parent.ID); err != nil {
						return nil, nil, err
					}
				} else if parent.Status == model.StatusInProgress && inProgressCount == 0 {
					// No child is in progress any more (reopened, blocked, cancelled or deleted).
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET status = 'todo', version = version + 1, updated_at = ? WHERE id = ?
					`, now, parent.ID); err != nil {
						return nil, nil, err
					}
				}
			}
		}

		if nextParent.Valid {
			v := nextParent.Int64
			curID = &v
		} else {
			curID = nil
		}
	}
	// Last, so a rule aimed at an ancestor cannot stop that ancestor from completing here.
	if err := fireInvalidationRulesTx(ctx, tx, autoIDs, actorRole, actorName); err != nil {
		return nil, nil, err
	}
	return autoKeys, autoIDs, nil
}

// subDecisionRollupTx reports whether a for:user decision or question whose open children are
// all done can close on its own: it can when every non-cancelled child is itself a for:user
// decision or question, so the user answered each part. The returned resolution lists those
// answers, for a parent that has none of its own yet.
func subDecisionRollupTx(ctx context.Context, tx *Tx, parent model.Task) (string, bool, error) {
	if parent.Kind != model.KindDecision && parent.Kind != model.KindQuestion {
		return "", false, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT key, title, kind, owner_role, resolution
		FROM tasks WHERE parent_id = ? AND status != 'cancelled'
		ORDER BY sort_order ASC, task_num ASC
	`, parent.ID)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	var b strings.Builder
	b.WriteString("Resolved from its sub-decisions:")
	n := 0
	for rows.Next() {
		var key, title, kind, owner, res string
		if err := rows.Scan(&key, &title, &kind, &owner, &res); err != nil {
			return "", false, err
		}
		k := model.Kind(kind)
		if model.OwnerRole(owner) != model.OwnerUser || (k != model.KindDecision && k != model.KindQuestion) {
			return "", false, nil
		}
		fmt.Fprintf(&b, "\n- %s %s", key, strings.TrimSpace(title))
		if r := strings.TrimSpace(res); r != "" {
			fmt.Fprintf(&b, ": %s", r)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	return b.String(), n > 0, nil
}

func maybeAutoCompleteTaskTx(ctx context.Context, tx *Tx, taskID int64, actorRole, actorName string) ([]string, []int64, error) {
	return syncAncestorsTx(ctx, tx, &taskID, actorRole, actorName)
}

func getDescendantIDsTx(ctx context.Context, tx *Tx, rootID int64, includeTerminal bool) ([]int64, error) {
	q := `
		WITH RECURSIVE desc_tree(id, status) AS (
			SELECT id, status FROM tasks WHERE parent_id = ?
			UNION ALL
			SELECT t.id, t.status FROM tasks t JOIN desc_tree d ON t.parent_id = d.id
		)
		SELECT id FROM desc_tree
	`
	if !includeTerminal {
		q += ` WHERE status NOT IN ('done', 'cancelled')`
	}
	rows, err := tx.QueryContext(ctx, q, rootID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func loadDirectDependenciesTx(ctx context.Context, tx *Tx, taskID int64) ([]model.TaskRef, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT d.id, d.key, d.title, d.status, d.owner_role, d.kind, d.priority, d.difficulty, d.resolution
		FROM task_dependencies td
		JOIN tasks d ON d.id = td.depends_on_id
		WHERE td.task_id = ?
		ORDER BY d.priority ASC, d.task_num ASC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.TaskRef{}
	for rows.Next() {
		var r model.TaskRef
		var st, own, knd, diff string
		var prio int
		if err := rows.Scan(&r.ID, &r.Key, &r.Title, &st, &own, &knd, &prio, &diff, &r.Resolution); err != nil {
			return nil, err
		}
		r.Status = model.Status(st)
		r.OwnerRole = model.OwnerRole(own)
		r.Kind = model.Kind(knd)
		r.Priority = model.Priority(prio)
		r.Difficulty = model.Difficulty(diff)
		out = append(out, r)
	}
	return out, rows.Err()
}

func loadDirectDependentsTx(ctx context.Context, tx *Tx, taskID int64) ([]model.TaskRef, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT d.id, d.key, d.title, d.status, d.owner_role, d.kind, d.priority, d.difficulty, d.resolution
		FROM task_dependencies td
		JOIN tasks d ON d.id = td.task_id
		WHERE td.depends_on_id = ?
		ORDER BY d.priority ASC, d.task_num ASC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.TaskRef{}
	for rows.Next() {
		var r model.TaskRef
		var st, own, knd, diff string
		var prio int
		if err := rows.Scan(&r.ID, &r.Key, &r.Title, &st, &own, &knd, &prio, &diff, &r.Resolution); err != nil {
			return nil, err
		}
		r.Status = model.Status(st)
		r.OwnerRole = model.OwnerRole(own)
		r.Kind = model.Kind(knd)
		r.Priority = model.Priority(prio)
		r.Difficulty = model.Difficulty(diff)
		out = append(out, r)
	}
	return out, rows.Err()
}

func loadReferencesForTaskTx(ctx context.Context, tx *Tx, taskID int64) ([]model.Reference, []model.Reference, error) {
	queryRefs := func(where string) ([]model.Reference, error) {
		rows, err := tx.QueryContext(ctx, `
			SELECT f.key, f.title, f.status, t.key, t.title, t.status, r.relation_type, r.note, r.created_at
			FROM task_references r
			JOIN tasks f ON f.id = r.from_task_id
			JOIN tasks t ON t.id = r.to_task_id
			WHERE `+where+`
			ORDER BY r.created_at ASC
		`, taskID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []model.Reference{}
		for rows.Next() {
			var ref model.Reference
			var fst, tst, rt string
			if err := rows.Scan(&ref.FromKey, &ref.FromTitle, &fst, &ref.ToKey, &ref.ToTitle, &tst, &rt, &ref.Note, &ref.CreatedAt); err != nil {
				return nil, err
			}
			ref.FromStatus = model.Status(fst)
			ref.ToStatus = model.Status(tst)
			ref.RelationType = model.RelationType(rt)
			out = append(out, ref)
		}
		return out, rows.Err()
	}
	refs, err := queryRefs("r.from_task_id = ?")
	if err != nil {
		return nil, nil, err
	}
	refBy, err := queryRefs("r.to_task_id = ?")
	if err != nil {
		return nil, nil, err
	}
	return refs, refBy, nil
}

func loadCommentsTx(ctx context.Context, tx *Tx, taskID int64) ([]model.Comment, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, task_id, author_role, author_name, body, created_at
		FROM task_comments
		WHERE task_id = ?
		ORDER BY id ASC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Comment{}
	for rows.Next() {
		var c model.Comment
		var role string
		if err := rows.Scan(&c.ID, &c.TaskID, &role, &c.AuthorName, &c.Body, &c.CreatedAt); err != nil {
			return nil, err
		}
		c.AuthorRole = model.OwnerRole(role)
		out = append(out, c)
	}
	return out, rows.Err()
}

func findNewlyUnblockedTx(ctx context.Context, tx *Tx, completedIDs []int64) ([]model.TaskRef, error) {
	if len(completedIDs) == 0 {
		return nil, nil
	}
	// Find direct dependents of completedIDs (and their open leaf descendants), then evaluate effective readiness.
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT td.task_id FROM task_dependencies td WHERE td.depends_on_id IN (SELECT value FROM json_each(?))
	`, idList(completedIDs))
	if err != nil {
		return nil, err
	}
	var candidateRootIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		candidateRootIDs = append(candidateRootIDs, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(candidateRootIDs) == 0 {
		return nil, nil
	}

	g, err := loadGraphTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	// Only load and evaluate the candidate subtrees, not every open task in the database.
	candidateSet := make(map[int64]bool)
	var candIDs []int64
	for _, root := range candidateRootIDs {
		for _, id := range collectSubtreeIDs(root, g.childrenOf) {
			if !candidateSet[id] {
				candidateSet[id] = true
				candIDs = append(candIDs, id)
			}
		}
	}
	candTasks, err := queryTasksTx(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+
		` WHERE t.status = 'todo' AND t.id IN (SELECT value FROM json_each(?)) ORDER BY t.priority ASC, t.task_num ASC`, idList(candIDs))
	if err != nil {
		return nil, err
	}
	if err := computeEffectiveStatesTx(ctx, tx, candTasks); err != nil {
		return nil, err
	}

	var out []model.TaskRef
	for _, t := range candTasks {
		if t.EffectiveState == model.EffectiveReady {
			out = append(out, model.TaskRef{
				ID:         t.ID,
				Key:        t.Key,
				Title:      t.Title,
				Status:     t.Status,
				OwnerRole:  t.OwnerRole,
				Kind:       t.Kind,
				Priority:   t.Priority,
				Difficulty: t.Difficulty,
			})
		}
	}
	return out, nil
}

// findImpactedDependentsForSetTx returns the open tasks outside rootSet that depend on a task in it.
func findImpactedDependentsForSetTx(ctx context.Context, tx *Tx, rootSet []int64) ([]model.TaskRef, error) {
	return dependentsOfSetTx(ctx, tx, rootSet, false)
}

// dependentsOfSetTx returns the tasks outside rootSet that depend on a task in it: the open
// ones, and with done the finished ones too. Cancelled tasks are left out.
func dependentsOfSetTx(ctx context.Context, tx *Tx, rootSet []int64, done bool) ([]model.TaskRef, error) {
	if len(rootSet) == 0 {
		return nil, nil
	}
	inSet := make(map[int64]bool, len(rootSet))
	for _, id := range rootSet {
		inSet[id] = true
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT d.id, d.key, d.title, d.status, d.owner_role, d.kind, d.priority, d.difficulty
		FROM task_dependencies td
		JOIN tasks d ON d.id = td.task_id
		WHERE td.depends_on_id IN (SELECT value FROM json_each(?)) AND d.status != 'cancelled' AND (? OR d.status != 'done')
		ORDER BY d.priority ASC, d.task_num ASC
	`, idList(rootSet), done)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.TaskRef
	for rows.Next() {
		var r model.TaskRef
		var st, own, knd, diff string
		var prio int
		if err := rows.Scan(&r.ID, &r.Key, &r.Title, &st, &own, &knd, &prio, &diff); err != nil {
			return nil, err
		}
		if inSet[r.ID] {
			continue
		}
		r.Status = model.Status(st)
		r.OwnerRole = model.OwnerRole(own)
		r.Kind = model.Kind(knd)
		r.Priority = model.Priority(prio)
		r.Difficulty = model.Difficulty(diff)
		out = append(out, r)
	}
	return out, rows.Err()
}

func hasBlockedAncestorOrSelfTx(ctx context.Context, tx *Tx, taskID int64) (bool, error) {
	cur := sql.NullInt64{Int64: taskID, Valid: true}
	for cur.Valid {
		var status string
		var parentID sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT status, parent_id FROM tasks WHERE id = ?`, cur.Int64).Scan(&status, &parentID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if status == string(model.StatusBlocked) {
			return true, nil
		}
		cur = parentID
	}
	return false, nil
}

func validateSubtreeForCompletionTx(ctx context.Context, tx *Tx, rootID int64, descIDs []int64, actorRole model.OwnerRole, ackStale bool) error {
	subtreeSet := make(map[int64]bool, len(descIDs)+1)
	subtreeSet[rootID] = true
	for _, id := range descIDs {
		subtreeSet[id] = true
	}

	descTasks, err := queryTasksTx(ctx, tx, `
		SELECT `+taskSelectCols+taskFromJoins+`
		WHERE t.id IN (SELECT value FROM json_each(?))
		ORDER BY t.task_num ASC
	`, idList(descIDs))
	if err != nil {
		return err
	}
	if err := computeEffectiveStatesTx(ctx, tx, descTasks); err != nil {
		return err
	}

	for _, d := range descTasks {
		if d.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("cannot complete subtree: child %s is assigned to user", d.Key),
				fmt.Sprintf("Present user tasks to the user and record their answer with "+resolveHint+".", d.Key),
			)
		}
		if d.NeedsUpdate && !ackStale {
			return model.NewAppError(
				model.ErrCodeGuardrailStaleTask,
				fmt.Sprintf("cannot complete subtree: child %s is marked needs_update (%s)", d.Key, d.NeedsUpdateReason),
				"Refresh/clear stale child tasks first, or pass ack_stale: true.",
			)
		}
		if d.Status == model.StatusBlocked || d.EffectiveState == model.EffectiveBlockedExternal {
			return model.NewAppError(
				model.ErrCodeGuardrailBlocked,
				fmt.Sprintf("cannot complete subtree: child %s is blocked externally", d.Key),
				"Unblock child "+d.Key+" first.",
			)
		}
		var extDeps []string
		for _, b := range d.BlockingDeps {
			if !subtreeSet[b.ID] {
				extDeps = append(extDeps, b.Key)
			}
		}
		if len(extDeps) > 0 {
			return model.NewAppError(
				model.ErrCodeGuardrailBlocked,
				fmt.Sprintf("cannot complete subtree: child %s is blocked by unfinished external dependencies: %s", d.Key, strings.Join(extDeps, ", ")),
				"Complete the external blocking dependencies first.",
			)
		}
	}
	return nil
}

func ensureNoUserOwnedInIDsTx(ctx context.Context, tx *Tx, ids []int64, parentKey, action string) error {
	if len(ids) == 0 {
		return nil
	}
	var userKey string
	err := tx.QueryRowContext(ctx, `
		SELECT key FROM tasks WHERE id IN (SELECT value FROM json_each(?)) AND owner_role = 'user' LIMIT 1
	`, idList(ids)).Scan(&userKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return model.NewAppError(
		model.ErrCodeGuardrailUserTask,
		fmt.Sprintf("cannot %s %s because descendant %s is assigned to user", action, parentKey, userKey),
		"Present user tasks to the user; only they can change them.",
	)
}

func promoteOrphanedStaleOriginsTx(ctx context.Context, tx *Tx, deletedIDs []int64) error {
	if len(deletedIDs) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET needs_update_source = 'direct', needs_update_origin_id = id
		WHERE needs_update = 1
		  AND needs_update_origin_id IN (SELECT value FROM json_each(?1))
		  AND id NOT IN (SELECT value FROM json_each(?1))
	`, idList(deletedIDs))
	return err
}

func jsonRawOrString(s string) any {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return map[string]any{}
	}
	if json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	return s
}

// ensureNotInCancelledTx refuses new open work in a cancelled task or anywhere below one, where
// it would be hidden. Action reads like "cannot add subtask under".
func ensureNotInCancelledTx(ctx context.Context, tx *Tx, t model.Task, action string) error {
	anc, err := cancelledAncestorTx(ctx, tx, &t.ID)
	if err != nil || anc == "" {
		return err
	}
	if anc == t.Key {
		return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s cancelled task %s", action, anc), "Reopen it first or choose another parent.")
	}
	return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s %s while its ancestor %s is cancelled", action, t.Key, anc), "Reopen "+anc+" first or choose another parent.")
}

// cancelledAncestorTx returns the key of the nearest cancelled ancestor, or "".
func cancelledAncestorTx(ctx context.Context, tx *Tx, parentID *int64) (string, error) {
	cur := parentID
	for cur != nil {
		var key, st string
		var next sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT key, status, parent_id FROM tasks WHERE id = ?`, *cur).Scan(&key, &st, &next)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if model.Status(st) == model.StatusCancelled {
			return key, nil
		}
		if !next.Valid {
			return "", nil
		}
		v := next.Int64
		cur = &v
	}
	return "", nil
}

// flagSubtreeTx flags rootID and its descendants as needs_update. When originID equals
// rootID the root is flagged 'direct'; otherwise (a cascaded dependent) the root and its
// descendants are 'propagated' from originID. Cancelled tasks are never flagged, done
// descendants only with includeDone, and existing 'direct' flags are never overwritten.
func flagSubtreeTx(ctx context.Context, tx *Tx, rootID, originID int64, reason string, includeDone bool, actorRole, actorName string) (model.FlagUpdateResult, error) {
	root, err := scanTaskByQuery(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.id = ?`, rootID)
	if err != nil {
		return model.FlagUpdateResult{}, err
	}
	now := nowUTC()
	res := model.FlagUpdateResult{RootKey: root.Key}

	flagOne := func(id int64, key string, status model.Status, nu bool, src string, direct bool) error {
		if status == model.StatusCancelled || (status == model.StatusDone && !includeDone && id != originID) {
			return nil
		}
		if nu && src == string(model.StaleDirect) && id != originID {
			res.AlreadyDirectKeys = append(res.AlreadyDirectKeys, key)
			return nil
		}
		source := string(model.StalePropagated)
		if direct {
			source = string(model.StaleDirect)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET needs_update = 1, needs_update_source = ?, needs_update_origin_id = ?,
			    needs_update_reason = ?, needs_update_at = ?, version = version + 1, updated_at = ?
			WHERE id = ?
		`, source, originID, reason, now, now, id); err != nil {
			return err
		}
		res.FlaggedKeys = append(res.FlaggedKeys, key)
		return nil
	}

	rootSrc := ""
	if root.NeedsUpdateSource != "" {
		rootSrc = string(root.NeedsUpdateSource)
	}
	if err := flagOne(root.ID, root.Key, root.Status, root.NeedsUpdate, rootSrc, rootID == originID); err != nil {
		return model.FlagUpdateResult{}, err
	}

	descIDs, err := getDescendantIDsTx(ctx, tx, root.ID, true)
	if err != nil {
		return model.FlagUpdateResult{}, err
	}
	for _, cid := range descIDs {
		var cKey, cStatus string
		var cNU int
		var cSrc sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT key, status, needs_update, needs_update_source FROM tasks WHERE id = ?`, cid).Scan(&cKey, &cStatus, &cNU, &cSrc); err != nil {
			return model.FlagUpdateResult{}, err
		}
		if err := flagOne(cid, cKey, model.Status(cStatus), cNU != 0, cSrc.String, false); err != nil {
			return model.FlagUpdateResult{}, err
		}
	}

	allSub := append([]int64{root.ID}, descIDs...)
	impacted, err := findImpactedDependentsForSetTx(ctx, tx, allSub)
	if err != nil {
		return model.FlagUpdateResult{}, err
	}
	res.ImpactedDependents = impacted

	if err := logActivityTx(ctx, tx, root.ProjectID, &root.ID, actorRole, actorName, "flagged_needs_update", map[string]any{
		"key":           root.Key,
		"reason":        reason,
		"flagged_count": len(res.FlaggedKeys),
	}); err != nil {
		return model.FlagUpdateResult{}, err
	}
	return res, nil
}
