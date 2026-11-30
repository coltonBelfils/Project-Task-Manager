package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"ptm/internal/config"
	"ptm/internal/model"
)

// CreateProjectInput defines inputs for creating a new project.
type CreateProjectInput struct {
	Key         string          `json:"key"`
	Name        string          `json:"name"`
	Slug        string          `json:"slug,omitempty"`
	Description string          `json:"description,omitempty"`
	RootPath    string          `json:"root_path,omitempty"`
	ActorRole   model.OwnerRole `json:"-"`
	ActorName   string          `json:"-"`
}

// UpdateProjectInput defines optional updates for a project.
type UpdateProjectInput struct {
	Name        *string         `json:"name,omitempty"`
	Slug        *string         `json:"slug,omitempty"`
	Description *string         `json:"description,omitempty"`
	RootPath    *string         `json:"root_path,omitempty"`
	Archived    *bool           `json:"archived,omitempty"`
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
	slug := strings.TrimSpace(in.Slug)
	if slug == "" {
		slug = model.Slugify(name)
	} else {
		slug = model.Slugify(slug)
	}

	var rootPath any
	canonRoot := ""
	if strings.TrimSpace(in.RootPath) != "" {
		canonRoot, err = config.CanonicalPath(in.RootPath)
		if err != nil {
			return model.Project{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid root_path: %v", err), "")
		}
		rootPath = canonRoot
	}

	var out model.Project
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		now := nowUTC()
		res, err := tx.ExecContext(ctx, `
			INSERT INTO projects(key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, 1, 0, ?, ?)
		`, key, slug, name, strings.TrimSpace(in.Description), rootPath, now, now)
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				return model.NewAppError(
					model.ErrCodeConflict,
					fmt.Sprintf("project with key %q, slug %q, or root_path %q already exists", key, slug, canonRoot),
					"Choose a distinct --key, --slug, or --path.",
				)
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
	err := s.withTx(ctx, func(tx *sql.Tx) error {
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
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		where := "WHERE archived = 0"
		if includeArchived {
			where = ""
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id, key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at
			FROM projects
			`+where+`
			ORDER BY archived ASC, name ASC
		`)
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

func summarizeProjectTx(ctx context.Context, tx *sql.Tx, p model.Project) (model.ProjectSummary, error) {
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
	for _, t := range tasks {
		if !t.Status.IsTerminal() {
			sum.OpenTasks++
		}
		if t.Status == model.StatusDone {
			sum.DoneCount++
		}
		if t.Status == model.StatusInProgress {
			sum.InProgressCount++
		}
		if t.NeedsUpdate && !t.Status.IsTerminal() {
			sum.NeedsUpdateCount++
		}
		if t.EffectiveState == model.EffectiveReady {
			if t.OwnerRole == model.OwnerAgent {
				sum.ReadyAgent++
			} else {
				sum.ReadyUser++
				if t.UnblocksCount > 0 {
					sum.UserBlocking++
				}
			}
		}
	}
	return sum, nil
}

// UpdateProject updates mutable metadata on a project.
func (s *Store) UpdateProject(ctx context.Context, keyOrSlug string, in UpdateProjectInput) (model.Project, error) {
	var out model.Project
	err := s.withTx(ctx, func(tx *sql.Tx) error {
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
			p.Slug = model.Slugify(*in.Slug)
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
				canon, err := config.CanonicalPath(*in.RootPath)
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
				return model.NewAppError(model.ErrCodeConflict, "duplicate project slug or root_path", "")
			}
			return err
		}
		out = p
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
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at
			FROM projects
			WHERE archived = 0
		`)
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
	return config.DetectProjectFromCWD(cwd, projects), nil
}

// ListProjectsRaw returns non-archived projects without summary counts (fast path for CWD detection).
func (s *Store) ListProjectsRaw(ctx context.Context) ([]model.Project, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at
		FROM projects
		WHERE archived = 0
		ORDER BY name ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Project
	for rows.Next() {
		var p model.Project
		var rootPath sql.NullString
		var archived int
		if err := rows.Scan(
			&p.ID, &p.Key, &p.Slug, &p.Name, &p.Description, &rootPath,
			&p.NextTaskNum, &archived, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, err
		}
		p.RootPath = rootPath.String
		p.Archived = archived != 0
		out = append(out, p)
	}
	if err := rows.Err(); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return out, nil
}
