package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"ptm/internal/model"
)

// ReadyOptions filters actionable leaf tasks.
type ReadyOptions struct {
	ProjectKey       string
	AllProjects      bool
	OwnerRole        *model.OwnerRole
	Difficulty       *model.Difficulty
	UnderRef         string
	IncludeStale     bool
	IncludeComposite bool
}

// GetReady returns unblocked todo leaf tasks ordered by downstream impact, priority, and sort order.
func (s *Store) GetReady(ctx context.Context, opts ReadyOptions) ([]model.Task, error) {
	var out []model.Task
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		var where []string
		var args []any

		where = append(where, "t.status = 'todo'")
		var underSet map[int64]bool
		if !opts.AllProjects {
			if strings.TrimSpace(opts.ProjectKey) == "" && strings.TrimSpace(opts.UnderRef) != "" {
				root, err := resolveTaskTx(ctx, tx, "", opts.UnderRef)
				if err != nil {
					return err
				}
				where = append(where, "t.project_id = ?")
				args = append(args, root.ProjectID)
				descIDs, err := getDescendantIDsTx(ctx, tx, root.ID, false)
				if err != nil {
					return err
				}
				underSet = make(map[int64]bool, len(descIDs)+1)
				underSet[root.ID] = true
				for _, id := range descIDs {
					underSet[id] = true
				}
			} else {
				p, err := resolveProjectTx(ctx, tx, opts.ProjectKey)
				if err != nil {
					return err
				}
				where = append(where, "t.project_id = ?")
				args = append(args, p.ID)
			}
		} else {
			where = append(where, "p.archived = 0")
		}
		if opts.OwnerRole != nil {
			where = append(where, "t.owner_role = ?")
			args = append(args, string(*opts.OwnerRole))
		}
		if opts.Difficulty != nil {
			where = append(where, "t.difficulty = ?")
			args = append(args, string(*opts.Difficulty))
		}

		if underSet == nil && strings.TrimSpace(opts.UnderRef) != "" {
			root, err := resolveTaskTx(ctx, tx, opts.ProjectKey, opts.UnderRef)
			if err != nil {
				return err
			}
			descIDs, err := getDescendantIDsTx(ctx, tx, root.ID, false)
			if err != nil {
				return err
			}
			underSet = make(map[int64]bool, len(descIDs)+1)
			underSet[root.ID] = true
			for _, id := range descIDs {
				underSet[id] = true
			}
		}

		tasks, err := queryTasksTx(ctx, tx, `
			SELECT `+taskSelectCols+taskFromJoins+`
			WHERE `+strings.Join(where, " AND ")+`
		`, args...)
		if err != nil {
			return err
		}
		if err := loadTagsForTasksTx(ctx, tx, tasks); err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}

		for _, t := range tasks {
			if underSet != nil && !underSet[t.ID] {
				continue
			}
			if !opts.IncludeComposite && !t.IsLeaf {
				continue
			}
			if t.EffectiveState == model.EffectiveBlockedByDeps || t.EffectiveState == model.EffectiveBlockedExternal {
				continue
			}
			if t.NeedsUpdate && !opts.IncludeStale {
				continue
			}
			out = append(out, t)
		}

		sortTasksForWork(out)
		return nil
	})
	if out == nil {
		out = []model.Task{}
	}
	return out, err
}

func sortTasksForWork(tasks []model.Task) {
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].UnblocksCount != tasks[j].UnblocksCount {
			return tasks[i].UnblocksCount > tasks[j].UnblocksCount
		}
		if tasks[i].Priority != tasks[j].Priority {
			return tasks[i].Priority < tasks[j].Priority
		}
		if tasks[i].SortOrder != tasks[j].SortOrder {
			return tasks[i].SortOrder < tasks[j].SortOrder
		}
		return tasks[i].TaskNum < tasks[j].TaskNum
	})
}

// GetUserQueue returns all open, unblocked user-owned tasks sorted by how many downstream tasks they unblock.
func (s *Store) GetUserQueue(ctx context.Context, projectKey string, allProjects bool) ([]model.UserQueueItem, error) {
	var out []model.UserQueueItem
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		var where string
		var args []any
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			where = "t.project_id = ? AND t.owner_role = 'user' AND t.status IN ('todo', 'in_progress')"
			args = append(args, p.ID)
		} else {
			where = "p.archived = 0 AND t.owner_role = 'user' AND t.status IN ('todo', 'in_progress')"
		}

		tasks, err := queryTasksTx(ctx, tx, `
			SELECT `+taskSelectCols+taskFromJoins+`
			WHERE `+where+`
		`, args...)
		if err != nil {
			return err
		}
		if err := loadTagsForTasksTx(ctx, tx, tasks); err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}

		byID, childrenOf, _, dependentsOf, err := loadAllTasksLightTx(ctx, tx)
		if err != nil {
			return err
		}

		var eligible []model.Task
		for _, t := range tasks {
			if !t.IsLeaf || len(t.BlockingDeps) > 0 || t.EffectiveState == model.EffectiveBlockedExternal {
				continue
			}
			eligible = append(eligible, t)
		}
		sortTasksForWork(eligible)

		out = make([]model.UserQueueItem, 0, len(eligible))
		for _, t := range eligible {
			waiting := collectWaitingTaskRefs(t.ID, byID, childrenOf, dependentsOf)
			out = append(out, model.UserQueueItem{
				Task:         t,
				WaitingTasks: waiting,
			})
		}
		return nil
	})
	return out, err
}

func collectWaitingTaskRefs(startID int64, byID map[int64]lightTask, childrenOf, dependentsOf map[int64][]int64) []model.TaskRef {
	visited := make(map[int64]bool)
	queue := []int64{}
	var refs []model.TaskRef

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
			if cur != startID {
				refs = append(refs, model.TaskRef{
					ID:         lt.id,
					Key:        lt.key,
					Title:      lt.title,
					Status:     lt.status,
					OwnerRole:  lt.ownerRole,
					Kind:       lt.kind,
					Priority:   lt.priority,
					Difficulty: lt.difficulty,
				})
			}
			for _, cid := range childrenOf[cur] {
				subQ = append(subQ, cid)
			}
		}
	}

	for _, dep := range dependentsOf[startID] {
		enqueueSubtree(dep)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nxt := range dependentsOf[cur] {
			enqueueSubtree(nxt)
		}
	}
	return refs
}

// GetNext returns the prioritized dashboard for an AI agent: ready agent work,
// blocking user decisions/tasks, needs_update tasks, and currently in_progress work.
func (s *Store) GetNext(ctx context.Context, projectKey string, allProjects bool, limit int) (model.NextReport, error) {
	if limit <= 0 {
		limit = 10
	}
	report := model.NextReport{
		ProjectKey:   strings.ToUpper(strings.TrimSpace(projectKey)),
		ReadyAgent:   []model.Task{},
		BlockingUser: []model.UserQueueItem{},
		OtherUser:    []model.UserQueueItem{},
		NeedsUpdate:  []model.Task{},
		InProgress:   []model.Task{},
	}

	agentRole := model.OwnerAgent
	readyAgent, err := s.GetReady(ctx, ReadyOptions{
		ProjectKey:  projectKey,
		AllProjects: allProjects,
		OwnerRole:   &agentRole,
	})
	if err != nil {
		return report, err
	}
	if len(readyAgent) > limit {
		readyAgent = readyAgent[:limit]
	}
	report.ReadyAgent = readyAgent

	userItems, err := s.GetUserQueue(ctx, projectKey, allProjects)
	if err != nil {
		return report, err
	}
	for _, item := range userItems {
		if item.UnblocksCount > 0 {
			report.BlockingUser = append(report.BlockingUser, item)
		} else {
			report.OtherUser = append(report.OtherUser, item)
		}
	}
	if len(report.OtherUser) > limit {
		report.OtherUser = report.OtherUser[:limit]
	}

	staleFlag := true
	staleTasks, err := s.ListTasks(ctx, ListTasksFilter{
		ProjectKey:  projectKey,
		AllProjects: allProjects,
		NeedsUpdate: &staleFlag,
	})
	if err != nil {
		return report, err
	}
	for _, t := range staleTasks {
		if !t.Status.IsTerminal() {
			report.NeedsUpdate = append(report.NeedsUpdate, t)
		}
	}
	if len(report.NeedsUpdate) > limit {
		report.NeedsUpdate = report.NeedsUpdate[:limit]
	}

	inProgStatus := model.StatusInProgress
	inProg, err := s.ListTasks(ctx, ListTasksFilter{
		ProjectKey:  projectKey,
		AllProjects: allProjects,
		Status:      &inProgStatus,
		LeavesOnly:  true,
	})
	if err != nil {
		return report, err
	}
	report.InProgress = inProg

	return report, nil
}

// GetContext returns a comprehensive single-call dossier for an AI agent about to work on a task.
func (s *Store) GetContext(ctx context.Context, projectKey, ref string) (model.ContextDossier, error) {
	var dossier model.ContextDossier
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		proj, err := resolveProjectTx(ctx, tx, t.ProjectKey)
		if err != nil {
			return err
		}
		dossier.Project = proj

		tasks := []model.Task{t}
		if err := loadTagsForTasksTx(ctx, tx, tasks); err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}
		dossier.Task = tasks[0]

		// Build ancestor chain from root -> immediate parent.
		var ancestors []model.TaskRef
		curParent := t.ParentID
		for curParent != nil {
			anc, err := scanTaskByQuery(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.id = ?`, *curParent)
			if err != nil {
				break
			}
			ancestors = append(ancestors, model.TaskRef{
				ID:         anc.ID,
				Key:        anc.Key,
				Title:      anc.Title,
				Status:     anc.Status,
				OwnerRole:  anc.OwnerRole,
				Kind:       anc.Kind,
				Priority:   anc.Priority,
				Difficulty: anc.Difficulty,
				Resolution: anc.Resolution,
			})
			curParent = anc.ParentID
		}
		for i, j := 0, len(ancestors)-1; i < j; i, j = i+1, j-1 {
			ancestors[i], ancestors[j] = ancestors[j], ancestors[i]
		}
		if ancestors == nil {
			ancestors = []model.TaskRef{}
		}
		dossier.Ancestors = ancestors

		// Direct children.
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
		dossier.Children = children

		// Own dependencies (including completed ones so recorded resolutions/decisions are visible).
		ownDeps, err := loadDirectDependenciesTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		dossier.OwnDependencies = ownDeps

		// Inherited dependencies from ancestors.
		inherited := []model.TaskRef{}
		seenInherited := make(map[int64]bool)
		for _, anc := range ancestors {
			ancDeps, err := loadDirectDependenciesTx(ctx, tx, anc.ID)
			if err != nil {
				return err
			}
			for _, d := range ancDeps {
				if seenInherited[d.ID] {
					continue
				}
				seenInherited[d.ID] = true
				d.Inherited = true
				d.ViaKey = anc.Key
				inherited = append(inherited, d)
			}
		}
		dossier.InheritedDeps = inherited

		unblocks, err := loadDirectDependentsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		dossier.Unblocks = unblocks

		refs, refBy, err := loadReferencesForTaskTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		dossier.References = refs
		dossier.ReferencedBy = refBy

		comments, err := loadCommentsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		dossier.Comments = comments
		return nil
	})
	return dossier, err
}

// Search performs key lookup + FTS5 full-text search across task fields.
func (s *Store) Search(ctx context.Context, projectKey string, allProjects bool, query string) ([]model.Task, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []model.Task{}, nil
	}

	var out []model.Task
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		var projFilter string
		var projArgs []any
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			projFilter = " AND t.project_id = ?"
			projArgs = append(projArgs, p.ID)
		} else {
			projFilter = " AND p.archived = 0"
		}

		seen := make(map[int64]bool)

		// 1. Exact task key match first (bare numbers resolve within the active project).
		keyQuery := strings.ToUpper(q)
		if n, err := strconv.ParseInt(q, 10, 64); err == nil && n > 0 && !allProjects {
			if p, err := resolveProjectTx(ctx, tx, projectKey); err == nil {
				keyQuery = fmt.Sprintf("%s-%d", p.Key, n)
			}
		}
		keyArgs := append([]any{keyQuery}, projArgs...)
		keyMatches, err := queryTasksTx(ctx, tx, `
			SELECT `+taskSelectCols+taskFromJoins+`
			WHERE UPPER(t.key) = ?`+projFilter, keyArgs...)
		if err != nil {
			return err
		}
		for _, t := range keyMatches {
			seen[t.ID] = true
			out = append(out, t)
		}

		// 2. Safe FTS5 query (quote each whitespace token to avoid syntax errors on '-' or ':').
		ftsExpr := buildSafeFTSQuery(q)
		if ftsExpr != "" {
			ftsArgs := append([]any{ftsExpr}, projArgs...)
			ftsMatches, err := queryTasksTx(ctx, tx, `
				SELECT `+taskSelectCols+taskFromJoins+`
				JOIN tasks_fts ON tasks_fts.rowid = t.id
				WHERE tasks_fts MATCH ?`+projFilter+`
				ORDER BY bm25(tasks_fts) ASC
			`, ftsArgs...)
			if err != nil {
				// Don't silently fall back to partial results if the FTS index is broken.
				return fmt.Errorf("full-text search: %w", err)
			}
			for _, t := range ftsMatches {
				if !seen[t.ID] {
					seen[t.ID] = true
					out = append(out, t)
				}
			}
		}

		// 3. Always search key substrings, file_refs, and tags (with escaped LIKE wildcards) so FTS hits don't mask path/tag matches.
		const searchLimit = 100
		likePat := "%" + escapeLike(q) + "%"
		metaArgs := append([]any{likePat, likePat, likePat}, projArgs...)
		metaMatches, err := queryTasksTx(ctx, tx, `
			SELECT `+taskSelectCols+taskFromJoins+`
			WHERE (
				t.key LIKE ? ESCAPE '\'
				OR t.file_refs LIKE ? ESCAPE '\'
				OR EXISTS (
					SELECT 1 FROM task_tags tt
					JOIN tags tg ON tg.id = tt.tag_id
					WHERE tt.task_id = t.id AND tg.name LIKE ? ESCAPE '\'
				)
			)`+projFilter+`
			ORDER BY t.updated_at DESC
			LIMIT 100
		`, metaArgs...)
		if err != nil {
			return err
		}
		for _, t := range metaMatches {
			if !seen[t.ID] {
				seen[t.ID] = true
				out = append(out, t)
			}
		}

		// 4. Broad LIKE fallback across text columns if nothing matched yet.
		if len(out) == 0 {
			likeArgs := append([]any{likePat, likePat, likePat, likePat, likePat}, projArgs...)
			likeMatches, err := queryTasksTx(ctx, tx, `
				SELECT `+taskSelectCols+taskFromJoins+`
				WHERE (
					t.title LIKE ? ESCAPE '\'
					OR t.description LIKE ? ESCAPE '\'
					OR t.acceptance_criteria LIKE ? ESCAPE '\'
					OR t.resolution LIKE ? ESCAPE '\'
					OR t.needs_update_reason LIKE ? ESCAPE '\'
				)`+projFilter+`
				ORDER BY t.updated_at DESC
				LIMIT 100
			`, likeArgs...)
			if err != nil {
				return err
			}
			for _, t := range likeMatches {
				if !seen[t.ID] {
					seen[t.ID] = true
					out = append(out, t)
				}
			}
		}

		if len(out) > searchLimit {
			out = out[:searchLimit]
		}

		if err := loadTagsForTasksTx(ctx, tx, out); err != nil {
			return err
		}
		return computeEffectiveStatesTx(ctx, tx, out)
	})
	if out == nil {
		out = []model.Task{}
	}
	return out, err
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func buildSafeFTSQuery(q string) string {
	fields := strings.Fields(q)
	if len(fields) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(fields))
	for _, f := range fields {
		clean := strings.ReplaceAll(f, `"`, `""`)
		if clean != "" {
			quoted = append(quoted, `"`+clean+`"`)
		}
	}
	return strings.Join(quoted, " AND ")
}

// Lint audits a project (or all projects) for structural or atomicity issues.
func (s *Store) Lint(ctx context.Context, projectKey string, allProjects bool) ([]model.LintIssue, error) {
	issues := []model.LintIssue{}
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		var where string
		var args []any
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			where = "WHERE t.project_id = ?"
			args = append(args, p.ID)
		} else {
			where = "WHERE p.archived = 0"
		}

		tasks, err := queryTasksTx(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+where+` ORDER BY t.task_num ASC`, args...)
		if err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}

		if cycle, err := findAnyCycleTx(ctx, tx); err != nil {
			return err
		} else if cycle != nil {
			issues = append(issues, model.LintIssue{
				Severity: "warning",
				Code:     "DEPENDENCY_CYCLE",
				TaskKey:  cycle[0],
				Message:  "Tasks wait on each other in a cycle: " + strings.Join(cycle, " -> "),
				Hint:     "Remove one dependency in the cycle with `ptm dep rm`.",
			})
		}

		now := time.Now().UTC()
		for _, t := range tasks {
			if t.Status.IsTerminal() {
				continue
			}

			// 1. Depending on a cancelled task.
			for _, b := range t.BlockingDeps {
				if !b.Inherited && b.Status == model.StatusCancelled {
					issues = append(issues, model.LintIssue{
						Severity: "warning",
						Code:     "DEPENDENCY_CANCELLED",
						TaskKey:  t.Key,
						Title:    t.Title,
						Message:  fmt.Sprintf("Depends on cancelled task %s (%s)", b.Key, b.Title),
						Hint:     fmt.Sprintf("Remove dependency (`ptm dep rm %s --on %s`) or reopen %s.", t.Key, b.Key, b.Key),
					})
				}
			}

			// 2. Active in_progress task flagged as needs_update.
			if t.Status == model.StatusInProgress && t.NeedsUpdate {
				issues = append(issues, model.LintIssue{
					Severity: "warning",
					Code:     "IN_PROGRESS_STALE",
					TaskKey:  t.Key,
					Title:    t.Title,
					Message:  fmt.Sprintf("Task is in_progress while flagged needs_update: %s", t.NeedsUpdateReason),
					Hint:     fmt.Sprintf("Review and refresh spec (`ptm update %s --clear-update`).", t.Key),
				})
			}

			// 3. Potentially non-atomic leaf task.
			if t.IsLeaf && (len(t.Description) > 800 || len(t.FileRefs) > 5) {
				issues = append(issues, model.LintIssue{
					Severity: "info",
					Code:     "POSSIBLE_NON_ATOMIC",
					TaskKey:  t.Key,
					Title:    t.Title,
					Message:  fmt.Sprintf("Leaf task has large scope (%d description chars, %d file refs)", len(t.Description), len(t.FileRefs)),
					Hint:     fmt.Sprintf("Consider breaking into smaller subtasks with `ptm split %s --into ...`.", t.Key),
				})
			}

			// 4. User decision/question missing details.
			if t.OwnerRole == model.OwnerUser && (t.Kind == model.KindDecision || t.Kind == model.KindQuestion) && strings.TrimSpace(t.Description) == "" {
				issues = append(issues, model.LintIssue{
					Severity: "info",
					Code:     "USER_DECISION_EMPTY_DESC",
					TaskKey:  t.Key,
					Title:    t.Title,
					Message:  "User decision/question has no description context or options",
					Hint:     fmt.Sprintf("Add options or context with `ptm update %s --desc \"...\"` so the user can decide quickly.", t.Key),
				})
			}

			// 5. Long-standing stale task (>7 days).
			if t.NeedsUpdate && t.NeedsUpdateAt != "" {
				if ts, err := time.Parse(time.RFC3339Nano, t.NeedsUpdateAt); err == nil {
					if now.Sub(ts) > 7*24*time.Hour {
						issues = append(issues, model.LintIssue{
							Severity: "warning",
							Code:     "STALE_OVER_7_DAYS",
							TaskKey:  t.Key,
							Title:    t.Title,
							Message:  "Task has been flagged needs_update for over 7 days",
							Hint:     fmt.Sprintf("Update or cancel %s.", t.Key),
						})
					}
				}
			}
		}
		return nil
	})
	return issues, err
}
