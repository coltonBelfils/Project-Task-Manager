package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"ptm/internal/model"
	"ptm/internal/projpath"
)

// ImportOptions configures ImportProject behavior.
type ImportOptions struct {
	Force    bool
	RootPath *string
	// DryRun runs the whole import (validation included) and then rolls it back, reporting
	// what would be created and replaced. A dry run without Force reports a conflict through
	// ImportResult.RequiresForce instead of failing.
	DryRun bool
	// Who imports, for the record of a replaced project; no role is an agent.
	ActorRole model.OwnerRole
	ActorName string
}

// errImportDryRun rolls back a dry-run import transaction.
var errImportDryRun = errors.New("import dry run")

// ExportProject snapshots one owned project (all tasks including rolled-up ones, dependencies,
// references, comments, and notes) into a deterministic, key-based structure.
func (s *Store) ExportProject(ctx context.Context, projectKey string) (model.ProjectExport, error) {
	var exp model.ProjectExport
	err := s.withReadTx(ctx, func(tx *Tx) error {
		proj, err := resolveProjectTx(ctx, tx, projectKey)
		if err != nil {
			return err
		}
		exp.Project = model.ExportProjectMeta{
			Key:         proj.Key,
			Slug:        proj.Slug,
			Name:        proj.Name,
			Description: proj.Description,
			RootPath:    proj.RootPath,
			NextTaskNum: proj.NextTaskNum,
			Archived:    proj.Archived,
			CreatedAt:   proj.CreatedAt,
			UpdatedAt:   proj.UpdatedAt,
		}

		for _, add := range []func(context.Context, *Tx, int64, *model.ProjectExport) error{
			exportTasksTx, exportDependenciesTx, exportReferencesTx, exportStaleRulesTx, exportCommentsTx, exportNotesTx,
		} {
			if err := add(ctx, tx, proj.ID, &exp); err != nil {
				return err
			}
		}
		return nil
	})
	return exp, err
}

// exportTasksTx adds the project's tasks, written in task order with sorted tags to exp.
func exportTasksTx(ctx context.Context, tx *Tx, projectID int64, exp *model.ProjectExport) error {
	tasks, err := queryTasksTx(ctx, tx, `
		SELECT `+taskSelectCols+taskFromJoins+`
		WHERE t.project_id = ?
		ORDER BY t.task_num ASC
	`, projectID)
	if err != nil {
		return err
	}
	if err := loadTagsForTasksTx(ctx, tx, tasks); err != nil {
		return err
	}

	exp.Tasks = make([]model.ExportTask, 0, len(tasks))
	for _, t := range tasks {
		tags := append([]string(nil), t.Tags...)
		sort.Strings(tags)
		fileRefs := append([]string(nil), t.FileRefs...)
		verifyCmds := append([]string(nil), t.VerifyCmds...)
		exp.Tasks = append(exp.Tasks, model.ExportTask{
			Key:                  t.Key,
			TaskNum:              t.TaskNum,
			ParentKey:            t.ParentKey,
			Title:                t.Title,
			Description:          t.Description,
			AcceptanceCriteria:   t.AcceptanceCriteria,
			Kind:                 t.Kind,
			Status:               t.Status,
			OwnerRole:            t.OwnerRole,
			Priority:             t.Priority,
			Difficulty:           t.Difficulty,
			FileRefs:             fileRefs,
			VerifyCmds:           verifyCmds,
			FileScopePolicy:      t.FileScopePolicy,
			Resolution:           t.Resolution,
			BlockedReason:        t.BlockedReason,
			ReviewAfter:          t.ReviewAfter,
			WaitKind:             t.WaitKind,
			WaitTarget:           t.WaitTarget,
			WaitThen:             t.WaitThen,
			NeedsUpdate:          t.NeedsUpdate,
			NeedsUpdateSource:    t.NeedsUpdateSource,
			NeedsUpdateOriginKey: t.NeedsUpdateOriginKey,
			NeedsUpdateReason:    t.NeedsUpdateReason,
			NeedsUpdateAt:        t.NeedsUpdateAt,
			RolledUpIntoKey:      t.RolledUpIntoKey,
			SortOrder:            t.SortOrder,
			Version:              t.Version,
			CreatedAt:            t.CreatedAt,
			UpdatedAt:            t.UpdatedAt,
			CompletedAt:          t.CompletedAt,
			Tags:                 tags,
		})
	}
	return nil
}

// exportDependenciesTx adds the project's dependencies to exp.
func exportDependenciesTx(ctx context.Context, tx *Tx, projectID int64, exp *model.ProjectExport) error {
	depRows, err := tx.QueryContext(ctx, `
		SELECT t.key, d.key, td.created_at
		FROM task_dependencies td
		JOIN tasks t ON t.id = td.task_id
		JOIN tasks d ON d.id = td.depends_on_id
		WHERE t.project_id = ?
		ORDER BY t.task_num ASC, d.key ASC
	`, projectID)
	if err != nil {
		return err
	}
	exp.Dependencies = []model.ExportDependency{}
	for depRows.Next() {
		var ed model.ExportDependency
		if err := depRows.Scan(&ed.Task, &ed.DependsOn, &ed.CreatedAt); err != nil {
			depRows.Close()
			return err
		}
		exp.Dependencies = append(exp.Dependencies, ed)
	}
	if err := depRows.Err(); err != nil {
		depRows.Close()
		return err
	}
	depRows.Close()
	return nil
}

// exportReferencesTx adds the project's references to exp.
func exportReferencesTx(ctx context.Context, tx *Tx, projectID int64, exp *model.ProjectExport) error {
	refRows, err := tx.QueryContext(ctx, `
		SELECT f.key, t.key, r.relation_type, r.note, r.created_at
		FROM task_references r
		JOIN tasks f ON f.id = r.from_task_id
		JOIN tasks t ON t.id = r.to_task_id
		WHERE f.project_id = ?
		ORDER BY f.task_num ASC, t.key ASC, r.relation_type ASC
	`, projectID)
	if err != nil {
		return err
	}
	exp.References = []model.ExportReference{}
	for refRows.Next() {
		var er model.ExportReference
		var rt string
		if err := refRows.Scan(&er.From, &er.To, &rt, &er.Note, &er.CreatedAt); err != nil {
			refRows.Close()
			return err
		}
		er.RelationType = model.RelationType(rt)
		exp.References = append(exp.References, er)
	}
	if err := refRows.Err(); err != nil {
		refRows.Close()
		return err
	}
	refRows.Close()
	return nil
}

// exportStaleRulesTx adds the project's completion-triggered staleness rules to exp.
func exportStaleRulesTx(ctx context.Context, tx *Tx, projectID int64, exp *model.ProjectExport) error {
	rules, err := queryRulesTx(ctx, tx, `WHERE t.project_id = ?`, projectID)
	if err != nil {
		return err
	}
	for _, r := range rules {
		exp.StaleRules = append(exp.StaleRules, model.ExportStaleRule{
			When: r.WhenKey, Target: r.TargetKey, Reason: r.Reason,
			IncludeDone: r.IncludeDone, CascadeDependents: r.CascadeDependents, CreatedAt: r.CreatedAt,
		})
	}
	return nil
}

// exportCommentsTx adds the project's comments to exp.
func exportCommentsTx(ctx context.Context, tx *Tx, projectID int64, exp *model.ProjectExport) error {
	comRows, err := tx.QueryContext(ctx, `
		SELECT t.key, c.author_role, c.author_name, c.body, c.created_at
		FROM task_comments c
		JOIN tasks t ON t.id = c.task_id
		WHERE t.project_id = ?
		ORDER BY t.task_num ASC, c.created_at ASC, c.id ASC
	`, projectID)
	if err != nil {
		return err
	}
	exp.Comments = []model.ExportComment{}
	for comRows.Next() {
		var ec model.ExportComment
		var role string
		if err := comRows.Scan(&ec.Task, &role, &ec.AuthorName, &ec.Body, &ec.CreatedAt); err != nil {
			comRows.Close()
			return err
		}
		ec.AuthorRole = model.OwnerRole(role)
		exp.Comments = append(exp.Comments, ec)
	}
	if err := comRows.Err(); err != nil {
		comRows.Close()
		return err
	}
	comRows.Close()
	return nil
}

// exportNotesTx adds the project's notes, archived ones included, in creation order to exp.
func exportNotesTx(ctx context.Context, tx *Tx, projectID int64, exp *model.ProjectExport) error {
	notes, err := listNotesTx(ctx, tx, projectID, NoteFilter{IncludeArchived: true})
	if err != nil {
		return err
	}
	sort.Slice(notes, func(i, j int) bool {
		if notes[i].CreatedAt != notes[j].CreatedAt {
			return notes[i].CreatedAt < notes[j].CreatedAt
		}
		if notes[i].Title != notes[j].Title {
			return notes[i].Title < notes[j].Title
		}
		return notes[i].ID < notes[j].ID
	})
	exp.Notes = make([]model.ExportNote, 0, len(notes))
	for _, n := range notes {
		tags := append([]string(nil), n.Tags...)
		sort.Strings(tags)
		fileRefs := append([]string(nil), n.FileRefs...)
		exp.Notes = append(exp.Notes, model.ExportNote{
			Title:      n.Title,
			Summary:    n.Summary,
			Body:       n.Body,
			Tags:       tags,
			FileRefs:   fileRefs,
			Pinned:     n.Pinned,
			Archived:   n.Archived,
			AuthorRole: n.AuthorRole,
			CreatedAt:  n.CreatedAt,
			UpdatedAt:  n.UpdatedAt,
		})
	}
	return nil
}

// ImportProject recreates an exported project for the Store's principal, keeping task keys
// and refusing to overwrite an existing project unless opts.Force is true. The result counts
// the rows written and what any replaced project held, and lists the links that were left out.
func (s *Store) ImportProject(ctx context.Context, exp model.ProjectExport, opts ImportOptions) (model.ImportResult, error) {
	res := model.ImportResult{DryRun: opts.DryRun}
	target, err := importTargetFor(exp, opts)
	if err != nil {
		return model.ImportResult{}, err
	}
	err = s.withTx(ctx, func(tx *Tx) error {
		if err := replaceExistingProjectTx(ctx, tx, target, opts, &res); err != nil {
			return err
		}
		im := &projectImporter{exp: exp, keyToID: make(map[string]int64, len(exp.Tasks))}
		if err := im.insertProject(ctx, tx, target); err != nil {
			return err
		}
		for _, step := range []func(context.Context, *Tx) error{
			im.insertTasks, im.wireTaskLinks, im.backfillClaims, im.insertDependencies, im.checkCycles,
			im.insertReferences, im.insertStaleRules, im.insertComments, im.insertNotes,
		} {
			if err := step(ctx, tx); err != nil {
				return err
			}
		}
		if err := logActivityTx(ctx, tx, im.projID, nil, string(model.OwnerAgent), "", "project_imported", map[string]any{
			"key":   target.key,
			"tasks": len(exp.Tasks),
		}); err != nil {
			return err
		}
		p, err := resolveProjectTx(ctx, tx, target.key)
		if err != nil {
			return err
		}
		res.Project, res.Imported, res.Skipped = p, im.counts, im.skipped
		if opts.DryRun {
			return errImportDryRun
		}
		return nil
	})
	if errors.Is(err, errImportDryRun) {
		err = nil
	}
	if err != nil {
		return model.ImportResult{}, err
	}
	return res, nil
}

// importTarget is the key, name, slug and root path an imported project gets.
type importTarget struct {
	key, name, slug, rootPath string
}

// importTargetFor validates the exported project's key and name and settles its slug and
// root path (opts.RootPath overrides the exported one).
func importTargetFor(exp model.ProjectExport, opts ImportOptions) (importTarget, error) {
	key, err := model.NormalizeProjectKey(exp.Project.Key)
	if err != nil {
		return importTarget{}, err
	}
	name := strings.TrimSpace(exp.Project.Name)
	if name == "" {
		return importTarget{}, model.NewAppError(model.ErrCodeValidation, "export project name is required", "")
	}
	slug := strings.TrimSpace(exp.Project.Slug)
	if slug == "" {
		slug = model.Slugify(name)
		if slug == "" {
			slug = strings.ToLower(key)
		}
	}

	rootPath := strings.TrimSpace(exp.Project.RootPath)
	if opts.RootPath != nil {
		rootPath = strings.TrimSpace(*opts.RootPath)
	}
	if rootPath != "" {
		if canon, err := projpath.CanonicalPath(rootPath); err == nil {
			rootPath = canon
		}
	}
	return importTarget{key: key, name: name, slug: slug, rootPath: rootPath}, nil
}

// replaceExistingProjectTx finds the principal's projects with the target's key or slug and
// records what they hold. Without opts.Force it refuses (a dry run reports RequiresForce
// instead); with it, it deletes them.
func replaceExistingProjectTx(ctx context.Context, tx *Tx, target importTarget, opts ImportOptions, res *model.ImportResult) error {
	key, slug := target.key, target.slug
	// Check for existing project owned by this user with matching key or slug.
	rows, err := tx.QueryContext(ctx, `
		SELECT id, key FROM projects
		WHERE owner_id = ? AND (UPPER(key) = UPPER(?) OR LOWER(slug) = LOWER(?))
	`, tx.userID, key, slug)
	if err != nil {
		return err
	}
	var existingIDs []int64
	var existingKeys []string
	for rows.Next() {
		var id int64
		var ek string
		if err := rows.Scan(&id, &ek); err != nil {
			_ = rows.Close()
			return err
		}
		existingIDs = append(existingIDs, id)
		existingKeys = append(existingKeys, ek)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	if len(existingIDs) > 0 {
		for _, id := range existingIDs {
			rp, err := countProjectContentsTx(ctx, tx, id)
			if err != nil {
				return err
			}
			res.Replaced = append(res.Replaced, rp)
		}
		if !opts.Force && opts.DryRun {
			res.RequiresForce = true
		} else if !opts.Force {
			return model.NewAppError(
				model.ErrCodeConflict,
				fmt.Sprintf("project %s already exists (%s)", strings.Join(existingKeys, ", "), describeReplaced(res.Replaced)),
				"Pass --force to delete and replace it, or --dry-run to preview the import first.",
			)
		}
		for i, id := range existingIDs {
			if !opts.DryRun {
				if err := guardProjectWorkTx(ctx, tx, model.Project{ID: id, Key: existingKeys[i]}, opts.ActorRole, true, "replaced"); err != nil {
					return err
				}
				if err := recordReplacementTx(ctx, tx, id, res.Replaced[i], opts); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// projectImporter writes one exported project's contents into a new project.
type projectImporter struct {
	exp       model.ProjectExport
	projID    int64
	keyToID   map[string]int64 // upper-cased task key -> new task id
	now       string
	createdAt string
	counts    model.ImportCounts
	skipped   []model.ImportSkip
}

func (im *projectImporter) skip(kind, from, to, reason string) {
	im.skipped = append(im.skipped, model.ImportSkip{Kind: kind, From: from, To: to, Reason: reason})
}

// Reasons an import gives for leaving a row out.
const (
	skipNotInExport = "%s is not in the export"
	skipNoSuchTask  = "%s is not in the export, and you have no such task"
	skipTwice       = "listed twice"
	skipToItself    = "a task cannot reference itself"
)

// insertLink runs an INSERT OR IGNORE of one link and counts it in n, or notes that the export
// lists it twice.
func (im *projectImporter) insertLink(ctx context.Context, tx *Tx, n *int, kind, from, to, query string, args ...any) error {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if rows, err := res.RowsAffected(); err != nil {
		return err
	} else if rows == 0 {
		im.skip(kind, from, to, skipTwice)
		return nil
	}
	*n++
	return nil
}

// resolveTaskID maps a task key to its new id, or else to an existing task elsewhere.
func (im *projectImporter) resolveTaskID(ctx context.Context, tx *Tx, key string) (int64, bool, error) {
	if id, ok := im.keyToID[strings.ToUpper(key)]; ok {
		return id, true, nil
	}
	t, err := resolveTaskTx(ctx, tx, "", key)
	var app *model.AppError
	if errors.As(err, &app) {
		return 0, false, nil
	}
	return t.ID, err == nil, err
}

// insertProject creates the project row, numbering new tasks after the highest imported one.
func (im *projectImporter) insertProject(ctx context.Context, tx *Tx, target importTarget) error {
	exp, key, slug, name, rootPath := im.exp, target.key, target.slug, target.name, target.rootPath
	maxTaskNum := int64(0)
	for _, t := range exp.Tasks {
		if t.TaskNum > maxTaskNum {
			maxTaskNum = t.TaskNum
		}
	}
	nextTaskNum := exp.Project.NextTaskNum
	if nextTaskNum <= maxTaskNum {
		nextTaskNum = maxTaskNum + 1
	}
	if nextTaskNum < 1 {
		nextTaskNum = 1
	}

	now := nowUTC()
	createdAt := nonEmptyOr(exp.Project.CreatedAt, now)
	updatedAt := nonEmptyOr(exp.Project.UpdatedAt, now)
	archived := 0
	if exp.Project.Archived {
		archived = 1
	}

	var rootArg any
	if rootPath != "" {
		rootArg = rootPath
	}
	insRes, err := tx.ExecContext(ctx, `
		INSERT INTO projects(owner_id, key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, tx.userID, key, slug, name, exp.Project.Description, rootArg, nextTaskNum, archived, createdAt, updatedAt)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("cannot import %s: project root_path %q is already used by another project", key, rootPath), "Pass --path \"\" or a different directory.")
		}
		return err
	}
	im.projID, _ = insRes.LastInsertId()
	im.now, im.createdAt = now, createdAt
	return nil
}

// insertTasks inserts every task, without its links to other tasks.
func (im *projectImporter) insertTasks(ctx context.Context, tx *Tx) error {
	for _, t := range im.exp.Tasks {
		kind := t.Kind
		if kind == "" {
			kind = model.KindTask
		}
		if !kind.Valid() {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("task %s: invalid kind %q", t.Key, t.Kind), "")
		}
		status := t.Status
		if status == "" {
			status = model.StatusTodo
		}
		if !status.Valid() {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("task %s: invalid status %q", t.Key, t.Status), "")
		}
		owner := t.OwnerRole
		if owner == "" {
			owner = model.OwnerAgent
		}
		if !owner.Valid() {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("task %s: invalid owner_role %q", t.Key, t.OwnerRole), "")
		}
		if !t.Priority.Valid() {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("task %s: invalid priority %d", t.Key, t.Priority), "")
		}
		diff, err := model.NormalizeDifficulty(string(t.Difficulty))
		if err != nil {
			return err
		}
		scopePolicy, err := model.NormalizeFileScopePolicy(string(t.FileScopePolicy))
		if err != nil {
			return err
		}
		wk, wt, err := normalizeWait(t.WaitKind, t.WaitTarget)
		if err != nil {
			return err
		}
		if t.WaitThen != "" && (t.WaitThen != model.WaitThenDone || wk == "") {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("task %s: invalid wait_then %q", t.Key, t.WaitThen), "wait_then done needs a wait_kind.")
		}
		needsUpdate := 0
		if t.NeedsUpdate {
			needsUpdate = 1
		}
		ver := t.Version
		if ver < 1 {
			ver = 1
		}
		tCreated := nonEmptyOr(t.CreatedAt, im.createdAt)
		tUpdated := nonEmptyOr(t.UpdatedAt, tCreated)

		insRes, err := tx.ExecContext(ctx, `
			INSERT INTO tasks(
				project_id, task_num, key, parent_id, title, description, acceptance_criteria,
				kind, status, owner_role, priority, difficulty, file_refs, verify_cmds, file_scope_policy, resolution, blocked_reason,
				review_after, wait_kind, wait_target, wait_then,
				needs_update, needs_update_source, needs_update_origin_id, needs_update_reason, needs_update_at,
				sort_order, version, created_at, updated_at, completed_at
			) VALUES (?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, ?)
		`, im.projID, t.TaskNum, t.Key, t.Title, t.Description, t.AcceptanceCriteria,
			string(kind), string(status), string(owner), int(t.Priority), string(diff),
			marshalFileRefs(t.FileRefs), marshalVerifyCmds(t.VerifyCmds), string(scopePolicy), t.Resolution, t.BlockedReason,
			t.ReviewAfter, string(wk), wt, t.WaitThen,
			needsUpdate, nullStr(string(t.NeedsUpdateSource)), t.NeedsUpdateReason, nullStr(t.NeedsUpdateAt),
			t.SortOrder, ver, tCreated, tUpdated, nullStr(t.CompletedAt))
		if err != nil {
			return fmt.Errorf("import task %s: %w", t.Key, err)
		}
		tid, _ := insRes.LastInsertId()
		im.keyToID[strings.ToUpper(t.Key)] = tid
		im.counts.Tasks++

		if len(t.Tags) > 0 {
			if err := setTaskTagsTx(ctx, tx, im.projID, tid, t.Tags); err != nil {
				return err
			}
		}
	}
	return nil
}

// wireTaskLinks sets parent_id, needs_update_origin_id and rolled_up_into_id once every task exists.
func (im *projectImporter) wireTaskLinks(ctx context.Context, tx *Tx) error {
	for _, t := range im.exp.Tasks {
		tid := im.keyToID[strings.ToUpper(t.Key)]
		var parentID, originID, rollupID any
		if t.ParentKey != "" {
			pid, ok := im.keyToID[strings.ToUpper(t.ParentKey)]
			if !ok {
				return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("task %s references missing parent %s", t.Key, t.ParentKey), "")
			}
			parentID = pid
		}
		if t.NeedsUpdateOriginKey != "" {
			if oid, ok := im.keyToID[strings.ToUpper(t.NeedsUpdateOriginKey)]; ok {
				originID = oid
			} else {
				im.skip("needs_update_origin", t.Key, t.NeedsUpdateOriginKey, fmt.Sprintf(skipNotInExport, t.NeedsUpdateOriginKey))
			}
		}
		if t.RolledUpIntoKey != "" {
			if rid, ok := im.keyToID[strings.ToUpper(t.RolledUpIntoKey)]; ok {
				rollupID = rid
			} else {
				im.skip("rolled_up_into", t.Key, t.RolledUpIntoKey, fmt.Sprintf(skipNotInExport, t.RolledUpIntoKey))
			}
		}
		if parentID != nil || originID != nil || rollupID != nil {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET parent_id = ?, needs_update_origin_id = ?, rolled_up_into_id = ? WHERE id = ?
			`, parentID, originID, rollupID, tid); err != nil {
				return err
			}
		}
	}
	return nil
}

// backfillClaims gives imported in_progress leaf tasks an unnamed claim.
func (im *projectImporter) backfillClaims(ctx context.Context, tx *Tx) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO task_claims(task_id, agent_id, holder, claimed_at)
		SELECT t.id, NULL, 'unnamed', t.updated_at
		FROM tasks t
		WHERE t.project_id = ? AND t.status = 'in_progress'
		  AND NOT EXISTS (SELECT 1 FROM tasks c WHERE c.parent_id = t.id AND c.status != 'cancelled')
	`, im.projID); err != nil {
		return err
	}
	return nil
}

// insertDependencies adds dependencies; one on a task outside the export must already exist.
func (im *projectImporter) insertDependencies(ctx context.Context, tx *Tx) error {
	for _, d := range im.exp.Dependencies {
		tid, ok := im.keyToID[strings.ToUpper(d.Task)]
		if !ok {
			im.skip("dependency", d.Task, d.DependsOn, fmt.Sprintf(skipNotInExport, d.Task))
			continue
		}
		did, ok, err := im.resolveTaskID(ctx, tx, d.DependsOn)
		if err != nil {
			return err
		}
		if !ok {
			im.skip("dependency", d.Task, d.DependsOn, fmt.Sprintf(skipNoSuchTask, d.DependsOn))
			continue
		}
		if tid == did {
			return cycleError([]string{d.Task, d.DependsOn})
		}
		if err := im.insertLink(ctx, tx, &im.counts.Dependencies, "dependency", d.Task, d.DependsOn, `
			INSERT OR IGNORE INTO task_dependencies(task_id, depends_on_id, created_at) VALUES (?, ?, ?)
		`, tid, did, nonEmptyOr(d.CreatedAt, im.now)); err != nil {
			return err
		}
	}
	return nil
}

// checkCycles refuses an export whose tasks wait for each other in a circle.
func (im *projectImporter) checkCycles(ctx context.Context, tx *Tx) error {
	if im.counts.Dependencies == 0 {
		return nil
	}
	cycle, err := findAnyCycleTx(ctx, tx, slices.Collect(maps.Values(im.keyToID)))
	if err != nil || cycle == nil {
		return err
	}
	return cycleError(cycle)
}

// insertReferences adds references; one to a task outside the export must already exist.
func (im *projectImporter) insertReferences(ctx context.Context, tx *Tx) error {
	for _, r := range im.exp.References {
		fid, ok := im.keyToID[strings.ToUpper(r.From)]
		if !ok {
			im.skip("reference", r.From, r.To, fmt.Sprintf(skipNotInExport, r.From))
			continue
		}
		tid, ok, err := im.resolveTaskID(ctx, tx, r.To)
		if err != nil {
			return err
		}
		if !ok {
			im.skip("reference", r.From, r.To, fmt.Sprintf(skipNoSuchTask, r.To))
			continue
		}
		if fid == tid {
			im.skip("reference", r.From, r.To, skipToItself)
			continue
		}
		rt := r.RelationType
		if rt == "" {
			rt = model.RelRelated
		}
		if !rt.Valid() {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid relation_type %q on %s -> %s", r.RelationType, r.From, r.To), "")
		}
		if err := im.insertLink(ctx, tx, &im.counts.References, "reference", r.From, r.To, `
			INSERT OR IGNORE INTO task_references(from_task_id, to_task_id, relation_type, note, created_at) VALUES (?, ?, ?, ?, ?)
		`, fid, tid, string(rt), r.Note, nonEmptyOr(r.CreatedAt, im.now)); err != nil {
			return err
		}
	}
	return nil
}

// insertStaleRules adds completion-triggered staleness rules.
func (im *projectImporter) insertStaleRules(ctx context.Context, tx *Tx) error {
	for _, r := range im.exp.StaleRules {
		target, ok := im.keyToID[strings.ToUpper(r.Target)]
		if !ok {
			im.skip("stale_rule", r.Target, r.When, fmt.Sprintf(skipNotInExport, r.Target))
			continue
		}
		when, ok, err := im.resolveTaskID(ctx, tx, r.When)
		if err != nil {
			return err
		}
		if !ok {
			im.skip("stale_rule", r.Target, r.When, fmt.Sprintf(skipNoSuchTask, r.When))
			continue
		}
		if when == target {
			im.skip("stale_rule", r.Target, r.When, skipToItself)
			continue
		}
		if err := im.insertLink(ctx, tx, &im.counts.StaleRules, "stale_rule", r.Target, r.When, `
			INSERT OR IGNORE INTO task_invalidation_rules(when_task_id, target_task_id, reason, include_done, cascade_dependents, created_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, when, target, r.Reason, r.IncludeDone, r.CascadeDependents, nonEmptyOr(r.CreatedAt, im.now)); err != nil {
			return err
		}
	}
	return nil
}

// insertComments adds comments, as the importing user.
func (im *projectImporter) insertComments(ctx context.Context, tx *Tx) error {
	for _, c := range im.exp.Comments {
		tid, ok := im.keyToID[strings.ToUpper(c.Task)]
		if !ok {
			im.skip("comment", c.Task, "", fmt.Sprintf(skipNotInExport, c.Task))
			continue
		}
		role := c.AuthorRole
		if !role.Valid() {
			role = model.OwnerAgent
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_comments(task_id, author_user_id, author_role, author_name, body, created_at) VALUES (?, ?, ?, ?, ?, ?)
		`, tid, tx.userID, string(role), c.AuthorName, c.Body, nonEmptyOr(c.CreatedAt, im.now)); err != nil {
			return err
		}
		im.counts.Comments++
	}
	return nil
}

// insertNotes adds notes.
func (im *projectImporter) insertNotes(ctx context.Context, tx *Tx) error {
	for _, n := range im.exp.Notes {
		pinned, arch := 0, 0
		if n.Pinned {
			pinned = 1
		}
		if n.Archived {
			arch = 1
		}
		authorRole := strings.TrimSpace(n.AuthorRole)
		if authorRole == "" {
			authorRole = string(model.OwnerAgent)
		}
		nCreated := nonEmptyOr(n.CreatedAt, im.now)
		nUpdated := nonEmptyOr(n.UpdatedAt, nCreated)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO notes(project_id, title, summary, body, tags, file_refs, pinned, archived, user_id, author_role, author_name, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)
		`, im.projID, n.Title, strings.TrimSpace(n.Summary), n.Body, normalizeNoteTags(n.Tags), marshalFileRefs(n.FileRefs), pinned, arch, tx.userID, authorRole, nCreated, nUpdated); err != nil {
			return err
		}
		im.counts.Notes++
	}
	return nil
}

// describeReplaced summarizes replaced projects for messages, e.g. "665 tasks, 12 notes, 3 comments".
func describeReplaced(rps []model.ReplacedProject) string {
	var c model.ImportCounts
	for _, rp := range rps {
		c.Tasks += rp.Counts.Tasks
		c.Notes += rp.Counts.Notes
		c.Comments += rp.Counts.Comments
	}
	return fmt.Sprintf("%d tasks, %d notes, %d comments", c.Tasks, c.Notes, c.Comments)
}

// countProjectContentsTx counts what deleting a project would remove.
func countProjectContentsTx(ctx context.Context, tx *Tx, projectID int64) (model.ReplacedProject, error) {
	var rp model.ReplacedProject
	if err := tx.QueryRowContext(ctx, `SELECT key, slug, name FROM projects WHERE id = ?`, projectID).Scan(&rp.Key, &rp.Slug, &rp.Name); err != nil {
		return rp, err
	}
	queries := []struct {
		dst *int
		sql string
	}{
		{&rp.Counts.Tasks, `SELECT COUNT(*) FROM tasks WHERE project_id = ?`},
		{&rp.Counts.Dependencies, `SELECT COUNT(*) FROM task_dependencies d JOIN tasks t ON t.id = d.task_id WHERE t.project_id = ?`},
		{&rp.Counts.References, `SELECT COUNT(*) FROM task_references r JOIN tasks t ON t.id = r.from_task_id WHERE t.project_id = ?`},
		{&rp.Counts.Comments, `SELECT COUNT(*) FROM task_comments c JOIN tasks t ON t.id = c.task_id WHERE t.project_id = ?`},
		{&rp.Counts.Notes, `SELECT COUNT(*) FROM notes WHERE project_id = ?`},
		{&rp.Counts.StaleRules, `SELECT COUNT(*) FROM task_invalidation_rules r JOIN tasks t ON t.id = r.target_task_id WHERE t.project_id = ?`},
		{&rp.Counts.Activity, `SELECT COUNT(*) FROM activity_log WHERE project_id = ?`},
	}
	for _, q := range queries {
		if err := tx.QueryRowContext(ctx, q.sql, projectID).Scan(q.dst); err != nil {
			return rp, err
		}
	}
	return rp, nil
}

func nonEmptyOr(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}

func nullStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

// WriteExportDir writes a deterministic, diff-friendly JSONL export to dir:
// project.json plus tasks.jsonl, dependencies.jsonl, references.jsonl, comments.jsonl, notes.jsonl, and stale_rules.jsonl.
func WriteExportDir(dir string, exp model.ProjectExport) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	projBytes, err := json.MarshalIndent(exp.Project, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "project.json"), append(projBytes, '\n'), 0o644); err != nil {
		return err
	}
	if err := writeJSONL(filepath.Join(dir, "tasks.jsonl"), exp.Tasks); err != nil {
		return err
	}
	if err := writeJSONL(filepath.Join(dir, "dependencies.jsonl"), exp.Dependencies); err != nil {
		return err
	}
	if err := writeJSONL(filepath.Join(dir, "references.jsonl"), exp.References); err != nil {
		return err
	}
	if err := writeJSONL(filepath.Join(dir, "comments.jsonl"), exp.Comments); err != nil {
		return err
	}
	if err := writeJSONL(filepath.Join(dir, "notes.jsonl"), exp.Notes); err != nil {
		return err
	}
	return writeJSONL(filepath.Join(dir, "stale_rules.jsonl"), exp.StaleRules)
}

func writeJSONL[T any](path string, items []T) error {
	var buf bytes.Buffer
	for _, it := range items {
		b, err := json.Marshal(it)
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

// ReadExportDir reads a project export directory created by WriteExportDir.
func ReadExportDir(dir string) (model.ProjectExport, error) {
	var exp model.ProjectExport
	projBytes, err := os.ReadFile(filepath.Join(dir, "project.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return model.ProjectExport{}, model.NewAppError(model.ErrCodeNotFound, fmt.Sprintf("missing %s", filepath.Join(dir, "project.json")), "Run `ptm export` first or pass --dir.")
		}
		return model.ProjectExport{}, err
	}
	if err := json.Unmarshal(projBytes, &exp.Project); err != nil {
		return model.ProjectExport{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid project.json: %v", err), "")
	}
	if exp.Tasks, err = readJSONL[model.ExportTask](filepath.Join(dir, "tasks.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	if exp.Dependencies, err = readJSONL[model.ExportDependency](filepath.Join(dir, "dependencies.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	if exp.References, err = readJSONL[model.ExportReference](filepath.Join(dir, "references.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	if exp.Comments, err = readJSONL[model.ExportComment](filepath.Join(dir, "comments.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	if exp.Notes, err = readJSONL[model.ExportNote](filepath.Join(dir, "notes.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	if exp.StaleRules, err = readJSONL[model.ExportStaleRule](filepath.Join(dir, "stale_rules.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	return exp, nil
}

func readJSONL[T any](path string) ([]T, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []T{}, nil
		}
		return nil, err
	}
	out := []T{}
	lineNo := 0
	for line := range bytes.Lines(b) {
		lineNo++
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var item T
		if err := json.Unmarshal(line, &item); err != nil {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s line %d: %v", filepath.Base(path), lineNo, err), "")
		}
		out = append(out, item)
	}
	return out, nil
}
