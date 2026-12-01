package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"ptm/docs"
	"ptm/internal/model"
	"ptm/internal/store"
)

func decodeArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return model.NewAppError(
			model.ErrCodeValidation,
			fmt.Sprintf("invalid tool arguments: %v", err),
			"Check parameter names and types against the tool's inputSchema.",
		)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return model.NewAppError(
			model.ErrCodeValidation,
			"invalid tool arguments: unexpected trailing data",
			"Pass a single JSON object matching inputSchema.",
		)
	}
	return nil
}

func boolPtr(b bool) *bool { return &b }

func roHints() *ToolAnnotations {
	return &ToolAnnotations{
		ReadOnlyHint:    boolPtr(true),
		DestructiveHint: boolPtr(false),
		IdempotentHint:  boolPtr(true),
		OpenWorldHint:   boolPtr(false),
	}
}

func writeHints(idempotent bool) *ToolAnnotations {
	return &ToolAnnotations{
		ReadOnlyHint:    boolPtr(false),
		DestructiveHint: boolPtr(false),
		IdempotentHint:  boolPtr(idempotent),
		OpenWorldHint:   boolPtr(false),
	}
}

func destructiveHints(idempotent bool) *ToolAnnotations {
	return &ToolAnnotations{
		ReadOnlyHint:    boolPtr(false),
		DestructiveHint: boolPtr(true),
		IdempotentHint:  boolPtr(idempotent),
		OpenWorldHint:   boolPtr(false),
	}
}

func objSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string, enumVals ...string) map[string]any {
	p := map[string]any{
		"type":        "string",
		"description": desc,
	}
	if len(enumVals) > 0 {
		p["enum"] = enumVals
	}
	return p
}

func boolProp(desc string) map[string]any {
	return map[string]any{
		"type":        "boolean",
		"description": desc,
	}
}

func intProp(desc string, minVal, maxVal *int) map[string]any {
	p := map[string]any{
		"type":        "integer",
		"description": desc,
	}
	if minVal != nil {
		p["minimum"] = *minVal
	}
	if maxVal != nil {
		p["maximum"] = *maxVal
	}
	return p
}

func intPtr(v int) *int { return &v }

func strArrayProp(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": desc,
		"items":       map[string]any{"type": "string"},
	}
}

func projectProp() map[string]any {
	return strProp("Project key or slug (optional when cwd or server default resolves the project).")
}

func cwdProp() map[string]any {
	return strProp("Workspace directory path used to auto-detect the active project.")
}

func allProjectsProp() map[string]any {
	return boolProp("Query across all non-archived projects.")
}

func nonNilTasks(tasks []model.Task) []model.Task {
	if tasks == nil {
		return []model.Task{}
	}
	return tasks
}

func nonNilTaskRefs(refs []model.TaskRef) []model.TaskRef {
	if refs == nil {
		return []model.TaskRef{}
	}
	return refs
}

var (
	kindEnums       = []string{"task", "decision", "question", "bug", "chore", "epic"}
	statusEnums     = []string{"todo", "in_progress", "blocked", "done", "cancelled"}
	ownerEnums      = []string{"agent", "user"}
	diffEnums       = []string{"trivial", "easy", "medium", "hard", "expert"}
	diffFilterEnums = []string{"trivial", "easy", "medium", "hard", "expert", "none"}
	relEnums        = []string{"related", "see_also", "supersedes", "informed_by", "duplicates"}
)

func (s *Server) registerTools() {
	s.registerQueryTools()
	s.registerProjectTools()
	s.registerTaskMutationTools()
	s.registerRelationAndStaleTools()
}

func (s *Server) registerQueryTools() {
	// 1. ptm_status
	s.registerTool(Tool{
		Name:        "ptm_status",
		Description: "Show compact project health summary (task counts, ready agent/user tasks, stale count).",
		InputSchema: objSchema(map[string]any{
			"project":      projectProp(),
			"cwd":          cwdProp(),
			"all_projects": allProjectsProp(),
		}),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Project     string `json:"project"`
			CWD         string `json:"cwd"`
			AllProjects bool   `json:"all_projects"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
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
	})

	// 2. ptm_next
	s.registerTool(Tool{
		Name:        "ptm_next",
		Description: "Primary entry point for AI agent sessions: returns blocking_user items, needs_update tasks, in_progress tasks, and top ready_agent leaf tasks.",
		InputSchema: objSchema(map[string]any{
			"project":      projectProp(),
			"cwd":          cwdProp(),
			"all_projects": allProjectsProp(),
			"limit":        intProp("Maximum tasks per section (default 10).", intPtr(1), intPtr(200)),
		}),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Project     string `json:"project"`
			CWD         string `json:"cwd"`
			AllProjects bool   `json:"all_projects"`
			Limit       int    `json:"limit"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 10
		}
		projKey := ""
		if !in.AllProjects {
			var err error
			projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
		}
		return s.store.GetNext(ctx, projKey, in.AllProjects, limit)
	})

	// 3. ptm_ready
	s.registerTool(Tool{
		Name:        "ptm_ready",
		Description: "List unblocked actionable leaf tasks ordered by downstream impact, priority, and sort order.",
		InputSchema: objSchema(map[string]any{
			"project":         projectProp(),
			"cwd":             cwdProp(),
			"all_projects":    allProjectsProp(),
			"owner_role":      strProp("Filter by owner role.", ownerEnums...),
			"difficulty":      strProp("Filter by difficulty ('none' matches unset difficulty).", diffFilterEnums...),
			"under":           strProp("Restrict to descendants under a parent task key."),
			"include_stale":   boolProp("Include tasks flagged needs_update."),
			"include_parents": boolProp("Include composite parent tasks."),
		}),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Project        string `json:"project"`
			CWD            string `json:"cwd"`
			AllProjects    bool   `json:"all_projects"`
			OwnerRole      string `json:"owner_role"`
			Difficulty     string `json:"difficulty"`
			Under          string `json:"under"`
			IncludeStale   bool   `json:"include_stale"`
			IncludeParents bool   `json:"include_parents"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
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
		return nonNilTasks(tasks), nil
	})

	// 4. ptm_user_queue
	s.registerTool(Tool{
		Name:        "ptm_user_queue",
		Description: "List open unblocked for:user tasks and decisions sorted by how many downstream tasks they unblock.",
		InputSchema: objSchema(map[string]any{
			"project":      projectProp(),
			"cwd":          cwdProp(),
			"all_projects": allProjectsProp(),
		}),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Project     string `json:"project"`
			CWD         string `json:"cwd"`
			AllProjects bool   `json:"all_projects"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		projKey := ""
		if !in.AllProjects {
			var err error
			projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
		}
		items, err := s.store.GetUserQueue(ctx, projKey, in.AllProjects)
		if err != nil {
			return nil, err
		}
		if items == nil {
			items = []model.UserQueueItem{}
		}
		return items, nil
	})

	// 5. ptm_context
	s.registerTool(Tool{
		Name:        "ptm_context",
		Description: "Load complete single-call agent context dossier for a task (project, ancestors, subtasks, own & inherited dependencies with resolutions, unblocks, references, comments).",
		InputSchema: objSchema(map[string]any{
			"task":    strProp("Task key (e.g. LOW-42) or bare number when project/cwd is active."),
			"project": projectProp(),
			"cwd":     cwdProp(),
		}, "task"),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task    string `json:"task"`
			Project string `json:"project"`
			CWD     string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.GetContext(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task)
	})

	// 6. ptm_show
	s.registerTool(Tool{
		Name:        "ptm_show",
		Description: "Show task details, direct children, dependencies, dependents, references, and comments.",
		InputSchema: objSchema(map[string]any{
			"task":    strProp("Task key (e.g. LOW-42) or bare number when project/cwd is active."),
			"project": projectProp(),
			"cwd":     cwdProp(),
		}, "task"),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task    string `json:"task"`
			Project string `json:"project"`
			CWD     string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.GetTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task)
	})

	// 7. ptm_list
	s.registerTool(Tool{
		Name:        "ptm_list",
		Description: "List tasks with filters for status, owner_role, kind, priority, difficulty, parent, tag, staleness, and readiness.",
		InputSchema: objSchema(map[string]any{
			"project":      projectProp(),
			"cwd":          cwdProp(),
			"all_projects": allProjectsProp(),
			"status":       strProp("Filter by status.", statusEnums...),
			"owner_role":   strProp("Filter by owner role.", ownerEnums...),
			"kind":         strProp("Filter by task kind.", kindEnums...),
			"priority":     intProp("Filter by priority (0=critical, 1=high, 2=medium, 3=low).", intPtr(0), intPtr(3)),
			"difficulty":   strProp("Filter by difficulty ('none' matches unset difficulty).", diffFilterEnums...),
			"parent":       strProp("Filter by direct parent task key."),
			"top_level":    boolProp("Only top-level tasks (no parent)."),
			"tag":          strProp("Filter by tag name."),
			"needs_update": boolProp("True for only stale tasks, false to exclude stale tasks."),
			"ready_only":   boolProp("Only unblocked ready leaf tasks."),
			"blocked_only": boolProp("Only blocked tasks."),
			"leaves_only":  boolProp("Only leaf tasks."),
		}),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Project     string  `json:"project"`
			CWD         string  `json:"cwd"`
			AllProjects bool    `json:"all_projects"`
			Status      *string `json:"status"`
			OwnerRole   *string `json:"owner_role"`
			Kind        *string `json:"kind"`
			Priority    *int    `json:"priority"`
			Difficulty  *string `json:"difficulty"`
			Parent      string  `json:"parent"`
			TopLevel    bool    `json:"top_level"`
			Tag         string  `json:"tag"`
			NeedsUpdate *bool   `json:"needs_update"`
			ReadyOnly   bool    `json:"ready_only"`
			BlockedOnly bool    `json:"blocked_only"`
			LeavesOnly  bool    `json:"leaves_only"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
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
			ProjectKey:  projKey,
			AllProjects: in.AllProjects,
			ParentRef:   in.Parent,
			TopLevel:    in.TopLevel,
			Tag:         in.Tag,
			NeedsUpdate: in.NeedsUpdate,
			ReadyOnly:   in.ReadyOnly,
			BlockedOnly: in.BlockedOnly,
			LeavesOnly:  in.LeavesOnly,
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
		return nonNilTasks(tasks), nil
	})

	// 8. ptm_tree
	s.registerTool(Tool{
		Name:        "ptm_tree",
		Description: "Return hierarchical task tree for a project or rooted under a specific task.",
		InputSchema: objSchema(map[string]any{
			"project": projectProp(),
			"cwd":     cwdProp(),
			"root":    strProp("Optional root task key to restrict the subtree."),
		}),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Project string `json:"project"`
			CWD     string `json:"cwd"`
			Root    string `json:"root"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
		if projKey == "" && strings.TrimSpace(in.Root) == "" {
			var err error
			projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
		}
		tree, err := s.store.GetTree(ctx, projKey, in.Root)
		if err != nil {
			return nil, err
		}
		if tree == nil {
			tree = []*model.TaskNode{}
		}
		return tree, nil
	})

	// 9. ptm_search
	s.registerTool(Tool{
		Name:        "ptm_search",
		Description: "Full-text search across task keys, titles, descriptions, and resolutions.",
		InputSchema: objSchema(map[string]any{
			"query":        strProp("Search query string or task key."),
			"project":      projectProp(),
			"cwd":          cwdProp(),
			"all_projects": allProjectsProp(),
		}, "query"),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Query       string `json:"query"`
			Project     string `json:"project"`
			CWD         string `json:"cwd"`
			AllProjects bool   `json:"all_projects"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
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
		tasks, err := s.store.Search(ctx, projKey, in.AllProjects, in.Query)
		if err != nil {
			return nil, err
		}
		return nonNilTasks(tasks), nil
	})

	// 10. ptm_stale
	s.registerTool(Tool{
		Name:        "ptm_stale",
		Description: "List tasks flagged needs_update grouped by their originating root task.",
		InputSchema: objSchema(map[string]any{
			"project":      projectProp(),
			"cwd":          cwdProp(),
			"all_projects": allProjectsProp(),
			"direct_only":  boolProp("Only include directly flagged root tasks."),
		}),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Project     string `json:"project"`
			CWD         string `json:"cwd"`
			AllProjects bool   `json:"all_projects"`
			DirectOnly  bool   `json:"direct_only"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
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
		return groups, nil
	})

	// 11. ptm_lint
	s.registerTool(Tool{
		Name:        "ptm_lint",
		Description: "Audit the task graph for non-atomic tasks, cancelled dependencies, stale items, and missing user context.",
		InputSchema: objSchema(map[string]any{
			"project":      projectProp(),
			"cwd":          cwdProp(),
			"all_projects": allProjectsProp(),
		}),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Project     string `json:"project"`
			CWD         string `json:"cwd"`
			AllProjects bool   `json:"all_projects"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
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
		return issues, nil
	})

	// 12. ptm_dep_tree
	s.registerTool(Tool{
		Name:        "ptm_dep_tree",
		Description: "Show upstream prerequisites (direction='up') or downstream dependents (direction='down') for a task.",
		InputSchema: objSchema(map[string]any{
			"task":      strProp("Task key (e.g. LOW-42) or bare number when project/cwd is active."),
			"direction": strProp("Traversal direction: 'up' (prerequisites, default) or 'down' (dependents).", "up", "down"),
			"project":   projectProp(),
			"cwd":       cwdProp(),
		}, "task"),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task      string `json:"task"`
			Direction string `json:"direction"`
			Project   string `json:"project"`
			CWD       string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		dir := strings.TrimSpace(in.Direction)
		if dir == "" {
			dir = "up"
		}
		return s.store.GetDependencyTree(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, dir)
	})

	// 13. ptm_activity
	s.registerTool(Tool{
		Name:        "ptm_activity",
		Description: "List recent audit activity events for a project or across all projects.",
		InputSchema: objSchema(map[string]any{
			"project":      projectProp(),
			"cwd":          cwdProp(),
			"all_projects": allProjectsProp(),
			"limit":        intProp("Maximum events to return (1-200, default 50).", intPtr(1), intPtr(200)),
		}),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Project     string `json:"project"`
			CWD         string `json:"cwd"`
			AllProjects bool   `json:"all_projects"`
			Limit       int    `json:"limit"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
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
	})

	// 14. ptm_guide
	s.registerTool(Tool{
		Name:        "ptm_guide",
		Description: "Return the embedded ptm AI agent guide (full manual or a focused section).",
		InputSchema: objSchema(map[string]any{
			"topic": strProp("Optional topic.", docs.GuideTopics...),
		}),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Topic string `json:"topic"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		content, ok := docs.SelectGuideTopic(in.Topic)
		if !ok {
			return nil, model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("unknown guide topic %q", in.Topic),
				fmt.Sprintf("Valid topics: %s.", strings.Join(docs.GuideTopics, ", ")),
			)
		}
		return map[string]any{
			"topic":   strings.TrimSpace(in.Topic),
			"content": content,
		}, nil
	})
}

func (s *Server) registerProjectTools() {
	// 15. ptm_project_list
	s.registerTool(Tool{
		Name:        "ptm_project_list",
		Description: "List registered projects with task health counters.",
		InputSchema: objSchema(map[string]any{
			"include_archived": boolProp("Include archived projects."),
		}),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			IncludeArchived bool `json:"include_archived"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		projs, err := s.store.ListProjects(ctx, in.IncludeArchived)
		if err != nil {
			return nil, err
		}
		if projs == nil {
			projs = []model.ProjectSummary{}
		}
		return projs, nil
	})

	// 16. ptm_project_create
	s.registerTool(Tool{
		Name:        "ptm_project_create",
		Description: "Register a new project with a unique uppercase key and optional root_path for cwd auto-detection.",
		InputSchema: objSchema(map[string]any{
			"key":         strProp("Short uppercase project key (2-10 alphanumeric chars, e.g. LOW)."),
			"name":        strProp("Human-readable project name."),
			"slug":        strProp("Optional URL/CLI slug (derived from name if omitted)."),
			"description": strProp("Optional project description."),
			"root_path":   strProp("Optional filesystem root directory for cwd project detection."),
		}, "key", "name"),
		Annotations: writeHints(false),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Key         string `json:"key"`
			Name        string `json:"name"`
			Slug        string `json:"slug"`
			Description string `json:"description"`
			RootPath    string `json:"root_path"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.CreateProject(ctx, store.CreateProjectInput{
			Key:         in.Key,
			Name:        in.Name,
			Slug:        in.Slug,
			Description: in.Description,
			RootPath:    in.RootPath,
			ActorRole:   s.opts.ActorRole,
			ActorName:   s.opts.ActorName,
		})
	})

	// 17. ptm_project_update
	s.registerTool(Tool{
		Name:        "ptm_project_update",
		Description: "Update mutable metadata or archive status on an existing project.",
		InputSchema: objSchema(map[string]any{
			"project":     strProp("Target project key or slug."),
			"name":        strProp("New project name."),
			"slug":        strProp("New project slug."),
			"description": strProp("New project description."),
			"root_path":   strProp("New root path (pass empty string to clear)."),
			"archived":    boolProp("Set archived status."),
		}, "project"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Project     string  `json:"project"`
			Name        *string `json:"name"`
			Slug        *string `json:"slug"`
			Description *string `json:"description"`
			RootPath    *string `json:"root_path"`
			Archived    *bool   `json:"archived"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Project) == "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "project is required", "Pass the project key or slug.")
		}
		return s.store.UpdateProject(ctx, in.Project, store.UpdateProjectInput{
			Name:        in.Name,
			Slug:        in.Slug,
			Description: in.Description,
			RootPath:    in.RootPath,
			Archived:    in.Archived,
			ActorRole:   s.opts.ActorRole,
			ActorName:   s.opts.ActorName,
		})
	})
}

func (s *Server) registerTaskMutationTools() {
	// 18. ptm_add
	s.registerTool(Tool{
		Name:        "ptm_add",
		Description: "Create a new atomic task (or composite parent / user decision).",
		InputSchema: objSchema(map[string]any{
			"title":               strProp("Imperative task title."),
			"project":             projectProp(),
			"cwd":                 cwdProp(),
			"parent":              strProp("Optional parent task key (makes this a subtask)."),
			"description":         strProp("Detailed Markdown description."),
			"acceptance_criteria": strProp("Verification criteria / test command proving completion."),
			"kind":                strProp("Task kind (default 'task').", kindEnums...),
			"owner_role":          strProp("Owner role (default 'agent').", ownerEnums...),
			"priority":            intProp("Priority: 0 (critical), 1 (high), 2 (medium, default), 3 (low).", intPtr(0), intPtr(3)),
			"difficulty":          strProp("Estimated difficulty.", diffEnums...),
			"file_refs":           strArrayProp("Relevant file/symbol pointers."),
			"tags":                strArrayProp("Tags to attach."),
			"depends_on":          strArrayProp("Blocking prerequisite task keys."),
		}, "title"),
		Annotations: writeHints(false),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Title              string   `json:"title"`
			Project            string   `json:"project"`
			CWD                string   `json:"cwd"`
			Parent             string   `json:"parent"`
			Description        string   `json:"description"`
			AcceptanceCriteria string   `json:"acceptance_criteria"`
			Kind               string   `json:"kind"`
			OwnerRole          string   `json:"owner_role"`
			Priority           *int     `json:"priority"`
			Difficulty         string   `json:"difficulty"`
			FileRefs           []string `json:"file_refs"`
			Tags               []string `json:"tags"`
			DependsOn          []string `json:"depends_on"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
		if projKey == "" && strings.TrimSpace(in.Parent) == "" {
			var err error
			projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
		}
		var prioPtr *model.Priority
		if in.Priority != nil {
			p := model.Priority(*in.Priority)
			prioPtr = &p
		}
		diff, err := model.NormalizeDifficulty(in.Difficulty)
		if err != nil {
			return nil, err
		}
		return s.store.CreateTask(ctx, store.CreateTaskInput{
			ProjectKey:         projKey,
			ParentRef:          in.Parent,
			Title:              in.Title,
			Description:        in.Description,
			AcceptanceCriteria: in.AcceptanceCriteria,
			Kind:               model.Kind(in.Kind),
			OwnerRole:          model.OwnerRole(in.OwnerRole),
			Priority:           prioPtr,
			Difficulty:         diff,
			FileRefs:           in.FileRefs,
			Tags:               in.Tags,
			DependsOn:          in.DependsOn,
			ActorRole:          s.opts.ActorRole,
			ActorName:          s.opts.ActorName,
		})
	})

	// 19. ptm_update
	s.registerTool(Tool{
		Name:        "ptm_update",
		Description: "Update mutable fields on a task (optionally clearing needs_update or enforcing expected_version).",
		InputSchema: objSchema(map[string]any{
			"task":                strProp("Task key (e.g. LOW-42) or bare number when project/cwd is active."),
			"project":             projectProp(),
			"cwd":                 cwdProp(),
			"title":               strProp("New task title."),
			"description":         strProp("New description."),
			"acceptance_criteria": strProp("New acceptance criteria."),
			"kind":                strProp("New task kind.", kindEnums...),
			"owner_role":          strProp("New owner role (guarded on for:user tasks when acting as agent).", ownerEnums...),
			"priority":            intProp("New priority (0-3).", intPtr(0), intPtr(3)),
			"difficulty":          strProp("New difficulty ('none' clears difficulty).", diffFilterEnums...),
			"file_refs":           strArrayProp("Replace file references."),
			"tags":                strArrayProp("Replace tags."),
			"resolution":          strProp("Update resolution text."),
			"clear_update":        boolProp("Atomically clear needs_update flag on this task."),
			"expected_version":    intProp("Optimistic concurrency version check.", intPtr(1), nil),
		}, "task"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task               string    `json:"task"`
			Project            string    `json:"project"`
			CWD                string    `json:"cwd"`
			Title              *string   `json:"title"`
			Description        *string   `json:"description"`
			AcceptanceCriteria *string   `json:"acceptance_criteria"`
			Kind               *string   `json:"kind"`
			OwnerRole          *string   `json:"owner_role"`
			Priority           *int      `json:"priority"`
			Difficulty         *string   `json:"difficulty"`
			FileRefs           *[]string `json:"file_refs"`
			Tags               *[]string `json:"tags"`
			Resolution         *string   `json:"resolution"`
			ClearUpdate        bool      `json:"clear_update"`
			ExpectedVersion    *int64    `json:"expected_version"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		upd := store.UpdateTaskInput{
			Title:              in.Title,
			Description:        in.Description,
			AcceptanceCriteria: in.AcceptanceCriteria,
			FileRefs:           in.FileRefs,
			Tags:               in.Tags,
			Resolution:         in.Resolution,
			ClearUpdate:        in.ClearUpdate,
			ExpectedVersion:    in.ExpectedVersion,
			ActorRole:          s.opts.ActorRole,
			ActorName:          s.opts.ActorName,
		}
		if in.Kind != nil {
			k := model.Kind(*in.Kind)
			upd.Kind = &k
		}
		if in.OwnerRole != nil {
			o := model.OwnerRole(*in.OwnerRole)
			upd.OwnerRole = &o
		}
		if in.Priority != nil {
			p := model.Priority(*in.Priority)
			upd.Priority = &p
		}
		if in.Difficulty != nil {
			d, err := model.NormalizeDifficulty(*in.Difficulty)
			if err != nil {
				return nil, err
			}
			upd.Difficulty = &d
		}
		return s.store.UpdateTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, upd)
	})

	// 20. ptm_move
	s.registerTool(Tool{
		Name:        "ptm_move",
		Description: "Reparent a task under a new parent or promote it to top-level (parent='none').",
		InputSchema: objSchema(map[string]any{
			"task":    strProp("Task key to move."),
			"parent":  strProp("Target parent task key, or 'none' to promote to top-level."),
			"project": projectProp(),
			"cwd":     cwdProp(),
		}, "task", "parent"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task    string `json:"task"`
			Parent  string `json:"parent"`
			Project string `json:"project"`
			CWD     string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Parent) == "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "parent is required", "Pass a parent task key or 'none' for top-level.")
		}
		return s.store.MoveTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Parent, s.opts.ActorRole, s.opts.ActorName)
	})

	// 21. ptm_split
	s.registerTool(Tool{
		Name:        "ptm_split",
		Description: "Decompose a task into 2 or more atomic child subtasks (optionally chained sequentially).",
		InputSchema: objSchema(map[string]any{
			"task":       strProp("Parent task key to split."),
			"subtasks":   strArrayProp("List of at least 2 subtask titles."),
			"chain":      boolProp("Chain created subtasks sequentially via depends_on."),
			"owner_role": strProp("Override owner role for created subtasks.", ownerEnums...),
			"project":    projectProp(),
			"cwd":        cwdProp(),
		}, "task", "subtasks"),
		Annotations: writeHints(false),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task      string   `json:"task"`
			Subtasks  []string `json:"subtasks"`
			Chain     bool     `json:"chain"`
			OwnerRole *string  `json:"owner_role"`
			Project   string   `json:"project"`
			CWD       string   `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		var ownerPtr *model.OwnerRole
		if in.OwnerRole != nil {
			o := model.OwnerRole(*in.OwnerRole)
			ownerPtr = &o
		}
		children, err := s.store.SplitTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Subtasks, in.Chain, ownerPtr, s.opts.ActorRole, s.opts.ActorName)
		if err != nil {
			return nil, err
		}
		return nonNilTasks(children), nil
	})

	// 22. ptm_start
	s.registerTool(Tool{
		Name:        "ptm_start",
		Description: "Mark a ready leaf task as in_progress (enforces composite, blocked, for:user, and needs_update guardrails).",
		InputSchema: objSchema(map[string]any{
			"task":      strProp("Task key to start."),
			"ack_stale": boolProp("Allow starting even if marked needs_update."),
			"project":   projectProp(),
			"cwd":       cwdProp(),
		}, "task"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task     string `json:"task"`
			AckStale bool   `json:"ack_stale"`
			Project  string `json:"project"`
			CWD      string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.StartTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.AckStale, s.opts.ActorRole, s.opts.ActorName)
	})

	// 23. ptm_done
	s.registerTool(Tool{
		Name:        "ptm_done",
		Description: "Mark a task complete, auto-complete eligible parents, and report newly unblocked tasks.",
		InputSchema: objSchema(map[string]any{
			"task":              strProp("Task key to complete."),
			"resolution":        strProp("Summary of implementation, outcome, or decision."),
			"by_user":           boolProp("Confirm completion as provided by the human user (for for:user tasks)."),
			"complete_children": boolProp("Also mark all open descendant subtasks done."),
			"ack_stale":         boolProp("Allow completing even if marked needs_update."),
			"project":           projectProp(),
			"cwd":               cwdProp(),
		}, "task"),
		Annotations: writeHints(false),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task             string `json:"task"`
			Resolution       string `json:"resolution"`
			ByUser           bool   `json:"by_user"`
			CompleteChildren bool   `json:"complete_children"`
			AckStale         bool   `json:"ack_stale"`
			Project          string `json:"project"`
			CWD              string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.CompleteTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Resolution, in.ByUser, in.CompleteChildren, in.AckStale, s.opts.ActorRole, s.opts.ActorName)
	})

	// 24. ptm_resolve
	s.registerTool(Tool{
		Name:        "ptm_resolve",
		Description: "Record the user's answer or completion for a decision/user task and report newly unblocked tasks.",
		InputSchema: objSchema(map[string]any{
			"task":       strProp("Task key to resolve."),
			"resolution": strProp("Recorded user decision, answer, or outcome (required)."),
			"by_user":    boolProp("Confirm the answer was provided by the human user (required for for:user tasks unless server actor is user)."),
			"ack_stale":  boolProp("Allow resolving even if marked needs_update."),
			"project":    projectProp(),
			"cwd":        cwdProp(),
		}, "task", "resolution"),
		Annotations: writeHints(false),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task       string `json:"task"`
			Resolution string `json:"resolution"`
			ByUser     bool   `json:"by_user"`
			AckStale   bool   `json:"ack_stale"`
			Project    string `json:"project"`
			CWD        string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Resolution) == "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "resolution is required", "Pass resolution with the user's decision or outcome.")
		}
		return s.store.CompleteTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Resolution, in.ByUser, false, in.AckStale, s.opts.ActorRole, s.opts.ActorName)
	})

	// 25. ptm_block
	s.registerTool(Tool{
		Name:        "ptm_block",
		Description: "Mark a task externally blocked with a reason.",
		InputSchema: objSchema(map[string]any{
			"task":    strProp("Task key to block."),
			"reason":  strProp("Reason for external blocker (required)."),
			"project": projectProp(),
			"cwd":     cwdProp(),
		}, "task", "reason"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task    string `json:"task"`
			Reason  string `json:"reason"`
			Project string `json:"project"`
			CWD     string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.BlockTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Reason, s.opts.ActorRole, s.opts.ActorName)
	})

	// 26. ptm_unblock
	s.registerTool(Tool{
		Name:        "ptm_unblock",
		Description: "Clear an external block on a task.",
		InputSchema: objSchema(map[string]any{
			"task":    strProp("Task key to unblock."),
			"project": projectProp(),
			"cwd":     cwdProp(),
		}, "task"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task    string `json:"task"`
			Project string `json:"project"`
			CWD     string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.UnblockTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, s.opts.ActorRole, s.opts.ActorName)
	})

	// 27. ptm_cancel
	s.registerTool(Tool{
		Name:        "ptm_cancel",
		Description: "Cancel a task (and its open subtasks) and surface any impacted downstream dependents.",
		InputSchema: objSchema(map[string]any{
			"task":            strProp("Task key to cancel."),
			"reason":          strProp("Optional cancellation reason."),
			"flag_dependents": boolProp("Mark downstream dependents as needs_update."),
			"project":         projectProp(),
			"cwd":             cwdProp(),
		}, "task"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task           string `json:"task"`
			Reason         string `json:"reason"`
			FlagDependents bool   `json:"flag_dependents"`
			Project        string `json:"project"`
			CWD            string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		t, impacted, err := s.store.CancelTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Reason, in.FlagDependents, s.opts.ActorRole, s.opts.ActorName)
		if err != nil {
			return nil, err
		}
		var warnings []string
		if len(impacted) > 0 && !in.FlagDependents {
			keys := make([]string, 0, len(impacted))
			for _, imp := range impacted {
				keys = append(keys, imp.Key)
			}
			warnings = append(warnings, fmt.Sprintf("Downstream tasks depend on cancelled %s: %s", t.Key, strings.Join(keys, ", ")))
		}
		return struct {
			Task               model.Task      `json:"task"`
			ImpactedDependents []model.TaskRef `json:"impacted_dependents"`
			Warnings           []string        `json:"warnings,omitempty"`
		}{
			Task:               t,
			ImpactedDependents: nonNilTaskRefs(impacted),
			Warnings:           warnings,
		}, nil
	})

	// 28. ptm_reopen
	s.registerTool(Tool{
		Name:        "ptm_reopen",
		Description: "Reopen a done or cancelled task back to todo.",
		InputSchema: objSchema(map[string]any{
			"task":    strProp("Task key to reopen."),
			"project": projectProp(),
			"cwd":     cwdProp(),
		}, "task"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task    string `json:"task"`
			Project string `json:"project"`
			CWD     string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.ReopenTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, s.opts.ActorRole, s.opts.ActorName)
	})

	// 29. ptm_delete
	s.registerTool(Tool{
		Name:        "ptm_delete",
		Description: "Permanently delete a task (and optionally its subtree with cascade=true).",
		InputSchema: objSchema(map[string]any{
			"task":    strProp("Task key to delete."),
			"cascade": boolProp("Delete task along with all child subtasks."),
			"project": projectProp(),
			"cwd":     cwdProp(),
		}, "task"),
		Annotations: destructiveHints(false),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task    string `json:"task"`
			Cascade bool   `json:"cascade"`
			Project string `json:"project"`
			CWD     string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		deletedKey, impacted, err := s.store.DeleteTask(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Cascade, s.opts.ActorRole, s.opts.ActorName)
		if err != nil {
			return nil, err
		}
		var warnings []string
		if len(impacted) > 0 {
			keys := make([]string, 0, len(impacted))
			for _, imp := range impacted {
				keys = append(keys, imp.Key)
			}
			warnings = append(warnings, fmt.Sprintf("These tasks depended on %s and lost that dependency (they may now be ready): %s", deletedKey, strings.Join(keys, ", ")))
		}
		return struct {
			Deleted            string          `json:"deleted"`
			ImpactedDependents []model.TaskRef `json:"impacted_dependents"`
			Warnings           []string        `json:"warnings,omitempty"`
		}{
			Deleted:            deletedKey,
			ImpactedDependents: nonNilTaskRefs(impacted),
			Warnings:           warnings,
		}, nil
	})

	// 30. ptm_comment
	s.registerTool(Tool{
		Name:        "ptm_comment",
		Description: "Append a comment to a task.",
		InputSchema: objSchema(map[string]any{
			"task":    strProp("Task key to comment on."),
			"body":    strProp("Comment text (non-empty)."),
			"project": projectProp(),
			"cwd":     cwdProp(),
		}, "task", "body"),
		Annotations: writeHints(false),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task    string `json:"task"`
			Body    string `json:"body"`
			Project string `json:"project"`
			CWD     string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.AddComment(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Body, s.opts.ActorRole, s.opts.ActorName)
	})
}

func (s *Server) registerRelationAndStaleTools() {
	// 31. ptm_dep_add
	s.registerTool(Tool{
		Name:        "ptm_dep_add",
		Description: "Make task depend on depends_on (blocking dependency with combined parent/child cycle detection).",
		InputSchema: objSchema(map[string]any{
			"task":       strProp("Dependent task key."),
			"depends_on": strProp("Prerequisite task key that must complete first."),
			"project":    projectProp(),
			"cwd":        cwdProp(),
		}, "task", "depends_on"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task      string `json:"task"`
			DependsOn string `json:"depends_on"`
			Project   string `json:"project"`
			CWD       string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		taskKey, depKey, err := s.store.AddDependency(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.DependsOn, s.opts.ActorRole, s.opts.ActorName)
		if err != nil {
			return nil, err
		}
		return map[string]any{"task": taskKey, "depends_on": depKey}, nil
	})

	// 32. ptm_dep_remove
	s.registerTool(Tool{
		Name:        "ptm_dep_remove",
		Description: "Remove a blocking dependency edge between task and depends_on.",
		InputSchema: objSchema(map[string]any{
			"task":       strProp("Dependent task key."),
			"depends_on": strProp("Prerequisite task key to remove."),
			"project":    projectProp(),
			"cwd":        cwdProp(),
		}, "task", "depends_on"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task      string `json:"task"`
			DependsOn string `json:"depends_on"`
			Project   string `json:"project"`
			CWD       string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		taskKey, depKey, err := s.store.RemoveDependency(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.DependsOn, s.opts.ActorRole, s.opts.ActorName)
		if err != nil {
			return nil, err
		}
		return map[string]any{"removed": true, "task": taskKey, "depends_on": depKey}, nil
	})

	// 33. ptm_ref_add
	s.registerTool(Tool{
		Name:        "ptm_ref_add",
		Description: "Link two tasks with a typed non-blocking reference.",
		InputSchema: objSchema(map[string]any{
			"from":          strProp("Source task key."),
			"to":            strProp("Target task key."),
			"relation_type": strProp("Reference type (default 'related').", relEnums...),
			"note":          strProp("Optional note describing the link."),
			"project":       projectProp(),
			"cwd":           cwdProp(),
		}, "from", "to"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			From         string `json:"from"`
			To           string `json:"to"`
			RelationType string `json:"relation_type"`
			Note         string `json:"note"`
			Project      string `json:"project"`
			CWD          string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		rt := model.RelationType(strings.TrimSpace(in.RelationType))
		if rt == "" {
			rt = model.RelRelated
		}
		fromKey, toKey, normType, err := s.store.AddReference(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.From, in.To, rt, in.Note, s.opts.ActorRole, s.opts.ActorName)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"from":          fromKey,
			"to":            toKey,
			"relation_type": normType,
			"note":          in.Note,
		}, nil
	})

	// 34. ptm_ref_remove
	s.registerTool(Tool{
		Name:        "ptm_ref_remove",
		Description: "Remove a non-blocking reference between two tasks.",
		InputSchema: objSchema(map[string]any{
			"from":          strProp("Source task key."),
			"to":            strProp("Target task key."),
			"relation_type": strProp("Specific relation type to remove (all if omitted).", relEnums...),
			"project":       projectProp(),
			"cwd":           cwdProp(),
		}, "from", "to"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			From         string `json:"from"`
			To           string `json:"to"`
			RelationType string `json:"relation_type"`
			Project      string `json:"project"`
			CWD          string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		fromKey, toKey, err := s.store.RemoveReference(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.From, in.To, model.RelationType(in.RelationType), s.opts.ActorRole, s.opts.ActorName)
		if err != nil {
			return nil, err
		}
		return map[string]any{"removed": true, "from": fromKey, "to": toKey}, nil
	})

	// 35. ptm_flag_update
	s.registerTool(Tool{
		Name:        "ptm_flag_update",
		Description: "Flag a task and all its non-terminal descendants recursively as needs_update when code changes invalidate planned work.",
		InputSchema: objSchema(map[string]any{
			"task":               strProp("Root task key to flag."),
			"reason":             strProp("Explanation of what code change invalidated this task subtree (required)."),
			"include_done":       boolProp("Also flag already-completed descendants."),
			"cascade_dependents": boolProp("Also flag transitive downstream dependents."),
			"project":            projectProp(),
			"cwd":                cwdProp(),
		}, "task", "reason"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task              string `json:"task"`
			Reason            string `json:"reason"`
			IncludeDone       bool   `json:"include_done"`
			CascadeDependents bool   `json:"cascade_dependents"`
			Project           string `json:"project"`
			CWD               string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.FlagNeedsUpdate(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Reason, in.IncludeDone, in.CascadeDependents, s.opts.ActorRole, s.opts.ActorName)
	})

	// 36. ptm_clear_update
	s.registerTool(Tool{
		Name:        "ptm_clear_update",
		Description: "Clear the needs_update flag on a task (and optionally recursively on descendants originating from it).",
		InputSchema: objSchema(map[string]any{
			"task":      strProp("Task key to clear."),
			"recursive": boolProp("Also clear descendants whose flag originated from this task."),
			"force_all": boolProp("With recursive=true, clear all descendant flags regardless of origin."),
			"note":      strProp("Optional note explaining the spec update."),
			"project":   projectProp(),
			"cwd":       cwdProp(),
		}, "task"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task     string `json:"task"`
			Recursive bool  `json:"recursive"`
			ForceAll bool   `json:"force_all"`
			Note     string `json:"note"`
			Project  string `json:"project"`
			CWD      string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.ClearNeedsUpdate(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Recursive, in.ForceAll, in.Note, s.opts.ActorRole, s.opts.ActorName)
	})
}
