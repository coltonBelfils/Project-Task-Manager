package mcp

import (
	"context"
	"fmt"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// Typed handlers behind ptm_find and ptm_audit, also called by the hidden aliases
// ptm_ready, ptm_list, ptm_tree, ptm_search, ptm_stale, ptm_lint and ptm_activity.

type readyArgs struct {
	Project        string   `json:"project"`
	CWD            string   `json:"cwd"`
	AllProjects    bool     `json:"all_projects"`
	OwnerRole      string   `json:"owner_role"`
	Difficulty     string   `json:"difficulty"`
	Under          string   `json:"under"`
	IncludeStale   bool     `json:"include_stale"`
	IncludeParents bool     `json:"include_parents"`
	Compact        *bool    `json:"compact"`
	Fields         []string `json:"fields"`
	Limit          int      `json:"limit"`
	Offset         int      `json:"offset"`
}

func (s *Server) readyTasks(ctx context.Context, in readyArgs) (any, error) {
	projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
	if !in.AllProjects && projKey == "" && strings.TrimSpace(in.Under) == "" {
		var err error
		projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
		if err != nil {
			return nil, err
		}
	}
	if in.AllProjects {
		projKey = ""
	}
	opts := store.ReadyOptions{
		ProjectKey:       projKey,
		AllProjects:      in.AllProjects,
		UnderRef:         in.Under,
		IncludeStale:     in.IncludeStale,
		IncludeComposite: in.IncludeParents,
	}
	if strings.TrimSpace(in.OwnerRole) != "" {
		o := model.OwnerRole(strings.TrimSpace(in.OwnerRole))
		if !o.Valid() {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid owner_role %q", in.OwnerRole), "Valid: agent, user.")
		}
		opts.OwnerRole = &o
	}
	if strings.TrimSpace(in.Difficulty) != "" {
		d, err := model.NormalizeDifficulty(in.Difficulty)
		if err != nil {
			return nil, err
		}
		opts.Difficulty = &d
	}
	tasks, err := s.store.GetReady(ctx, opts)
	if err != nil {
		return nil, err
	}
	return shapedPage(tasks, in.Offset, clampLimit(in.Limit, 50, 500), in.Compact, in.Fields)
}

type listArgs struct {
	Project         string   `json:"project"`
	CWD             string   `json:"cwd"`
	AllProjects     bool     `json:"all_projects"`
	Status          *string  `json:"status"`
	OwnerRole       *string  `json:"owner_role"`
	Kind            *string  `json:"kind"`
	Priority        *int     `json:"priority"`
	Difficulty      *string  `json:"difficulty"`
	Parent          string   `json:"parent"`
	TopLevel        bool     `json:"top_level"`
	Tag             string   `json:"tag"`
	NeedsUpdate     *bool    `json:"needs_update"`
	ReadyOnly       bool     `json:"ready_only"`
	BlockedOnly     bool     `json:"blocked_only"`
	LeavesOnly      bool     `json:"leaves_only"`
	IncludeRolledUp bool     `json:"include_rolled_up"`
	Compact         *bool    `json:"compact"`
	Fields          []string `json:"fields"`
	Limit           int      `json:"limit"`
	Offset          int      `json:"offset"`
}

func (s *Server) listTasks(ctx context.Context, in listArgs) (any, error) {
	if in.ReadyOnly && in.BlockedOnly {
		return nil, model.NewAppError(model.ErrCodeValidation, "conflicting filters: ready_only and blocked_only cannot both be true", "")
	}
	if in.TopLevel && strings.TrimSpace(in.Parent) != "" {
		return nil, model.NewAppError(model.ErrCodeValidation, "conflicting filters: top_level and parent cannot be combined", "")
	}
	projKey := ""
	if !in.AllProjects {
		projKey = s.resolveProjectOptional(ctx, in.Project, in.CWD)
		if projKey == "" && strings.TrimSpace(in.Parent) == "" {
			var err error
			projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
		}
	}
	f := store.ListTasksFilter{
		ProjectKey:      projKey,
		AllProjects:     in.AllProjects,
		ParentRef:       in.Parent,
		TopLevel:        in.TopLevel,
		Tag:             in.Tag,
		NeedsUpdate:     in.NeedsUpdate,
		ReadyOnly:       in.ReadyOnly,
		BlockedOnly:     in.BlockedOnly,
		LeavesOnly:      in.LeavesOnly,
		IncludeRolledUp: in.IncludeRolledUp,
	}
	if in.Status != nil {
		st := model.Status(*in.Status)
		if !st.Valid() {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid status %q", *in.Status), "Valid: todo, in_progress, blocked, done, cancelled.")
		}
		f.Status = &st
	}
	if in.OwnerRole != nil {
		o := model.OwnerRole(*in.OwnerRole)
		if !o.Valid() {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid owner_role %q", *in.OwnerRole), "Valid: agent, user.")
		}
		f.OwnerRole = &o
	}
	if in.Kind != nil {
		k := model.Kind(*in.Kind)
		if !k.Valid() {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid kind %q", *in.Kind), "Valid: task, decision, question, bug, chore, epic.")
		}
		f.Kind = &k
	}
	if in.Priority != nil {
		p := model.Priority(*in.Priority)
		if !p.Valid() {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid priority %d", *in.Priority), "Priority must be 0, 1, 2, or 3.")
		}
		f.Priority = &p
	}
	if in.Difficulty != nil {
		d, err := model.NormalizeDifficulty(*in.Difficulty)
		if err != nil {
			return nil, err
		}
		f.Difficulty = &d
	}
	tasks, err := s.store.ListTasks(ctx, f)
	if err != nil {
		return nil, err
	}
	return shapedPage(tasks, in.Offset, clampLimit(in.Limit, 100, 1000), in.Compact, in.Fields)
}

type treeArgs struct {
	Project         string  `json:"project"`
	CWD             string  `json:"cwd"`
	Root            string  `json:"root"`
	Compact         *bool   `json:"compact"`
	MaxDepth        *int    `json:"max_depth"`
	Status          *string `json:"status"`
	IncludeRolledUp bool    `json:"include_rolled_up"`
}

func (s *Server) taskTree(ctx context.Context, in treeArgs) (any, error) {
	projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
	if projKey == "" && strings.TrimSpace(in.Root) == "" {
		var err error
		projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
		if err != nil {
			return nil, err
		}
	}
	var statusPtr *model.Status
	if in.Status != nil {
		st := model.Status(strings.TrimSpace(*in.Status))
		if !st.Valid() {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid status %q", *in.Status), "Valid: todo, in_progress, blocked, done, cancelled.")
		}
		statusPtr = &st
	}
	tree, err := s.store.GetTreeWithOptions(ctx, store.TreeOptions{
		ProjectKey:      projKey,
		RootRef:         in.Root,
		MaxDepth:        in.MaxDepth,
		Status:          statusPtr,
		IncludeRolledUp: in.IncludeRolledUp,
	})
	if err != nil {
		return nil, err
	}
	if tree == nil {
		tree = []*model.TaskNode{}
	}
	if in.Compact == nil || *in.Compact {
		return model.CompactTree(tree), nil
	}
	return tree, nil
}

type searchArgs struct {
	Query       string   `json:"query"`
	Match       string   `json:"match"`
	Project     string   `json:"project"`
	CWD         string   `json:"cwd"`
	AllProjects bool     `json:"all_projects"`
	Compact     *bool    `json:"compact"`
	Fields      []string `json:"fields"`
	Limit       int      `json:"limit"`
	Offset      int      `json:"offset"`
}

func (s *Server) searchTasks(ctx context.Context, in searchArgs) (any, error) {
	if strings.TrimSpace(in.Query) == "" {
		return nil, model.NewAppError(model.ErrCodeValidation, "search query is required", "Pass a non-empty query string.")
	}
	projKey := ""
	if !in.AllProjects {
		var err error
		projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
		if err != nil {
			return nil, err
		}
	}
	tasks, err := s.store.SearchWithOptions(ctx, store.SearchOptions{
		ProjectKey:  projKey,
		AllProjects: in.AllProjects,
		Query:       in.Query,
		Mode:        in.Match,
	})
	if err != nil {
		return nil, err
	}
	return shapedPage(tasks, in.Offset, clampLimit(in.Limit, 20, 200), in.Compact, in.Fields)
}

type staleArgs struct {
	Project     string `json:"project"`
	CWD         string `json:"cwd"`
	AllProjects bool   `json:"all_projects"`
	DirectOnly  bool   `json:"direct_only"`
	Compact     *bool  `json:"compact"`
}

func (s *Server) staleTasks(ctx context.Context, in staleArgs) (any, error) {
	projKey := ""
	if !in.AllProjects {
		var err error
		projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
		if err != nil {
			return nil, err
		}
	}
	groups, err := s.store.ListStale(ctx, projKey, in.AllProjects, in.DirectOnly)
	if err != nil {
		return nil, err
	}
	if groups == nil {
		groups = []model.StaleGroup{}
	}
	if in.Compact != nil && !*in.Compact {
		return groups, nil
	}
	return compactStaleGroups(groups), nil
}

type lintArgs struct {
	Project     string `json:"project"`
	CWD         string `json:"cwd"`
	AllProjects bool   `json:"all_projects"`
}

func (s *Server) lintReport(ctx context.Context, in lintArgs) (any, error) {
	projKey := ""
	if !in.AllProjects {
		var err error
		projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
		if err != nil {
			return nil, err
		}
	}
	issues, err := s.store.Lint(ctx, projKey, in.AllProjects)
	if err != nil {
		return nil, err
	}
	if issues == nil {
		issues = []model.LintIssue{}
	}
	for i := range issues {
		issues[i].Hint = mcpHint(issues[i].Hint)
	}
	return issues, nil
}

type activityArgs struct {
	Project     string `json:"project"`
	CWD         string `json:"cwd"`
	AllProjects bool   `json:"all_projects"`
	Limit       int    `json:"limit"`
}

func (s *Server) activityLog(ctx context.Context, in activityArgs) (any, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	projKey := ""
	if !in.AllProjects {
		var err error
		projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
		if err != nil {
			return nil, err
		}
	}
	return s.store.ListActivity(ctx, projKey, in.AllProjects, limit)
}
