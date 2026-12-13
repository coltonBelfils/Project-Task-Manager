package mcp

import (
	"context"
	"strings"

	"ptm/internal/model"
)

// Typed read handlers. The core tools (ptm_next, ptm_show) call these directly; the hidden
// pre-consolidation aliases (ptm_status, ptm_user_queue, ptm_context, ...) decode their
// arguments and call the same methods.

// scopeArgs picks a project (or all of them).
type scopeArgs struct {
	Project     string `json:"project"`
	CWD         string `json:"cwd"`
	AllProjects bool   `json:"all_projects"`
}

// taskArgs names one task.
type taskArgs struct {
	Task    string `json:"task"`
	Project string `json:"project"`
	CWD     string `json:"cwd"`
}

// projectKeyFor resolves in's project, or "" for all projects.
func (s *Server) projectKeyFor(ctx context.Context, in scopeArgs) (string, error) {
	if in.AllProjects {
		return "", nil
	}
	return s.resolveProjectRequired(ctx, in.Project, in.CWD)
}

// projectStatus is one project's summary, or every non-archived project's.
func (s *Server) projectStatus(ctx context.Context, in scopeArgs) (any, error) {
	if in.AllProjects {
		projs, err := s.store.ListProjects(ctx, false)
		if err != nil {
			return nil, err
		}
		if projs == nil {
			projs = []model.ProjectSummary{}
		}
		return projs, nil
	}
	projKey, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
	if err != nil {
		return nil, err
	}
	return s.store.GetProject(ctx, projKey)
}

// nextReport is the session dashboard, compact unless compact is explicitly false.
func (s *Server) nextReport(ctx context.Context, in scopeArgs, limit int, compact *bool) (any, error) {
	if limit <= 0 {
		limit = 10
	}
	projKey, err := s.projectKeyFor(ctx, in)
	if err != nil {
		return nil, err
	}
	rep, err := s.store.GetNext(ctx, projKey, in.AllProjects, limit)
	if err != nil {
		return nil, err
	}
	if compact != nil && !*compact {
		return rep, nil
	}
	return compactNextReport(rep), nil
}

func (s *Server) userQueue(ctx context.Context, in scopeArgs) (any, error) {
	projKey, err := s.projectKeyFor(ctx, in)
	if err != nil {
		return nil, err
	}
	items, err := s.store.GetUserQueue(ctx, projKey, in.AllProjects)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []model.UserQueueItem{}
	}
	return items, nil
}

func (s *Server) taskContext(ctx context.Context, in taskArgs) (model.ContextDossier, error) {
	return s.store.GetContext(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task)
}

func (s *Server) taskDetail(ctx context.Context, in taskArgs) (model.TaskDetail, error) {
	return s.store.GetTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task)
}

func (s *Server) whyBlocked(ctx context.Context, in taskArgs) (model.BlockExplanation, error) {
	return s.store.WhyBlocked(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task)
}

// depTree walks prerequisites (direction "up", the default) or dependents ("down").
func (s *Server) depTree(ctx context.Context, in taskArgs, direction string) (*model.DepTreeNode, error) {
	dir := strings.TrimSpace(direction)
	if dir == "" {
		dir = "up"
	}
	return s.store.GetDependencyTree(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, dir)
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
