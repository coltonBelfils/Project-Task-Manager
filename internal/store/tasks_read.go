package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"ptm/internal/model"
)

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
	switch {
	case f.Status == nil:
	case *f.Status == model.StatusFilterInReview:
		where = append(where, "t.review != ''")
	default:
		where = append(where, "t.status = ? AND t.review = ''")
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
		return nil, validationErr("max_depth must be >= 0")
	}
	if opts.Status != nil && !opts.Status.ValidFilter() {
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid status %q", *opts.Status), model.StatusFilterHint)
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
					if n.HasStatus(*opts.Status) || len(keptChildren) > 0 {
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
