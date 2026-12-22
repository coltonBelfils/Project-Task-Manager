package mcp

import (
	"context"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// Typed handlers behind ptm_project's list, create and update actions, also called by the
// hidden aliases ptm_project_list, ptm_project_create and ptm_project_update.

type projectListArgs struct {
	IncludeArchived bool `json:"include_archived"`
}

func (s *Server) projectList(ctx context.Context, in projectListArgs) (any, error) {
	projs, err := s.store.ListProjects(ctx, in.IncludeArchived)
	if err != nil {
		return nil, err
	}
	if projs == nil {
		projs = []model.ProjectSummary{}
	}
	return projs, nil
}

type projectCreateArgs struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	Description string `json:"description"`
	RootPath    string `json:"root_path"`
}

func (s *Server) projectCreate(ctx context.Context, in projectCreateArgs) (any, error) {
	return s.store.CreateProject(ctx, store.CreateProjectInput{
		Key:         in.Key,
		Name:        in.Name,
		Slug:        in.Slug,
		Description: in.Description,
		RootPath:    in.RootPath,
		ActorRole:   s.opts.ActorRole,
		ActorName:   s.opts.ActorName,
	})
}

type projectUpdateArgs struct {
	Project     string  `json:"project"`
	Name        *string `json:"name"`
	Slug        *string `json:"slug"`
	Description *string `json:"description"`
	RootPath    *string `json:"root_path"`
	Archived    *bool   `json:"archived"`
	ByUser      bool    `json:"by_user"`
}

func (s *Server) projectUpdate(ctx context.Context, in projectUpdateArgs) (any, error) {
	if strings.TrimSpace(in.Project) == "" {
		return nil, model.NewAppError(model.ErrCodeValidation, "project is required", "Pass the project key or slug.")
	}
	return s.store.UpdateProject(ctx, in.Project, store.UpdateProjectInput{
		Name:        in.Name,
		Slug:        in.Slug,
		Description: in.Description,
		RootPath:    in.RootPath,
		Archived:    in.Archived,
		ByUser:      in.ByUser,
		ActorRole:   s.opts.ActorRole,
		ActorName:   s.opts.ActorName,
	})
}
