package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"ptm/internal/model"
)

// ReadyOptions filters actionable leaf tasks.
type ReadyOptions struct {
	ProjectKey       string
	AllProjects      bool
	UnderRef         string
	IncludeStale     bool
	IncludeComposite bool
	// Filter narrows the ready tasks; its scope and IncludeRolledUp do not apply.
	Filter ListTasksFilter
}

// GetReady returns unblocked todo leaf tasks ordered by downstream impact, priority, and sort order.
func (s *Store) GetReady(ctx context.Context, opts ReadyOptions) ([]model.Task, error) {
	var out []model.Task
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var where []string
		var args []any

		where = append(where, ownedBy, "t.status = 'todo'")
		args = append(args, tx.userID)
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
		filter := opts.Filter
		filter.ProjectKey = opts.ProjectKey
		conds, condArgs, err := filter.conditionsTx(ctx, tx)
		if err != nil {
			return err
		}
		where, args = append(where, conds...), append(args, condArgs...)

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

		for _, t := range filter.keep(tasks) {
			if underSet != nil && !underSet[t.ID] {
				continue
			}
			// Composites wait on their open children; one whose children are all done (a for:user
			// parent awaiting resolution) is itself actionable.
			if !opts.IncludeComposite && t.ChildrenOpen > 0 {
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

// awaitsUser reports whether an enriched user-owned task belongs in the user queue: open, not
// blocked itself, and with no unfinished prerequisites or subtasks. Started and needs_update
// tasks still wait on the user, and so does a question under a blocked parent: an agent may
// park the parent, but not take the question out of the user's sight (PTM-950).
func awaitsUser(t model.Task) bool {
	return (t.Status == model.StatusTodo || t.Status == model.StatusInProgress) &&
		t.ChildrenOpen == 0 && len(t.BlockingDeps) == 0
}

// GetUserQueue returns all open, unblocked user-owned tasks sorted by how many downstream tasks they unblock.
func (s *Store) GetUserQueue(ctx context.Context, projectKey string, allProjects bool) ([]model.UserQueueItem, error) {
	var out []model.UserQueueItem
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where := ownedBy + " AND t.owner_role = 'user' AND t.status IN ('todo', 'in_progress')"
		args := []any{tx.userID}
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			where += " AND t.project_id = ?"
			args = append(args, p.ID)
		} else {
			where += " AND p.archived = 0"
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

		g, err := loadGraphTx(ctx, tx)
		if err != nil {
			return err
		}
		byID, childrenOf, dependentsOf := g.byID, g.childrenOf, g.dependentsOf

		var eligible []model.Task
		for _, t := range tasks {
			if awaitsUser(t) {
				eligible = append(eligible, t)
			}
		}
		sortTasksForWork(eligible)

		out = make([]model.UserQueueItem, 0, len(eligible))
		for _, t := range eligible {
			item := model.UserQueueItem{Task: t, WaitingTasks: collectWaitingTaskRefs(t.ID, byID, childrenOf, dependentsOf)}
			if t.EffectiveState == model.EffectiveBlockedExternal {
				if item.UnderBlock, err = parentBlockTx(ctx, tx, g, t.ID); err != nil {
					return err
				}
			}
			out = append(out, item)
		}
		return loadUserTaskEditsTx(ctx, tx, out)
	})
	return out, err
}

// parentBlockTx returns the nearest externally blocked parent of a task, nil when there is none.
func parentBlockTx(ctx context.Context, tx *Tx, g *graphSnapshot, id int64) (*model.ParentBlock, error) {
	for p, steps := g.byID[id].parentID, 0; p != nil && steps <= len(g.byID); p, steps = g.byID[*p].parentID, steps+1 {
		if g.byID[*p].status != model.StatusBlocked {
			continue
		}
		var b model.ParentBlock
		err := tx.QueryRowContext(ctx, `SELECT key, blocked_reason FROM tasks WHERE id = ?`, *p).Scan(&b.Key, &b.Reason)
		return &b, err
	}
	return nil, nil
}

func collectWaitingTaskRefs(startID int64, byID map[int64]lightTask, childrenOf, dependentsOf map[int64][]int64) []model.TaskRef {
	var refs []model.TaskRef
	for _, id := range transitiveWaiters(startID, byID, childrenOf, dependentsOf) {
		lt := byID[id]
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
	return refs
}

// GetNext returns the prioritized dashboard for an AI agent: ready agent work,
// blocking user decisions/tasks, needs_update tasks, and currently in_progress work.
func (s *Store) GetNext(ctx context.Context, projectKey string, allProjects bool, limit int) (model.NextReport, error) {
	if limit <= 0 {
		limit = 10
	}
	_, _ = s.EvaluateWaits(ctx, projectKey, allProjects)
	var report model.NextReport
	// One transaction, so every section describes the same snapshot.
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		report, err = s.buildNext(context.WithValue(ctx, sharedTxKey{}, tx), projectKey, allProjects, limit)
		return err
	})
	return report, err
}

// buildNext assembles GetNext's report from store calls that join the transaction in ctx.
func (s *Store) buildNext(ctx context.Context, projectKey string, allProjects bool, limit int) (model.NextReport, error) {
	report := model.NextReport{
		ProjectKey:   strings.ToUpper(strings.TrimSpace(projectKey)),
		ReadyAgent:   []model.Task{},
		BlockingUser: []model.UserQueueItem{},
		OtherUser:    []model.UserQueueItem{},
		NeedsUpdate:  []model.Task{},
		InProgress:   []model.Task{},
		DueForReview: []model.Task{},
	}

	agentRole := model.OwnerAgent
	readyAgent, err := s.GetReady(ctx, ReadyOptions{
		ProjectKey:  projectKey,
		AllProjects: allProjects,
		Filter:      ListTasksFilter{OwnerRole: &agentRole},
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
	// --limit applies to every section (PTM-74).
	if len(report.BlockingUser) > limit {
		report.BlockingUser = report.BlockingUser[:limit]
	}
	if len(report.OtherUser) > limit {
		report.OtherUser = report.OtherUser[:limit]
	}
	if report.PendingTierChanges, err = s.PendingExpenseTierChanges(ctx, projectKey, allProjects); err != nil {
		return report, err
	}
	if len(report.PendingTierChanges) > limit {
		report.PendingTierChanges = report.PendingTierChanges[:limit]
	}
	if len(report.PendingTierChanges) > 0 {
		report.PendingTierChangesHint = PendingTierChangesHint
	}

	staleFlag := true
	staleTasks, err := s.ListTasks(ctx, ListTasksFilter{
		ProjectKey:  projectKey,
		AllProjects: allProjects,
		NeedsUpdate: &staleFlag,
		// Same set as ListStale and the summary count.
		IncludeRolledUp: true,
	})
	if err != nil {
		return report, err
	}
	report.NeedsUpdate = append(report.NeedsUpdate, staleTasks...)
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
	if len(inProg) > limit {
		inProg = inProg[:limit]
	}
	report.InProgress = inProg

	blockedStatus := model.StatusBlocked
	blocked, err := s.ListTasks(ctx, ListTasksFilter{
		ProjectKey:  projectKey,
		AllProjects: allProjects,
		Status:      &blockedStatus,
	})
	if err != nil {
		return report, err
	}
	today := Today()
	for _, t := range blocked {
		if t.ReviewAfter != "" && t.ReviewAfter <= today {
			report.DueForReview = append(report.DueForReview, t)
		}
	}
	sort.SliceStable(report.DueForReview, func(i, j int) bool {
		return report.DueForReview[i].ReviewAfter < report.DueForReview[j].ReviewAfter
	})
	if len(report.DueForReview) > limit {
		report.DueForReview = report.DueForReview[:limit]
	}
	if report.PendingLandings, err = s.PendingLandings(ctx, projectKey, allProjects); err != nil {
		return report, err
	}
	if len(report.PendingLandings) > limit {
		report.PendingLandings = report.PendingLandings[:limit]
	}

	if !allProjects {
		summary, err := s.GetProject(ctx, projectKey)
		if err != nil {
			return report, err
		}
		report.Summary = &summary
		report.ProjectKey = summary.Key
		pinned, err := s.ListNotes(ctx, NoteFilter{ProjectKey: projectKey, IncludeGlobal: true, PinnedOnly: true, Audience: model.NoteAudienceLead})
		if err != nil {
			return report, err
		}
		if len(pinned) > 0 {
			report.Notes = pinned
		}
	} else {
		pinned, err := s.ListNotes(ctx, NoteFilter{GlobalOnly: true, PinnedOnly: true, Audience: model.NoteAudienceLead})
		if err != nil {
			return report, err
		}
		if len(pinned) > 0 {
			report.Notes = pinned
		}
	}

	return report, nil
}

// StaleReadyAfter is how long a ready agent leaf can sit untouched before lint reports STALE_READY.
const StaleReadyAfter = 21 * 24 * time.Hour

// GetContext returns a comprehensive single-call dossier for an AI agent about to work on a task.
func (s *Store) GetContext(ctx context.Context, projectKey, ref string) (model.ContextDossier, error) {
	var dossier model.ContextDossier
	err := s.withReadTx(ctx, func(tx *Tx) error {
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
		if err := loadWaitChecksTx(ctx, tx, tasks); err != nil {
			return err
		}
		dossier.Task = tasks[0]

		// Build ancestor chain from root -> immediate parent.
		var ancestors []model.TaskRef
		curParent := t.ParentID
		seenAncestor := map[int64]bool{}
		for curParent != nil && !seenAncestor[*curParent] { // never loop on a corrupt cycle
			seenAncestor[*curParent] = true
			anc, err := scanTaskByQuery(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.id = ?`, *curParent)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return err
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

		// Direct children (excluding subtasks that have been rolled up into this task).
		children, err := queryTasksTx(ctx, tx, `
			SELECT `+taskSelectCols+taskFromJoins+`
			WHERE t.parent_id = ? AND t.rolled_up_into_id IS NULL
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
		if dossier.StaleWhen, dossier.MakesStale, err = loadRulesForTaskTx(ctx, tx, t.ID); err != nil {
			return err
		}

		comments, err := loadCommentsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		dossier.Comments = comments
		tags := dossier.Task.Tags
		if tags == nil {
			tags = t.Tags
		}
		notes, other, err := partitionNotesTx(ctx, tx, t.ProjectID, tags, t.FileRefs)
		if err != nil {
			return err
		}
		dossier.Notes, dossier.OtherNotes = notes, other
		telemetry, err := loadTaskTelemetrySummaryTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		dossier.Telemetry = telemetry
		return nil
	})
	return dossier, err
}

// Search match modes.
const (
	// SearchWord matches whole words in text, whole tags/tag words, exact keys, and file refs
	// by path segment or file stem. Queries with punctuation (paths, "100%") also match file
	// refs and tags as substrings. This is the default.
	SearchWord = "word"
	// SearchPrefix matches words, tags, path segments and keys that start with the query.
	SearchPrefix = "prefix"
	// SearchSubstring matches the query anywhere in keys, text, file refs and tags.
	SearchSubstring = "substring"
)
