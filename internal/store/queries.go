package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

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
		pinned, err := s.ListNotes(ctx, NoteFilter{ProjectKey: projectKey, PinnedOnly: true})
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

// SearchOptions configures SearchWithOptions.
type SearchOptions struct {
	ProjectKey  string
	AllProjects bool
	Query       string
	Mode        string // word (default), prefix, substring
	// MaxResults caps the matches loaded (default 1000).
	MaxResults int
	// Filter narrows the matches; its scope and IncludeRolledUp do not apply.
	Filter ListTasksFilter
}

// Search performs word-mode search (see SearchWithOptions) capped at 100 results.
func (s *Store) Search(ctx context.Context, projectKey string, allProjects bool, query string) ([]model.Task, error) {
	return s.SearchWithOptions(ctx, SearchOptions{ProjectKey: projectKey, AllProjects: allProjects, Query: query, MaxResults: 100})
}

// SearchWithOptions finds tasks by key, full text (title weighted highest), file refs and tags.
// Results are ordered: exact key, text matches by relevance, then file-ref/tag/key matches.
func (s *Store) SearchWithOptions(ctx context.Context, opts SearchOptions) ([]model.Task, error) {
	// A NUL byte would end the FTS5 expression early and fail as an SQL error.
	q := strings.TrimSpace(strings.ReplaceAll(opts.Query, "\x00", " "))
	if q == "" {
		return []model.Task{}, nil
	}
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = SearchWord
	}
	if mode != SearchWord && mode != SearchPrefix && mode != SearchSubstring {
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid search mode %q", opts.Mode), "Valid modes: word, prefix, substring.")
	}
	maxResults := opts.MaxResults
	if maxResults <= 0 {
		maxResults = 1000
	}
	projectKey, allProjects := opts.ProjectKey, opts.AllProjects

	var out []model.Task
	err := s.withReadTx(ctx, func(tx *Tx) error {
		projFilter := " AND" + ownedBy
		projArgs := []any{tx.userID}
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			projFilter += " AND t.project_id = ?"
			projArgs = append(projArgs, p.ID)
		} else {
			projFilter += " AND p.archived = 0"
		}
		filter := opts.Filter
		filter.ProjectKey = projectKey
		conds, condArgs, err := filter.conditionsTx(ctx, tx)
		if err != nil {
			return err
		}
		for _, c := range conds {
			projFilter += " AND " + c
		}
		projArgs = append(projArgs, condArgs...)

		seen := make(map[int64]bool)
		appendNew := func(tasks []model.Task) {
			for _, t := range tasks {
				if !seen[t.ID] {
					seen[t.ID] = true
					out = append(out, t)
				}
			}
		}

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
		appendNew(keyMatches)

		likePat := "%" + escapeLike(q) + "%"

		// 2. Text: FTS5 whole-word (or prefix) match, title weighted highest. Substring mode
		// uses LIKE over the same columns instead, since FTS cannot match inside words.
		if mode == SearchSubstring {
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
				ORDER BY (t.title LIKE ? ESCAPE '\') DESC, t.updated_at DESC
				LIMIT ?
			`, append(likeArgs, likePat, maxResults)...)
			if err != nil {
				return err
			}
			appendNew(likeMatches)
		} else if ftsExpr := buildSafeFTSQuery(q, mode == SearchPrefix); ftsExpr != "" {
			ftsArgs := append([]any{ftsExpr}, projArgs...)
			ftsMatches, err := queryTasksTx(ctx, tx, `
				SELECT `+taskSelectCols+taskFromJoins+`
				JOIN tasks_fts ON tasks_fts.rowid = t.id
				WHERE tasks_fts MATCH ?`+projFilter+`
				ORDER BY bm25(tasks_fts, 10.0, 2.0, 1.0, 1.0, 1.0) ASC
				LIMIT ?
			`, append(ftsArgs, maxResults)...)
			if err != nil {
				// Don't silently fall back to partial results if the FTS index is broken.
				return fmt.Errorf("full-text search: %w", err)
			}
			appendNew(ftsMatches)
		}

		// 3. Keys, file refs and tags: prefilter with LIKE, then apply the mode's matching rule.
		metaArgs := append([]any{likePat, likePat, likePat}, projArgs...)
		candidates, err := queryTasksTx(ctx, tx, `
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
		`, metaArgs...)
		if err != nil {
			return err
		}
		if err := loadTagsForTasksTx(ctx, tx, candidates); err != nil {
			return err
		}
		var metaMatches []model.Task
		for _, t := range candidates {
			if seen[t.ID] {
				continue
			}
			if metaMatch(t, q, mode) {
				metaMatches = append(metaMatches, t)
			}
		}
		appendNew(metaMatches)

		if len(out) > maxResults {
			out = out[:maxResults]
		}

		if err := loadTagsForTasksTx(ctx, tx, out); err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, out); err != nil {
			return err
		}
		out = filter.keep(out)
		return nil
	})
	if out == nil {
		out = []model.Task{}
	}
	return out, err
}

// metaMatch applies the search mode to a task's key, file refs and tags.
func metaMatch(t model.Task, q, mode string) bool {
	lq := strings.ToLower(q)
	punct := strings.IndexFunc(lq, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) >= 0
	switch mode {
	case SearchSubstring:
		if strings.Contains(strings.ToLower(t.Key), lq) {
			return true
		}
		for _, f := range t.FileRefs {
			if strings.Contains(strings.ToLower(f), lq) {
				return true
			}
		}
		for _, tag := range t.Tags {
			if strings.Contains(strings.ToLower(tag), lq) {
				return true
			}
		}
		return false
	}
	prefix := mode == SearchPrefix
	eq := func(word string) bool {
		word = strings.ToLower(word)
		if prefix {
			return strings.HasPrefix(word, lq)
		}
		return word == lq
	}
	if prefix && strings.HasPrefix(strings.ToLower(t.Key), lq) {
		return true
	}
	for _, f := range t.FileRefs {
		lf := strings.ToLower(f)
		if punct && strings.Contains(lf, lq) {
			return true // path-like query: substring of the path
		}
		if i := strings.Index(lf, ":"); i > 0 {
			lf = lf[:i] // drop ":symbol" / ":line"
		}
		for _, seg := range strings.Split(lf, "/") {
			stem := seg
			if dot := strings.LastIndex(seg, "."); dot > 0 {
				stem = seg[:dot]
			}
			if eq(seg) || eq(stem) {
				return true
			}
		}
	}
	for _, tag := range t.Tags {
		lt := strings.ToLower(tag)
		if punct && strings.Contains(lt, lq) {
			return true
		}
		if eq(lt) {
			return true
		}
		for _, w := range strings.FieldsFunc(lt, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			if eq(w) {
				return true
			}
		}
	}
	return false
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func buildSafeFTSQuery(q string, prefix bool) string {
	fields := strings.Fields(q)
	if len(fields) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(fields))
	for _, f := range fields {
		clean := strings.ReplaceAll(f, `"`, `""`)
		if clean != "" {
			tok := `"` + clean + `"`
			if prefix {
				tok += "*"
			}
			quoted = append(quoted, tok)
		}
	}
	return strings.Join(quoted, " AND ")
}

// inheritedBlocks groups leaves blocked only by a dependency of an ancestor, one group per
// ancestor dependency, so an intended epic-level dependency is one lint line.
type inheritedBlocks struct {
	titleByKey map[string]string
	groups     map[string]*inheritedGroup
	order      []string
}

type inheritedGroup struct {
	via, viaTitle, dep string
	leaves             []string
}

func newInheritedBlocks(tasks []model.Task) *inheritedBlocks {
	c := &inheritedBlocks{titleByKey: make(map[string]string, len(tasks)), groups: map[string]*inheritedGroup{}}
	for _, t := range tasks {
		c.titleByKey[t.Key] = t.Title
	}
	return c
}

// add records t when every one of its blocking dependencies is inherited.
func (c *inheritedBlocks) add(t model.Task) {
	if !t.IsLeaf || len(t.BlockingDeps) == 0 {
		return
	}
	for _, b := range t.BlockingDeps {
		if !b.Inherited {
			return
		}
	}
	for _, b := range t.BlockingDeps {
		gk := b.ViaKey + "->" + b.Key
		g, ok := c.groups[gk]
		if !ok {
			g = &inheritedGroup{via: b.ViaKey, viaTitle: c.titleByKey[b.ViaKey], dep: b.Key}
			c.groups[gk] = g
			c.order = append(c.order, gk)
		}
		g.leaves = append(g.leaves, t.Key)
	}
}

// issues returns one INHERITED_BLOCK issue per group, in first-seen order.
func (c *inheritedBlocks) issues() []model.LintIssue {
	var issues []model.LintIssue
	for _, gk := range c.order {
		g := c.groups[gk]
		sample := g.leaves
		more := ""
		if len(sample) > 8 {
			more = fmt.Sprintf(" and %d more", len(sample)-8)
			sample = sample[:8]
		}
		issues = append(issues, model.LintIssue{
			Severity: "info",
			Code:     "INHERITED_BLOCK",
			TaskKey:  g.via,
			Title:    g.viaTitle,
			Message: fmt.Sprintf("%s depends on %s, so %d leaf task(s) under it are blocked only by where they sit: %s%s",
				g.via, g.dep, len(g.leaves), strings.Join(sample, ", "), more),
			Hint: fmt.Sprintf("Fine if intended. Otherwise move unrelated leaves out from under %s (ptm_update {task, parent}), or put the dependency on the specific subtasks that need %s. ptm_show {task, detail: \"full\"} shows the chain.", g.via, g.dep),
		})
	}
	return issues
}

// loadLintScopeTx loads the tasks Lint checks, with their effective states.
func loadLintScopeTx(ctx context.Context, tx *Tx, projectKey string, allProjects bool) ([]model.Task, error) {
	where := "WHERE" + ownedBy
	args := []any{tx.userID}
	if !allProjects {
		p, err := resolveProjectTx(ctx, tx, projectKey)
		if err != nil {
			return nil, err
		}
		where += " AND t.project_id = ?"
		args = append(args, p.ID)
	} else {
		where += " AND p.archived = 0"
	}
	tasks, err := queryTasksTx(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+where+` ORDER BY t.task_num ASC`, args...)
	if err != nil {
		return nil, err
	}
	if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
		return nil, err
	}
	return tasks, loadWaitChecksTx(ctx, tx, tasks)
}

// AbandonedClaimAfter is how long a started task may rest, with nobody known to work on it, before
// lint reports ABANDONED_CLAIM.
const AbandonedClaimAfter = 3 * 24 * time.Hour

// abandonedClaimsTx returns the last activity of those of tasks (with their effective states) that
// an agent started and forgot: in progress, so in no ready list, but held by no agent that is still
// on the team (PTM-902).
func abandonedClaimsTx(ctx context.Context, tx *Tx, tasks []model.Task, now time.Time) (map[int64]time.Time, error) {
	out := map[int64]time.Time{}
	for _, t := range tasks {
		if t.Status != model.StatusInProgress || !t.IsLeaf || t.OwnerRole != model.OwnerAgent || t.ClaimLive || t.ClaimedBy == userHolder {
			continue
		}
		var logged string // comments, among others, leave the task's updated_at alone
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(created_at), '') FROM activity_log WHERE project_id = ? AND task_id = ?`,
			t.ProjectID, t.ID).Scan(&logged); err != nil {
			return nil, err
		}
		var last time.Time
		for _, at := range []string{t.UpdatedAt, t.ClaimedLastActive, logged} {
			if ts, err := time.Parse(time.RFC3339Nano, at); err == nil && ts.After(last) {
				last = ts
			}
		}
		if now.Sub(last) > AbandonedClaimAfter {
			out[t.ID] = last
		}
	}
	return out, nil
}

// lintTask returns the issues of one open task.
func lintTask(t model.Task, now time.Time) []model.LintIssue {
	var issues []model.LintIssue
	// 0b. Externally blocked with no review date: easy to forget.
	if t.Status == model.StatusBlocked && t.ReviewAfter == "" {
		issues = append(issues, model.LintIssue{
			Severity: "info",
			Code:     "BLOCKED_NO_REVIEW_DATE",
			TaskKey:  t.Key,
			Title:    t.Title,
			Message:  fmt.Sprintf("Blocked (%s) with no review date, so nothing will bring it back up", t.BlockedReason),
			Hint:     fmt.Sprintf("Set one (ptm_update {task: %q, review_after: \"YYYY-MM-DD\"}), or replace the block with a dependency on the work it waits for.", t.Key),
		})
	}
	if t.Status == model.StatusBlocked && t.ReviewAfter != "" && t.ReviewAfter <= Today() {
		issues = append(issues, model.LintIssue{
			Severity: "warning",
			Code:     "BLOCK_DUE_FOR_REVIEW",
			TaskKey:  t.Key,
			Title:    t.Title,
			Message:  fmt.Sprintf("Review date %s has passed (blocked: %s)", t.ReviewAfter, t.BlockedReason),
			Hint:     fmt.Sprintf("Unblock it (ptm_update {task: %q, action: \"unblock\"}), push the date (ptm_update {task: %q, review_after: \"YYYY-MM-DD\"}), or cancel it.", t.Key, t.Key),
		})
	}
	// 0c. An external wait nobody can check: it would stay blocked in silence.
	if w := t.WaitCheck; w != nil && w.Failures >= waitFailuresToReport {
		issues = append(issues, model.LintIssue{
			Severity: "warning",
			Code:     "WAIT_UNCHECKED",
			TaskKey:  t.Key,
			Title:    t.Title,
			Message:  fmt.Sprintf("Its wait for %s %s could not be checked %d times in a row since %s: %s", t.WaitKind, t.WaitTarget, w.Failures, w.FailingSince, w.LastError),
			Hint:     "Check that gh is installed and logged in on a computer with ptm-link and that the target exists. To wait for something else, block it again with another wait_target.",
		})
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
				Hint:     fmt.Sprintf("Remove the dependency (ptm_update {task: %q, remove_deps: [%q]}) or reopen %s.", t.Key, b.Key, b.Key),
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
			Hint:     fmt.Sprintf("Review and refresh spec (ptm_update {task: %q, clear_stale: true}).", t.Key),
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
			Hint:     fmt.Sprintf("Consider breaking into smaller subtasks with ptm_add {split: %q, tasks}.", t.Key),
		})
	}

	// 3b. Small-model-eligible leaf missing worker scaffolding.
	if gaps := model.ReadinessGaps(t); len(gaps) > 0 {
		issues = append(issues, model.LintIssue{
			Severity: "info",
			Code:     "NOT_WORKER_READY",
			TaskKey:  t.Key,
			Title:    t.Title,
			Message:  fmt.Sprintf("%s leaf is not ready for a small worker model: missing %s", t.Difficulty, strings.Join(gaps, ", ")),
			Hint:     fmt.Sprintf("Add %s to %s (ptm_update), or raise its difficulty if it needs a stronger model.", model.ReadinessHint(gaps), t.Key),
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
			Hint:     fmt.Sprintf("Add options or context with ptm_update {task: %q, description} so the user can decide quickly.", t.Key),
		})
	}

	// 5. Ready agent work nobody has touched in a long time: the plan may have drifted.
	if t.EffectiveState == model.EffectiveReady && t.OwnerRole == model.OwnerAgent && t.IsLeaf {
		if ts, err := time.Parse(time.RFC3339Nano, t.UpdatedAt); err == nil && now.Sub(ts) > StaleReadyAfter {
			issues = append(issues, model.LintIssue{
				Severity: "info",
				Code:     "STALE_READY",
				TaskKey:  t.Key,
				Title:    t.Title,
				Message:  fmt.Sprintf("Ready task untouched for %d days; its plan may no longer match the code", int(now.Sub(ts).Hours()/24)),
				Hint:     "Check it against the code, then update it, flag it needs_update, or cancel it.",
			})
		}
	}

	// 6. Long-standing stale task (>7 days).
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
	return issues
}

// Lint audits a project (or all projects) for structural or atomicity issues.
func (s *Store) Lint(ctx context.Context, projectKey string, allProjects bool) ([]model.LintIssue, error) {
	issues := []model.LintIssue{}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		tasks, err := loadLintScopeTx(ctx, tx, projectKey, allProjects)
		if err != nil {
			return err
		}

		scope := make([]int64, 0, len(tasks))
		for _, t := range tasks {
			scope = append(scope, t.ID)
		}
		if cycle, err := findAnyCycleTx(ctx, tx, scope); err != nil {
			return err
		} else if cycle != nil {
			issues = append(issues, model.LintIssue{
				Severity: "warning",
				Code:     "DEPENDENCY_CYCLE",
				TaskKey:  cycle[0],
				Message:  "Tasks wait on each other in a cycle: " + strings.Join(cycle, " -> "),
				Hint:     "Remove one dependency in the cycle with ptm_update {task, remove_deps}.",
			})
		}

		now := time.Now().UTC()
		abandoned, err := abandonedClaimsTx(ctx, tx, tasks, now)
		if err != nil {
			return err
		}
		inherited := newInheritedBlocks(tasks)
		for _, t := range tasks {
			if t.Status.IsTerminal() {
				continue
			}
			inherited.add(t)
			issues = append(issues, lintTask(t, now)...)
			if last, ok := abandoned[t.ID]; ok {
				issues = append(issues, model.LintIssue{
					Severity: "warning",
					Code:     "ABANDONED_CLAIM",
					TaskKey:  t.Key,
					Title:    t.Title,
					Message:  fmt.Sprintf("In progress, held by %s, who is not on the team, with no activity for %d days", t.ClaimedBy, int(now.Sub(last).Hours()/24)),
					Hint:     fmt.Sprintf("If nobody works on it, give it back with ptm_update {task: %q, action: \"release\"}; if it is finished, complete it.", t.Key),
				})
			}
		}
		issues = append(issues, inherited.issues()...)
		return nil
	})
	return issues, err
}
