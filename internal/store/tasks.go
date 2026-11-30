package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// CreateTaskInput defines inputs for creating a task.
type CreateTaskInput struct {
	ProjectKey         string           `json:"project_key"`
	ParentRef          string           `json:"parent,omitempty"`
	Title              string           `json:"title"`
	Description        string           `json:"description,omitempty"`
	AcceptanceCriteria string           `json:"acceptance_criteria,omitempty"`
	Kind               model.Kind       `json:"kind,omitempty"`
	OwnerRole          model.OwnerRole  `json:"owner_role,omitempty"`
	Priority           *model.Priority  `json:"priority,omitempty"`
	Difficulty         model.Difficulty `json:"difficulty,omitempty"`
	FileRefs           []string         `json:"file_refs,omitempty"`
	Tags               []string         `json:"tags,omitempty"`
	DependsOn          []string         `json:"depends_on,omitempty"`
	SortOrder          *float64         `json:"sort_order,omitempty"`
	ActorRole          model.OwnerRole  `json:"-"`
	ActorName          string           `json:"-"`
}

// UpdateTaskInput defines partial updates for an existing task.
type UpdateTaskInput struct {
	Title              *string           `json:"title,omitempty"`
	Description        *string           `json:"description,omitempty"`
	AcceptanceCriteria *string           `json:"acceptance_criteria,omitempty"`
	Kind               *model.Kind       `json:"kind,omitempty"`
	OwnerRole          *model.OwnerRole  `json:"owner_role,omitempty"`
	Priority           *model.Priority   `json:"priority,omitempty"`
	Difficulty         *model.Difficulty `json:"difficulty,omitempty"`
	FileRefs           *[]string         `json:"file_refs,omitempty"`
	Tags               *[]string         `json:"tags,omitempty"`
	Resolution         *string           `json:"resolution,omitempty"`
	SortOrder          *float64          `json:"sort_order,omitempty"`
	ClearUpdate        bool              `json:"clear_update,omitempty"`
	ExpectedVersion    *int64            `json:"expected_version,omitempty"`
	ActorRole          model.OwnerRole   `json:"-"`
	ActorName          string            `json:"-"`
}

// ListTasksFilter defines filters for ListTasks.
type ListTasksFilter struct {
	ProjectKey  string
	AllProjects bool
	Status      *model.Status
	OwnerRole   *model.OwnerRole
	Kind        *model.Kind
	ParentRef   string
	TopLevel    bool
	Tag         string
	NeedsUpdate *bool
	ReadyOnly   bool
	BlockedOnly bool
	LeavesOnly  bool
	Priority    *model.Priority
	Difficulty  *model.Difficulty
}

// CreateTask creates a new task (and optional tags/dependencies), reopening any done ancestors.
func (s *Store) CreateTask(ctx context.Context, in CreateTaskInput) (model.Task, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, "task title is required", "")
	}
	kind := in.Kind
	if kind == "" {
		kind = model.KindTask
	}
	if !kind.Valid() {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid kind %q", kind), "Valid kinds: task, decision, question, bug, chore, epic.")
	}
	owner := in.OwnerRole
	if owner == "" {
		owner = model.OwnerAgent
	}
	if !owner.Valid() {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid owner_role %q", owner), "Valid values: agent, user.")
	}
	prio := model.PriorityMedium
	if in.Priority != nil {
		prio = *in.Priority
	}
	if !prio.Valid() {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid priority %d", prio), "Priority must be 0 (critical), 1 (high), 2 (medium), or 3 (low).")
	}
	diff, err := model.NormalizeDifficulty(string(in.Difficulty))
	if err != nil {
		return model.Task{}, err
	}

	actorRole, actorName := normalizeActor(in.ActorRole, in.ActorName)

	var outKey string
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var proj model.Project
		var parentID any
		var parentTask *model.Task

		if strings.TrimSpace(in.ParentRef) != "" {
			par, err := resolveTaskTx(ctx, tx, in.ProjectKey, in.ParentRef)
			if err != nil {
				return err
			}
			if par.Status == model.StatusCancelled {
				return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("cannot add subtask under cancelled task %s", par.Key), "Reopen the parent task first or choose another parent.")
			}
			parentTask = &par
			parentID = par.ID
			if strings.TrimSpace(in.ProjectKey) == "" {
				p, err := resolveProjectTx(ctx, tx, par.ProjectKey)
				if err != nil {
					return err
				}
				proj = p
			}
		}

		if proj.ID == 0 {
			p, err := resolveProjectTx(ctx, tx, in.ProjectKey)
			if err != nil {
				return err
			}
			proj = p
		}

		if parentTask != nil && parentTask.ProjectID != proj.ID {
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("parent %s belongs to project %s, not %s", parentTask.Key, parentTask.ProjectKey, proj.Key),
				"Subtasks must belong to the same project as their parent.",
			)
		}

		taskNum := proj.NextTaskNum
		key := fmt.Sprintf("%s-%d", proj.Key, taskNum)
		now := nowUTC()

		if _, err := tx.ExecContext(ctx, `
			UPDATE projects SET next_task_num = next_task_num + 1, updated_at = ? WHERE id = ?
		`, now, proj.ID); err != nil {
			return err
		}

		sortOrder := float64(taskNum)
		if in.SortOrder != nil {
			sortOrder = *in.SortOrder
		}

		res, err := tx.ExecContext(ctx, `
			INSERT INTO tasks(
				project_id, task_num, key, parent_id, title, description, acceptance_criteria,
				kind, status, owner_role, priority, difficulty, file_refs, sort_order, version, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'todo', ?, ?, ?, ?, ?, 1, ?, ?)
		`, proj.ID, taskNum, key, parentID, title, strings.TrimSpace(in.Description),
			strings.TrimSpace(in.AcceptanceCriteria), string(kind), string(owner), int(prio), string(diff),
			marshalFileRefs(in.FileRefs), sortOrder, now, now)
		if err != nil {
			return err
		}
		taskID, _ := res.LastInsertId()

		if len(in.Tags) > 0 {
			if err := setTaskTagsTx(ctx, tx, proj.ID, taskID, in.Tags); err != nil {
				return err
			}
		}

		for _, depRef := range in.DependsOn {
			if strings.TrimSpace(depRef) == "" {
				continue
			}
			depTask, err := resolveTaskTx(ctx, tx, proj.Key, depRef)
			if err != nil {
				return err
			}
			if depTask.Status == model.StatusCancelled {
				return model.NewAppError(
					model.ErrCodeValidation,
					fmt.Sprintf("cannot depend on cancelled task %s", depTask.Key),
					"Reopen the prerequisite task first or remove it from --depends-on.",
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

		if parentTask != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, &parentTask.ID, actorRole, actorName); err != nil {
				return err
			}
		}

		if err := logActivityTx(ctx, tx, proj.ID, &taskID, actorRole, actorName, "task_created", map[string]any{
			"key":        key,
			"title":      title,
			"owner":      owner,
			"kind":       kind,
			"difficulty": diff,
		}); err != nil {
			return err
		}

		outKey = key
		return nil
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

// GetTask returns a task and its direct children, dependencies, dependents, references, and comments.
func (s *Store) GetTask(ctx context.Context, projectKey, ref string) (model.TaskDetail, error) {
	var detail model.TaskDetail
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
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

		comments, err := loadCommentsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		detail.Comments = comments
		return nil
	})
	return detail, err
}

// ListTasks returns tasks matching the provided filter criteria.
func (s *Store) ListTasks(ctx context.Context, f ListTasksFilter) ([]model.Task, error) {
	var out []model.Task
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		var where []string
		var args []any

		inferredParent := false
		if !f.AllProjects {
			if strings.TrimSpace(f.ProjectKey) == "" && strings.TrimSpace(f.ParentRef) != "" {
				par, err := resolveTaskTx(ctx, tx, "", f.ParentRef)
				if err != nil {
					return err
				}
				where = append(where, "t.project_id = ?", "t.parent_id = ?")
				args = append(args, par.ProjectID, par.ID)
				inferredParent = true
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
		} else if !inferredParent && strings.TrimSpace(f.ParentRef) != "" {
			par, err := resolveTaskTx(ctx, tx, f.ProjectKey, f.ParentRef)
			if err != nil {
				return err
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

		filtered := make([]model.Task, 0, len(tasks))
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
			filtered = append(filtered, t)
		}
		out = filtered
		return nil
	})
	return out, err
}

// GetTree builds the hierarchical task tree for a project (or rooted under a specific task).
func (s *Store) GetTree(ctx context.Context, projectKey string, rootRef string) ([]*model.TaskNode, error) {
	var roots []*model.TaskNode
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		var tasks []model.Task
		var rootParentID *int64

		if strings.TrimSpace(rootRef) != "" {
			rootTask, err := resolveTaskTx(ctx, tx, projectKey, rootRef)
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
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			tasks, err = queryTasksTx(ctx, tx, `
				SELECT `+taskSelectCols+taskFromJoins+`
				WHERE t.project_id = ?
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
			return nil
		}

		roots = []*model.TaskNode{}
		for _, t := range tasks {
			if t.ParentID == nil {
				roots = append(roots, nodes[t.ID])
			}
		}
		return nil
	})
	return roots, err
}

// UpdateTask applies partial updates to a task, optionally clearing needs_update atomically.
func (s *Store) UpdateTask(ctx context.Context, projectKey, ref string, in UpdateTaskInput) (model.Task, error) {
	actorRole, actorName := normalizeActor(in.ActorRole, in.ActorName)
	var updatedKey string

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if in.ExpectedVersion != nil && t.Version != *in.ExpectedVersion {
			return model.NewAppError(
				model.ErrCodeVersionMismatch,
				fmt.Sprintf("version conflict on %s: expected %d, actual %d", t.Key, *in.ExpectedVersion, t.Version),
				"Fetch the latest task state and retry.",
			)
		}
		if t.OwnerRole == model.OwnerUser && in.OwnerRole != nil && *in.OwnerRole != model.OwnerUser && in.ActorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is assigned to user and cannot be reassigned to %s by an agent", t.Key, *in.OwnerRole),
				"Only the user (--actor user) can reassign a for:user task.",
			)
		}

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
		if in.Resolution != nil {
			t.Resolution = strings.TrimSpace(*in.Resolution)
		}
		if in.SortOrder != nil {
			t.SortOrder = *in.SortOrder
		}

		now := nowUTC()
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
		if in.ClearUpdate {
			needsUpdateInt = 0
			staleSrc = nil
			originID = nil
			t.NeedsUpdateReason = ""
			staleAt = nil
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET title = ?, description = ?, acceptance_criteria = ?, kind = ?, owner_role = ?,
			    priority = ?, difficulty = ?, file_refs = ?, resolution = ?, sort_order = ?,
			    needs_update = ?, needs_update_source = ?, needs_update_origin_id = ?,
			    needs_update_reason = ?, needs_update_at = ?,
			    version = version + 1, updated_at = ?
			WHERE id = ?
		`, t.Title, t.Description, t.AcceptanceCriteria, string(t.Kind), string(t.OwnerRole),
			int(t.Priority), string(t.Difficulty), marshalFileRefs(t.FileRefs), t.Resolution, t.SortOrder,
			needsUpdateInt, staleSrc, originID, t.NeedsUpdateReason, staleAt,
			now, t.ID); err != nil {
			return err
		}

		if in.Tags != nil {
			if err := setTaskTagsTx(ctx, tx, t.ProjectID, t.ID, *in.Tags); err != nil {
				return err
			}
		}

		if in.ClearUpdate {
			if _, _, err := maybeAutoCompleteTaskTx(ctx, tx, t.ID, actorRole, actorName); err != nil {
				return err
			}
		}

		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, actorRole, actorName, "task_updated", map[string]any{
			"key":          t.Key,
			"clear_update": in.ClearUpdate,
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
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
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
				fmt.Sprintf("Run `ptm ready --under %s` or `ptm tree %s` to pick an actionable leaf subtask.", t.Key, t.Key),
			)
		}
		if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is assigned to user (%s)", t.Key, t.Kind),
				"Present this task/question to the user. Once answered, record it with `ptm resolve "+t.Key+" --by-user --resolution \"...\"`.",
			)
		}
		if t.NeedsUpdate && !ackStale {
			return model.NewAppError(
				model.ErrCodeGuardrailStaleTask,
				fmt.Sprintf("%s is marked needs_update (%s)", t.Key, t.NeedsUpdateReason),
				"Review and update the task spec first (`ptm update "+t.Key+" --clear-update`), or pass --ack-stale.",
			)
		}
		if t.Status == model.StatusDone || t.Status == model.StatusCancelled {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is already %s", t.Key, t.Status), "Reopen it first with `ptm reopen "+t.Key+"`.")
		}
		if t.EffectiveState == model.EffectiveBlockedExternal {
			return model.NewAppError(model.ErrCodeGuardrailBlocked, fmt.Sprintf("%s is blocked externally", t.Key), "Unblock it first with `ptm unblock`.")
		}
		if len(t.BlockingDeps) > 0 {
			var keys []string
			for _, b := range t.BlockingDeps {
				keys = append(keys, b.Key)
			}
			return model.NewAppError(
				model.ErrCodeGuardrailBlocked,
				fmt.Sprintf("%s is blocked by unfinished dependencies: %s", t.Key, strings.Join(keys, ", ")),
				"Complete blocking tasks first (or inspect them with `ptm context "+t.Key+"`).",
			)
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

// CompleteTask marks a task done, records its resolution, auto-completes eligible parents,
// and returns newly unblocked downstream tasks.
func (s *Store) CompleteTask(ctx context.Context, projectKey, ref, resolution string, byUser, completeChildren, ackStale bool, actorRole model.OwnerRole, actorName string) (model.CompleteResult, error) {
	recordedBy, _ := normalizeActor(actorRole, actorName)
	if byUser {
		actorRole = model.OwnerUser
	}
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var res model.CompleteResult
	var targetKey string

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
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
				"Reopen it first with `ptm reopen "+t.Key+"`.",
			)
		}
		if t.Status == model.StatusDone {
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("%s is already done", t.Key),
				"Reopen it first with `ptm reopen "+t.Key+"` or update resolution with `ptm update "+t.Key+" --resolution \"...\"`.",
			)
		}

		if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is assigned to user and cannot be completed autonomously by an agent", t.Key),
				"Present this task/question to the user and record their answer via `ptm resolve "+t.Key+" --by-user --resolution \"...\"`.",
			)
		}

		if t.NeedsUpdate && !ackStale {
			return model.NewAppError(
				model.ErrCodeGuardrailStaleTask,
				fmt.Sprintf("%s is marked needs_update (%s)", t.Key, t.NeedsUpdateReason),
				"Review and update the task spec first (`ptm update "+t.Key+" --clear-update`), or pass --ack-stale.",
			)
		}

		extBlocked, err := hasBlockedAncestorOrSelfTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		if extBlocked || t.EffectiveState == model.EffectiveBlockedExternal {
			return model.NewAppError(
				model.ErrCodeGuardrailBlocked,
				fmt.Sprintf("%s is blocked externally and cannot be completed", t.Key),
				"Unblock it first with `ptm unblock`.",
			)
		}

		if !t.IsLeaf && t.ChildrenOpen > 0 && !completeChildren {
			return model.NewAppError(
				model.ErrCodeGuardrailComposite,
				fmt.Sprintf("%s still has %d open child task(s)", t.Key, t.ChildrenOpen),
				"Complete all child subtasks first, or pass --complete-children to mark the whole subtree done.",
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

		now := nowUTC()
		var completedDescIDs []int64
		if completeChildren {
			descIDs, err := getDescendantIDsTx(ctx, tx, t.ID, false)
			if err != nil {
				return err
			}
			if len(descIDs) > 0 {
				if err := validateSubtreeForCompletionTx(ctx, tx, t.ID, descIDs, actorRole, ackStale); err != nil {
					return err
				}
				for _, cid := range descIDs {
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks
						SET status = 'done', blocked_reason = '', completed_at = COALESCE(NULLIF(completed_at,''), ?),
						    needs_update = 0, needs_update_source = NULL, needs_update_origin_id = NULL,
						    needs_update_reason = '', needs_update_at = NULL,
						    version = version + 1, updated_at = ?
						WHERE id = ? AND status NOT IN ('done', 'cancelled')
					`, now, now, cid); err != nil {
						return err
					}
				}
				completedDescIDs = descIDs
			}
		}

		resText := t.Resolution
		if strings.TrimSpace(resolution) != "" {
			resText = strings.TrimSpace(resolution)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET status = 'done', resolution = ?, blocked_reason = '',
			    completed_at = ?, needs_update = 0, needs_update_source = NULL,
			    needs_update_origin_id = NULL, needs_update_reason = '', needs_update_at = NULL,
			    version = version + 1, updated_at = ?
			WHERE id = ?
		`, resText, now, now, t.ID); err != nil {
			return err
		}

		completedIDs := append([]int64{t.ID}, completedDescIDs...)
		if t.ParentID != nil {
			autoKeys, autoIDs, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr)
			if err != nil {
				return err
			}
			res.AutoCompleted = autoKeys
			completedIDs = append(completedIDs, autoIDs...)
		}

		unblocked, err := findNewlyUnblockedTx(ctx, tx, completedIDs)
		if err != nil {
			return err
		}
		res.NewlyUnblocked = unblocked

		payload := map[string]any{
			"key":            t.Key,
			"resolution":     resText,
			"auto_completed": res.AutoCompleted,
		}
		if recordedBy != roleStr {
			// An agent recorded this on the user's behalf (--by-user); keep who actually ran it.
			payload["recorded_by"] = recordedBy
		}
		if len(completedDescIDs) > 0 {
			payload["completed_children"] = len(completedDescIDs)
		}
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_completed", payload); err != nil {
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

// BlockTask marks a task externally blocked with a reason.
func (s *Store) BlockTask(ctx context.Context, projectKey, ref, reason string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if t.Status.IsTerminal() {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("cannot block %s because it is %s", t.Key, t.Status), "")
		}
		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'blocked', blocked_reason = ?, version = version + 1, updated_at = ? WHERE id = ?
		`, strings.TrimSpace(reason), now, t.ID); err != nil {
			return err
		}
		if t.ParentID != nil {
			// Blocking the only in-progress child should drop the parent back to todo.
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_blocked", map[string]any{
			"key":    t.Key,
			"reason": strings.TrimSpace(reason),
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

// UnblockTask clears an external block and restores the task to todo (or in_progress if it has active children).
func (s *Store) UnblockTask(ctx context.Context, projectKey, ref string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if t.Status != model.StatusBlocked {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is not externally blocked (status: %s)", t.Key, t.Status), "")
		}
		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'todo', blocked_reason = '', version = version + 1, updated_at = ? WHERE id = ?
		`, now, t.ID); err != nil {
			return err
		}
		if _, _, err := maybeAutoCompleteTaskTx(ctx, tx, t.ID, roleStr, nameStr); err != nil {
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

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is assigned to user and cannot be cancelled autonomously by an agent", t.Key),
				"Present this task to the user or pass --actor user.",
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
		for _, id := range allIDs {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET status = 'cancelled', completed_at = ?, resolution = CASE WHEN id = ? THEN ? ELSE resolution END, blocked_reason = '',
				    needs_update = 0, needs_update_source = NULL, needs_update_origin_id = NULL,
				    needs_update_reason = '', needs_update_at = NULL,
				    version = version + 1, updated_at = ?
				WHERE id = ? AND status != 'done'
			`, now, t.ID, resText, now, id); err != nil {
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
				if _, err := flagSubtreeTx(ctx, tx, dep.ID, flagReason, false, roleStr, nameStr); err != nil {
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

// ReopenTask moves a done or cancelled task back to todo and syncs ancestors.
func (s *Store) ReopenTask(ctx context.Context, projectKey, ref string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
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
		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'todo', completed_at = NULL, resolution = '', blocked_reason = '',
			       version = version + 1, updated_at = ?
			WHERE id = ?
		`, now, t.ID); err != nil {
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
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, key)
	return detail.Task, err
}

// DeleteTask deletes a task (refusing if it has non-cancelled children unless cascade=true)
// and returns the canonical task key plus the open tasks that depended on the deleted
// subtree: their dependency edges are removed with it, so they may become ready.
func (s *Store) DeleteTask(ctx context.Context, projectKey, ref string, cascade bool, actorRole model.OwnerRole, actorName string) (string, []model.TaskRef, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var deletedKey string
	var impacted []model.TaskRef
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is assigned to user and cannot be deleted autonomously by an agent", t.Key),
				"Present this task to the user or pass --actor user.",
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
				"Pass --cascade to delete the entire subtree, or move/delete children first.",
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
		if err := promoteOrphanedStaleOriginsTx(ctx, tx, deletedIDs); err != nil {
			return err
		}
		impacted, err = findImpactedDependentsForSetTx(ctx, tx, deletedIDs)
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, t.ID); err != nil {
			return err
		}
		if t.ParentID != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}
		deletedKey = t.Key
		impactedKeys := make([]string, 0, len(impacted))
		for _, d := range impacted {
			impactedKeys = append(impactedKeys, d.Key)
		}
		return logActivityTx(ctx, tx, t.ProjectID, nil, roleStr, nameStr, "task_deleted", map[string]any{
			"key":                 t.Key,
			"title":               t.Title,
			"cascade":             cascade,
			"impacted_dependents": impactedKeys,
		})
	})
	return deletedKey, impacted, err
}

// MoveTask changes a task's parent_id (or moves it to top-level when newParentRef is "" or "none"),
// checking for cycles/deadlocks in the combined graph and syncing both old and new ancestor chains.
func (s *Store) MoveTask(ctx context.Context, projectKey, ref, newParentRef string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		oldParentID := t.ParentID
		var newParentID int64
		var newParentVal any

		np := strings.TrimSpace(newParentRef)
		if np != "" && !strings.EqualFold(np, "none") && !strings.EqualFold(np, "root") {
			pTask, err := resolveTaskTx(ctx, tx, projectKey, np)
			if err != nil {
				return err
			}
			if pTask.ProjectID != t.ProjectID {
				return model.NewAppError(model.ErrCodeValidation, "cannot move task across projects", "")
			}
			if pTask.Status == model.StatusCancelled {
				return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("cannot move under cancelled task %s", pTask.Key), "")
			}
			newParentID = pTask.ID
			newParentVal = pTask.ID
		}

		if err := validateCombinedGraphTx(ctx, tx, nil, &[2]int64{t.ID, newParentID}); err != nil {
			return err
		}

		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET parent_id = ?, version = version + 1, updated_at = ? WHERE id = ?
		`, newParentVal, now, t.ID); err != nil {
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
	var cleanTitles []string
	for _, raw := range titles {
		s := strings.TrimSpace(raw)
		if s != "" {
			cleanTitles = append(cleanTitles, s)
		}
	}
	if len(cleanTitles) < 2 {
		return nil, model.NewAppError(model.ErrCodeValidation, "split requires at least 2 subtask titles", "Pass multiple --into \"...\" flags.")
	}

	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var createdKeys []string

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		parent, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if parent.Status == model.StatusCancelled {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("cannot split cancelled task %s", parent.Key), "")
		}

		var proj model.Project
		proj, err = resolveProjectTx(ctx, tx, parent.ProjectKey)
		if err != nil {
			return err
		}

		childOwner := parent.OwnerRole
		if ownerOverride != nil {
			if !ownerOverride.Valid() {
				return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid owner_role %q", *ownerOverride), "")
			}
			childOwner = *ownerOverride
		}

		var maxSort float64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(sort_order), 0) FROM tasks WHERE parent_id = ?`, parent.ID).Scan(&maxSort); err != nil {
			return err
		}

		now := nowUTC()
		var prevChildID int64
		for i, title := range cleanTitles {
			taskNum := proj.NextTaskNum
			proj.NextTaskNum++
			key := fmt.Sprintf("%s-%d", proj.Key, taskNum)
			res, err := tx.ExecContext(ctx, `
				INSERT INTO tasks(
					project_id, task_num, key, parent_id, title, kind, status, owner_role,
					priority, difficulty, file_refs, sort_order, version, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, 'task', 'todo', ?, ?, ?, '[]', ?, 1, ?, ?)
			`, proj.ID, taskNum, key, parent.ID, title, string(childOwner), int(parent.Priority), string(parent.Difficulty), maxSort+float64(i+1), now, now)
			if err != nil {
				return err
			}
			cid, _ := res.LastInsertId()
			if chain && prevChildID > 0 {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO task_dependencies(task_id, depends_on_id, created_at) VALUES (?, ?, ?)
				`, cid, prevChildID, now); err != nil {
					return err
				}
			}
			prevChildID = cid
			createdKeys = append(createdKeys, key)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE projects SET next_task_num = ?, updated_at = ? WHERE id = ?
		`, proj.NextTaskNum, now, proj.ID); err != nil {
			return err
		}

		if parent.Status == model.StatusInProgress {
			var inProgKids int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM tasks WHERE parent_id = ? AND status = 'in_progress'`, parent.ID).Scan(&inProgKids); err != nil {
				return err
			}
			if inProgKids == 0 {
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks SET status = 'todo', version = version + 1, updated_at = ? WHERE id = ?
				`, now, parent.ID); err != nil {
					return err
				}
			}
		}

		if _, _, err := syncAncestorsTx(ctx, tx, &parent.ID, roleStr, nameStr); err != nil {
			return err
		}

		return logActivityTx(ctx, tx, proj.ID, &parent.ID, roleStr, nameStr, "task_split", map[string]any{
			"parent":   parent.Key,
			"children": createdKeys,
			"chained":  chain,
		})
	})
	if err != nil {
		return nil, err
	}

	out := make([]model.Task, 0, len(createdKeys))
	for _, k := range createdKeys {
		d, err := s.GetTask(ctx, projectKey, k)
		if err != nil {
			return nil, err
		}
		out = append(out, d.Task)
	}
	return out, nil
}

// AddComment appends a comment to a task.
func (s *Store) AddComment(ctx context.Context, projectKey, ref, body string, authorRole model.OwnerRole, authorName string) (model.Comment, error) {
	clean := strings.TrimSpace(body)
	if clean == "" {
		return model.Comment{}, model.NewAppError(model.ErrCodeValidation, "comment body cannot be empty", "")
	}
	roleStr, nameStr := normalizeActor(authorRole, authorName)
	var out model.Comment

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		now := nowUTC()
		res, err := tx.ExecContext(ctx, `
			INSERT INTO task_comments(task_id, author_role, author_name, body, created_at)
			VALUES (?, ?, ?, ?, ?)
		`, t.ID, roleStr, nameStr, clean, now)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		out = model.Comment{
			ID:         id,
			TaskID:     t.ID,
			TaskKey:    t.Key,
			AuthorRole: model.OwnerRole(roleStr),
			AuthorName: nameStr,
			Body:       clean,
			CreatedAt:  now,
		}
		return logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "comment_added", map[string]any{
			"key": t.Key,
		})
	})
	return out, err
}

// ListActivity returns recent activity events for a project (or across all projects).
func (s *Store) ListActivity(ctx context.Context, projectKey string, allProjects bool, limit int) ([]model.ActivityEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []model.ActivityEvent
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		where := ""
		var args []any
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			where = "WHERE a.project_id = ?"
			args = append(args, p.ID)
		} else {
			where = "WHERE p.archived = 0"
		}
		args = append(args, limit)
		rows, err := tx.QueryContext(ctx, `
			SELECT a.id, a.project_id, p.key, a.task_id, COALESCE(t.key, ''), a.actor_role, a.actor_name, a.action, a.payload_json, a.created_at
			FROM activity_log a
			JOIN projects p ON p.id = a.project_id
			LEFT JOIN tasks t ON t.id = a.task_id
			`+where+`
			ORDER BY a.id DESC
			LIMIT ?
		`, args...)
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
	if out == nil {
		out = []model.ActivityEvent{}
	}
	return out, err
}

// --- Internal rollup & relation helpers used by tasks.go ---

// syncAncestorsTx walks upward from startParentID updating composite parent statuses:
// - If a parent has non-cancelled children:
//   - All children done & !needs_update => auto-complete parent (status='done')
//   - Any child open & parent was 'done' => auto-reopen parent (status='todo' or 'in_progress')
//   - Any child is 'in_progress' & parent is 'todo' => bubble up 'in_progress'
//
// Returns auto-completed keys and IDs.
func syncAncestorsTx(ctx context.Context, tx *sql.Tx, startParentID *int64, actorRole, actorName string) ([]string, []int64, error) {
	var autoKeys []string
	var autoIDs []int64

	curID := startParentID
	for curID != nil {
		var parent model.Task
		var nextParent sql.NullInt64
		var nu int
		var st string
		err := tx.QueryRowContext(ctx, `
			SELECT id, project_id, key, parent_id, status, needs_update
			FROM tasks WHERE id = ?
		`, *curID).Scan(&parent.ID, &parent.ProjectID, &parent.Key, &nextParent, &st, &nu)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		parent.Status = model.Status(st)
		parent.NeedsUpdate = nu != 0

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
		// until someone runs `ptm unblock`.
		if total > 0 && parent.Status != model.StatusCancelled && parent.Status != model.StatusBlocked {
			now := nowUTC()
			if doneCount == total && !parent.NeedsUpdate {
				if parent.Status != model.StatusDone {
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET status = 'done', completed_at = ?, version = version + 1, updated_at = ? WHERE id = ?
					`, now, now, parent.ID); err != nil {
						return nil, nil, err
					}
					autoKeys = append(autoKeys, parent.Key)
					autoIDs = append(autoIDs, parent.ID)
					_ = logActivityTx(ctx, tx, parent.ProjectID, &parent.ID, "system", actorName, "auto_completed", map[string]any{
						"key": parent.Key,
					})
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
					_ = logActivityTx(ctx, tx, parent.ProjectID, &parent.ID, "system", actorName, "auto_reopened", map[string]any{
						"key":    parent.Key,
						"status": newStatus,
					})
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
	return autoKeys, autoIDs, nil
}

func maybeAutoCompleteTaskTx(ctx context.Context, tx *sql.Tx, taskID int64, actorRole, actorName string) ([]string, []int64, error) {
	return syncAncestorsTx(ctx, tx, &taskID, actorRole, actorName)
}

func getDescendantIDsTx(ctx context.Context, tx *sql.Tx, rootID int64, includeTerminal bool) ([]int64, error) {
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

func loadDirectDependenciesTx(ctx context.Context, tx *sql.Tx, taskID int64) ([]model.TaskRef, error) {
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

func loadDirectDependentsTx(ctx context.Context, tx *sql.Tx, taskID int64) ([]model.TaskRef, error) {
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

func loadReferencesForTaskTx(ctx context.Context, tx *sql.Tx, taskID int64) ([]model.Reference, []model.Reference, error) {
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

func loadCommentsTx(ctx context.Context, tx *sql.Tx, taskID int64) ([]model.Comment, error) {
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

func findNewlyUnblockedTx(ctx context.Context, tx *sql.Tx, completedIDs []int64) ([]model.TaskRef, error) {
	if len(completedIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(completedIDs))
	args := make([]any, len(completedIDs))
	for i, id := range completedIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	// Find direct dependents of completedIDs (and their open leaf descendants), then evaluate effective readiness.
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT DISTINCT td.task_id FROM task_dependencies td WHERE td.depends_on_id IN (%s)
	`, strings.Join(placeholders, ",")), args...)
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
	rows.Close()
	if len(candidateRootIDs) == 0 {
		return nil, nil
	}

	_, childrenOf, _, _, err := loadAllTasksLightTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	// Only load and evaluate the candidate subtrees, not every open task in the database.
	candidateSet := make(map[int64]bool)
	var candArgs []any
	var candPH []string
	for _, root := range candidateRootIDs {
		for _, id := range collectSubtreeIDs(root, childrenOf) {
			if !candidateSet[id] {
				candidateSet[id] = true
				candArgs = append(candArgs, id)
				candPH = append(candPH, "?")
			}
		}
	}
	candTasks, err := queryTasksTx(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+
		` WHERE t.status = 'todo' AND t.id IN (`+strings.Join(candPH, ",")+`) ORDER BY t.priority ASC, t.task_num ASC`, candArgs...)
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

func findImpactedDependentsForSetTx(ctx context.Context, tx *sql.Tx, rootSet []int64) ([]model.TaskRef, error) {
	if len(rootSet) == 0 {
		return nil, nil
	}
	inSet := make(map[int64]bool, len(rootSet))
	placeholders := make([]string, len(rootSet))
	args := make([]any, len(rootSet))
	for i, id := range rootSet {
		inSet[id] = true
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT DISTINCT d.id, d.key, d.title, d.status, d.owner_role, d.kind, d.priority, d.difficulty
		FROM task_dependencies td
		JOIN tasks d ON d.id = td.task_id
		WHERE td.depends_on_id IN (%s) AND d.status NOT IN ('done', 'cancelled')
		ORDER BY d.priority ASC, d.task_num ASC
	`, strings.Join(placeholders, ",")), args...)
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

func hasBlockedAncestorOrSelfTx(ctx context.Context, tx *sql.Tx, taskID int64) (bool, error) {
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

func validateSubtreeForCompletionTx(ctx context.Context, tx *sql.Tx, rootID int64, descIDs []int64, actorRole model.OwnerRole, ackStale bool) error {
	placeholders := make([]string, len(descIDs))
	args := make([]any, len(descIDs))
	subtreeSet := make(map[int64]bool, len(descIDs)+1)
	subtreeSet[rootID] = true
	for i, id := range descIDs {
		placeholders[i] = "?"
		args[i] = id
		subtreeSet[id] = true
	}

	descTasks, err := queryTasksTx(ctx, tx, fmt.Sprintf(`
		SELECT `+taskSelectCols+taskFromJoins+`
		WHERE t.id IN (%s)
		ORDER BY t.task_num ASC
	`, strings.Join(placeholders, ",")), args...)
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
				"Present user tasks to the user or resolve them via `ptm resolve "+d.Key+" --by-user --resolution \"...\"`.",
			)
		}
		if d.NeedsUpdate && !ackStale {
			return model.NewAppError(
				model.ErrCodeGuardrailStaleTask,
				fmt.Sprintf("cannot complete subtree: child %s is marked needs_update (%s)", d.Key, d.NeedsUpdateReason),
				"Refresh/clear stale child tasks first, or pass --ack-stale.",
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

func ensureNoUserOwnedInIDsTx(ctx context.Context, tx *sql.Tx, ids []int64, parentKey, action string) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	var userKey string
	err := tx.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT key FROM tasks WHERE id IN (%s) AND owner_role = 'user' LIMIT 1
	`, strings.Join(placeholders, ",")), args...).Scan(&userKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return model.NewAppError(
		model.ErrCodeGuardrailUserTask,
		fmt.Sprintf("cannot %s %s because descendant %s is assigned to user", action, parentKey, userKey),
		"Present user tasks to the user or pass --actor user.",
	)
}

func promoteOrphanedStaleOriginsTx(ctx context.Context, tx *sql.Tx, deletedIDs []int64) error {
	if len(deletedIDs) == 0 {
		return nil
	}
	placeholders := make([]string, len(deletedIDs))
	args := make([]any, 0, len(deletedIDs)*2)
	for i, id := range deletedIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	for _, id := range deletedIDs {
		args = append(args, id)
	}
	inClause := strings.Join(placeholders, ",")
	_, err := tx.ExecContext(ctx, fmt.Sprintf(`
		UPDATE tasks
		SET needs_update_source = 'direct', needs_update_origin_id = id
		WHERE needs_update = 1
		  AND needs_update_origin_id IN (%s)
		  AND id NOT IN (%s)
	`, inClause, inClause), args...)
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

// cancelledAncestorTx returns the key of the nearest cancelled ancestor, or "".
func cancelledAncestorTx(ctx context.Context, tx *sql.Tx, parentID *int64) (string, error) {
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

// flagSubtreeTx flags rootID as needs_update ('direct') and its descendants as 'propagated'.
func flagSubtreeTx(ctx context.Context, tx *sql.Tx, rootID int64, reason string, includeDone bool, actorRole, actorName string) (model.FlagUpdateResult, error) {
	root, err := scanTaskByQuery(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.id = ?`, rootID)
	if err != nil {
		return model.FlagUpdateResult{}, err
	}
	now := nowUTC()
	res := model.FlagUpdateResult{RootKey: root.Key}

	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET needs_update = 1, needs_update_source = 'direct', needs_update_origin_id = ?,
		    needs_update_reason = ?, needs_update_at = ?, version = version + 1, updated_at = ?
		WHERE id = ?
	`, root.ID, reason, now, now, root.ID); err != nil {
		return model.FlagUpdateResult{}, err
	}
	res.FlaggedKeys = append(res.FlaggedKeys, root.Key)

	descIDs, err := getDescendantIDsTx(ctx, tx, root.ID, includeDone)
	if err != nil {
		return model.FlagUpdateResult{}, err
	}
	for _, cid := range descIDs {
		var cKey string
		var cNU int
		var cSrc sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT key, needs_update, needs_update_source FROM tasks WHERE id = ?`, cid).Scan(&cKey, &cNU, &cSrc); err != nil {
			return model.FlagUpdateResult{}, err
		}
		if cNU != 0 && cSrc.String == string(model.StaleDirect) {
			res.AlreadyDirectKeys = append(res.AlreadyDirectKeys, cKey)
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET needs_update = 1, needs_update_source = 'propagated', needs_update_origin_id = ?,
			    needs_update_reason = ?, needs_update_at = ?, version = version + 1, updated_at = ?
			WHERE id = ?
		`, root.ID, reason, now, now, cid); err != nil {
			return model.FlagUpdateResult{}, err
		}
		res.FlaggedKeys = append(res.FlaggedKeys, cKey)
	}

	allSub := append([]int64{root.ID}, descIDs...)
	impacted, err := findImpactedDependentsForSetTx(ctx, tx, allSub)
	if err != nil {
		return model.FlagUpdateResult{}, err
	}
	res.ImpactedDependents = impacted

	_ = logActivityTx(ctx, tx, root.ProjectID, &root.ID, actorRole, actorName, "flagged_needs_update", map[string]any{
		"key":           root.Key,
		"reason":        reason,
		"flagged_count": len(res.FlaggedKeys),
	})
	return res, nil
}
