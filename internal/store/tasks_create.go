package store

import (
	"context"
	"fmt"
	"strings"

	"ptm/internal/model"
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
		return validNewTask{}, validationErr(msg)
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
		return validationErr(fmt.Sprintf("%s cannot reference itself", fromKey))
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_references(from_task_id, to_task_id, relation_type, note, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(from_task_id, to_task_id, relation_type) DO UPDATE SET note = excluded.note
	`, fromID, toID, string(rt), note, now)
	return err
}
