package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"ptm/internal/model"
	"ptm/internal/projpath"
)

// CreateProjectInput defines inputs for creating a new project.
type CreateProjectInput struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	Slug        string `json:"slug,omitempty"`
	Description string `json:"description,omitempty"`
	RootPath    string `json:"root_path,omitempty"`
	// AllowTrainingFreeTiers sets dispatch_settings.allow_training_free_tiers; nil keeps the
	// default (allowed). false stores a settings row with it off.
	AllowTrainingFreeTiers *bool           `json:"allow_training_free_tiers,omitempty"`
	ActorRole              model.OwnerRole `json:"-"`
	ActorName              string          `json:"-"`
}

// UpdateProjectInput defines optional updates for a project.
type UpdateProjectInput struct {
	Name        *string         `json:"name,omitempty"`
	Slug        *string         `json:"slug,omitempty"`
	Description *string         `json:"description,omitempty"`
	RootPath    *string         `json:"root_path,omitempty"`
	Archived    *bool           `json:"archived,omitempty"`
	ByUser      bool            `json:"by_user,omitempty"` // the user told the agent to archive it
	ActorRole   model.OwnerRole `json:"-"`
	ActorName   string          `json:"-"`
}

// CreateProject registers a new project in SQLite.
func (s *Store) CreateProject(ctx context.Context, in CreateProjectInput) (model.Project, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return model.Project{}, model.NewAppError(model.ErrCodeValidation, "project name is required", "Pass a non-empty project name.")
	}
	key, err := model.NormalizeProjectKey(in.Key)
	if err != nil {
		return model.Project{}, err
	}
	slug := model.Slugify(in.Slug)
	if slug == "" {
		slug = model.Slugify(name)
	}
	if slug == "" {
		// Names without ASCII letters/digits (e.g. "日本語") would otherwise all share one slug.
		slug = strings.ToLower(key)
	}

	var rootPath any
	canonRoot := ""
	if strings.TrimSpace(in.RootPath) != "" {
		canonRoot, err = projpath.CanonicalPath(in.RootPath)
		if err != nil {
			return model.Project{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid root_path: %v", err), "")
		}
		rootPath = canonRoot
	}

	var out model.Project
	err = s.withTx(ctx, func(tx *Tx) error {
		now := nowUTC()
		res, err := tx.ExecContext(ctx, `
			INSERT INTO projects(owner_id, key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, 1, 0, ?, ?)
		`, tx.userID, key, slug, name, strings.TrimSpace(in.Description), rootPath, now, now)
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				return projectConflictError(ctx, tx, 0, key, slug, canonRoot)
			}
			return err
		}
		id, _ := res.LastInsertId()
		out = model.Project{
			ID:          id,
			Key:         key,
			Slug:        slug,
			Name:        name,
			Description: strings.TrimSpace(in.Description),
			RootPath:    canonRoot,
			NextTaskNum: 1,
			Archived:    false,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if in.AllowTrainingFreeTiers != nil && !*in.AllowTrainingFreeTiers {
			ds := model.DefaultDispatchSettings(key)
			ds.AllowTrainingFreeTiers = false
			if err := saveDispatchSettingsTx(ctx, tx, out, ds); err != nil {
				return err
			}
		}
		actorRole, actorName := "system", ""
		if in.ActorRole != "" || strings.TrimSpace(in.ActorName) != "" {
			actorRole, actorName = normalizeActor(in.ActorRole, in.ActorName)
		}
		return logActivityTx(ctx, tx, id, nil, actorRole, actorName, "project_created", map[string]any{
			"key":  key,
			"name": name,
		})
	})
	return out, err
}

// GetProject retrieves a project by key or slug, along with summary counters.
func (s *Store) GetProject(ctx context.Context, keyOrSlug string) (model.ProjectSummary, error) {
	var out model.ProjectSummary
	err := s.withReadTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, keyOrSlug)
		if err != nil {
			return err
		}
		sum, err := summarizeProjectTx(ctx, tx, p)
		if err != nil {
			return err
		}
		out = sum
		return nil
	})
	return out, err
}

// ListProjects returns all projects (optionally including archived ones) with task health counters.
func (s *Store) ListProjects(ctx context.Context, includeArchived bool) ([]model.ProjectSummary, error) {
	var out []model.ProjectSummary
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where := "WHERE owner_id = ? AND archived = 0"
		if includeArchived {
			where = "WHERE owner_id = ?"
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id, key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at
			FROM projects
			`+where+`
			ORDER BY archived ASC, name ASC
		`, tx.userID)
		if err != nil {
			return err
		}
		defer rows.Close()

		var projects []model.Project
		for rows.Next() {
			var p model.Project
			var rootPath sql.NullString
			var archived int
			if err := rows.Scan(
				&p.ID, &p.Key, &p.Slug, &p.Name, &p.Description, &rootPath,
				&p.NextTaskNum, &archived, &p.CreatedAt, &p.UpdatedAt,
			); err != nil {
				return err
			}
			p.RootPath = rootPath.String
			p.Archived = archived != 0
			projects = append(projects, p)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		out = make([]model.ProjectSummary, 0, len(projects))
		for _, p := range projects {
			sum, err := summarizeProjectTx(ctx, tx, p)
			if err != nil {
				return err
			}
			out = append(out, sum)
		}
		return nil
	})
	return out, err
}

func summarizeProjectTx(ctx context.Context, tx *Tx, p model.Project) (model.ProjectSummary, error) {
	tasks, err := queryTasksTx(ctx, tx, `
		SELECT `+taskSelectCols+taskFromJoins+`
		WHERE t.project_id = ?
	`, p.ID)
	if err != nil {
		return model.ProjectSummary{}, err
	}
	if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
		return model.ProjectSummary{}, err
	}

	sum := model.ProjectSummary{
		Project:    p,
		TotalTasks: len(tasks),
	}
	abandoned, err := abandonedClaimsTx(ctx, tx, tasks, time.Now())
	if err != nil {
		return model.ProjectSummary{}, err
	}
	sum.AbandonedClaims = len(abandoned)
	today := Today()
	for _, t := range tasks {
		if !t.Status.IsTerminal() {
			sum.OpenTasks++
		}
		if t.Status == model.StatusBlocked && t.ReviewAfter != "" && t.ReviewAfter <= today {
			sum.DueForReview++
		}
		if t.Status == model.StatusDone {
			sum.DoneCount++
		}
		if t.Status == model.StatusInProgress {
			sum.InProgressCount++
		}
		if t.NeedsUpdate {
			sum.NeedsUpdateCount++
		}
		if t.IsLeaf {
			sum.TotalLeaves++
			if !t.Status.IsTerminal() {
				sum.OpenLeaves++
			}
			if t.Status == model.StatusDone {
				sum.DoneLeaves++
			}
			if t.EffectiveState == model.EffectiveReady {
				sum.ReadyLeaves++
			}
		} else {
			sum.CompositeTasks++
		}
		if t.EffectiveState == model.EffectiveReady && t.OwnerRole == model.OwnerAgent {
			sum.ReadyAgent++
		}
		if t.OwnerRole == model.OwnerUser && awaitsUser(t) {
			sum.ReadyUser++
			if t.UnblocksCount > 0 {
				sum.UserBlocking++
			}
		}
	}
	return sum, nil
}

// UpdateProject updates mutable metadata on a project.
func (s *Store) UpdateProject(ctx context.Context, keyOrSlug string, in UpdateProjectInput) (model.ProjectUpdate, error) {
	var out model.ProjectUpdate
	err := s.withTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, keyOrSlug)
		if err != nil {
			return err
		}
		if in.Name != nil {
			name := strings.TrimSpace(*in.Name)
			if name == "" {
				return model.NewAppError(model.ErrCodeValidation, "project name cannot be empty", "")
			}
			p.Name = name
		}
		if in.Slug != nil {
			if strings.TrimSpace(*in.Slug) == "" {
				return model.NewAppError(model.ErrCodeValidation, "project slug cannot be empty", "Pass a non-empty slug.")
			}
			slug := model.Slugify(*in.Slug)
			if slug == "" {
				return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid slug %q", *in.Slug), "Use letters or digits.")
			}
			p.Slug = slug
		}
		if in.Description != nil {
			p.Description = strings.TrimSpace(*in.Description)
		}
		var rootVal any
		if in.RootPath != nil {
			if strings.TrimSpace(*in.RootPath) == "" {
				p.RootPath = ""
				rootVal = nil
			} else {
				canon, err := projpath.CanonicalPath(*in.RootPath)
				if err != nil {
					return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid root_path: %v", err), "")
				}
				p.RootPath = canon
				rootVal = canon
			}
		} else if p.RootPath != "" {
			rootVal = p.RootPath
		}
		if in.Archived != nil {
			if *in.Archived && !p.Archived {
				if out.Warnings, err = guardArchiveTx(ctx, tx, p, in); err != nil {
					return err
				}
			}
			p.Archived = *in.Archived
		}
		p.UpdatedAt = nowUTC()
		archivedInt := 0
		if p.Archived {
			archivedInt = 1
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE projects
			SET slug = ?, name = ?, description = ?, root_path = ?, archived = ?, updated_at = ?
			WHERE id = ?
		`, p.Slug, p.Name, p.Description, rootVal, archivedInt, p.UpdatedAt, p.ID); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				return projectConflictError(ctx, tx, p.ID, "", p.Slug, p.RootPath)
			}
			return err
		}
		out.Project = p
		actorRole, actorName := "user", ""
		if in.ActorRole != "" || strings.TrimSpace(in.ActorName) != "" {
			actorRole, actorName = normalizeActor(in.ActorRole, in.ActorName)
		}
		return logActivityTx(ctx, tx, p.ID, nil, actorRole, actorName, "project_updated", map[string]any{
			"key": p.Key,
		})
	})
	return out, err
}

// DetectProject resolves the active project for a given working directory.
func (s *Store) DetectProject(ctx context.Context, cwd string) (*model.Project, error) {
	var projects []model.Project
	err := s.withReadTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at
			FROM projects
			WHERE owner_id = ? AND archived = 0
		`, tx.userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p model.Project
			var rootPath sql.NullString
			var archived int
			if err := rows.Scan(
				&p.ID, &p.Key, &p.Slug, &p.Name, &p.Description, &rootPath,
				&p.NextTaskNum, &archived, &p.CreatedAt, &p.UpdatedAt,
			); err != nil {
				return err
			}
			p.RootPath = rootPath.String
			p.Archived = archived != 0
			projects = append(projects, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return projpath.DetectProjectFromCWD(cwd, projects), nil
}

// ListProjectsRaw returns non-archived projects without summary counts (fast path for CWD detection).
func (s *Store) ListProjectsRaw(ctx context.Context) ([]model.Project, error) {
	var out []model.Project
	err := s.withReadTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at
			FROM projects
			WHERE owner_id = ? AND archived = 0
			ORDER BY name ASC
		`, tx.userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p model.Project
			var rootPath sql.NullString
			var archived int
			if err := rows.Scan(
				&p.ID, &p.Key, &p.Slug, &p.Name, &p.Description, &rootPath,
				&p.NextTaskNum, &archived, &p.CreatedAt, &p.UpdatedAt,
			); err != nil {
				return err
			}
			p.RootPath = rootPath.String
			p.Archived = archived != 0
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// projectConflictError names the existing project that already holds the key, slug or
// root_path, including whether it is archived (archived projects keep their root_path).
// excludeID (non-zero on update) skips the project being updated, whose own unchanged
// slug would otherwise match first and be reported as the conflict.
func projectConflictError(ctx context.Context, tx *Tx, excludeID int64, key, slug, root string) error {
	var otherKey, field string
	var archived int
	// Uniqueness is per owner and case-insensitive for key and slug (see migration 005).
	checks := []struct{ col, expr, val string }{
		{"key", "UPPER(key) = UPPER(?)", key},
		{"slug", "LOWER(slug) = LOWER(?)", slug},
		{"root_path", "root_path = ?", root},
	}
	for _, c := range checks {
		if c.val == "" {
			continue
		}
		err := tx.QueryRowContext(ctx, `SELECT key, archived FROM projects WHERE owner_id = ? AND id != ? AND `+c.expr+` LIMIT 1`, tx.userID, excludeID, c.val).Scan(&otherKey, &archived)
		if err == nil {
			field = c.col
			break
		}
	}
	if field == "" {
		return model.NewAppError(model.ErrCodeConflict, "a project with that key, slug or root_path already exists", "Choose a distinct key, slug or root_path.")
	}
	hint := "Choose a distinct key, slug or root_path."
	state := ""
	if archived != 0 {
		state = " (archived)"
		if field == "root_path" {
			hint = fmt.Sprintf("Clear its path with ptm_project {action: \"update\", project: %q, root_path: \"\"} or unarchive it.", otherKey)
		}
	}
	return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("project %s%s already uses this %s", otherKey, state, field), hint)
}
