package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"ptm/docs"
	"ptm/internal/model"
	"ptm/internal/store"
)

// argMap decodes tool arguments into raw fields, rejecting keys the tool's schema does not declare.
func argMap(raw json.RawMessage, def Tool) (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid tool arguments: %v", err),
				"Pass a single JSON object matching inputSchema.")
		}
	}
	props, _ := def.InputSchema["properties"].(map[string]any)
	var unknown []string
	for k := range m {
		if _, ok := props[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, model.NewAppError(model.ErrCodeValidation,
			fmt.Sprintf("invalid tool arguments: unknown field(s) %s for %s", strings.Join(unknown, ", "), def.Name),
			"Check parameter names against the tool's inputSchema (ptm_guide topic reference lists them all).")
	}
	return m, nil
}

func rawString(m map[string]json.RawMessage, key string) string {
	var v string
	if raw, ok := m[key]; ok {
		_ = json.Unmarshal(raw, &v)
	}
	return strings.TrimSpace(v)
}

func rawBool(m map[string]json.RawMessage, key string) bool {
	var v bool
	if raw, ok := m[key]; ok {
		_ = json.Unmarshal(raw, &v)
	}
	return v
}

func (c *toolCatalog) addCoreReadTools() {
	c.addNextTool()
	c.addShowTool()
	c.addFindTool()
	c.addAuditTool()
	c.addProjectTool()
	c.addGuideTool()
}

// addNextTool adds ptm_next.
func (c *toolCatalog) addNextTool() {
	// ptm_next: orientation.
	nextDef := Tool{
		Name:        "ptm_next",
		Description: "Start every session here: project summary, pinned notes, decisions waiting on the user (blocking_user, pending_tier_changes), stale and in-progress tasks, and the top ready tasks. section:\"user\" gives the full user queue.",
		InputSchema: objSchema(map[string]any{
			"project":       projectProp(),
			"cwd":           cwdProp(),
			"all_projects":  allProjectsProp(),
			"section":       strProp("\"user\": the full user queue.", "user"),
			"limit":         intProp("Maximum tasks per section (default 10).", intPtr(1), intPtr(200)),
			"compact":       boolProp("Compact tasks, without the descriptions of user decisions (default true)."),
			"include_notes": boolProp("Include pinned notes (default true). Pass false once you have read them."),
		}),
		Annotations: roHints(),
	}
	c.add(nextDef, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			scopeArgs
			Section      string `json:"section"`
			Limit        int    `json:"limit"`
			Compact      *bool  `json:"compact"`
			IncludeNotes *bool  `json:"include_notes"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		switch section := strings.TrimSpace(in.Section); section {
		case "":
		case "user":
			return s.userQueue(ctx, in.scopeArgs)
		default:
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid section %q", section), "Use user, or leave section out for the overview.")
		}
		report, err := s.nextReport(ctx, in.scopeArgs, in.Limit)
		if err != nil {
			return nil, err
		}
		if in.IncludeNotes != nil && !*in.IncludeNotes {
			report.Notes = nil
		} else {
			s.noteSeer(ctx).markShown(report.Notes)
		}
		compact := in.Compact == nil || *in.Compact
		if !in.AllProjects {
			var team *nextTeam
			if project := s.resolveProjectOptional(ctx, in.Project, in.CWD); project != "" {
				if team, err = s.teamForNext(ctx, project, report.ReadyAgent); err != nil {
					return nil, err
				}
				report.ReadyAgent = team.freeFirst(report.ReadyAgent)
			}
			return s.addLinkNotice(ctx, shapeNext(report, team, compact)), nil
		}
		projects, err := s.projectStatus(ctx, scopeArgs{AllProjects: true})
		if err != nil {
			return nil, err
		}
		return s.addLinkNotice(ctx, map[string]any{"projects": projects, "next": shapeNext(report, nil, compact)}), nil
	})
}

// addShowTool adds ptm_show.
func (c *toolCatalog) addShowTool() {
	// ptm_show: one task, brief or full.
	showDef := Tool{
		Name:        "ptm_show",
		Description: "Show one task. detail: brief (default: children, dependencies, references, comments), full (adds ancestors, prerequisite resolutions, relevant notes, why blocked) or compact (full, token-budgeted). deps:\"up\"|\"down\" adds the dependency tree.",
		InputSchema: objSchema(map[string]any{
			"task":          strProp("Task key (e.g. LOW-42)."),
			"detail":        strProp("Default brief.", "brief", "full", "compact"),
			"deps":          strProp("Optional dependency tree: up (prerequisites) or down (dependents).", "up", "down"),
			"include_notes": boolProp("detail full or compact: notes in full (default true). Pass false, for titles only, once you have read them."),
			"project":       projectProp(),
			"cwd":           cwdProp(),
		}, "task"),
		Annotations: roHints(),
	}
	c.add(showDef, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			taskArgs
			Detail       string  `json:"detail"`
			Deps         *string `json:"deps"`
			IncludeNotes *bool   `json:"include_notes"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		detail := strings.TrimSpace(in.Detail)
		includeNotes := in.IncludeNotes == nil || *in.IncludeNotes
		var out map[string]any
		switch detail {
		case "full", "compact":
			d, err := s.taskContext(ctx, in.taskArgs)
			if err != nil {
				return nil, err
			}
			if detail == "compact" {
				out = map[string]any{"context": compactContext(d, includeNotes, s.noteSeer(ctx))}
			} else {
				out = map[string]any{"context": shapeContext(d, includeNotes, s.noteSeer(ctx))}
			}
			switch d.Task.EffectiveState {
			case model.EffectiveReady, model.EffectiveInProgress, model.EffectiveDone, model.EffectiveCancelled, model.EffectiveComposite:
			default:
				why, err := s.whyBlocked(ctx, in.taskArgs)
				if err != nil {
					return nil, err
				}
				out["why_blocked"] = why
			}
		case "", "brief":
			task, err := s.taskDetail(ctx, in.taskArgs)
			if err != nil {
				return nil, err
			}
			if in.Deps == nil {
				return shapeBriefTask(task), nil
			}
			out = map[string]any{"task": shapeBriefTask(task)}
		default:
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid detail %q", detail), "Use brief, full or compact.")
		}
		if in.Deps != nil {
			tree, err := s.depTree(ctx, in.taskArgs, *in.Deps)
			if err != nil {
				return nil, err
			}
			out["dep_tree"] = tree
		}
		return out, nil
	})
}

// addFindTool adds ptm_find.
func (c *toolCatalog) addFindTool() {
	// ptm_find: list, ready, search, tree, stale.
	findDef := Tool{
		Name:        "ptm_find",
		Description: "Find tasks: query (full-text search), ready, stale, view:\"tree\", else a filtered list. Compact and paged.",
		InputSchema: objSchema(map[string]any{
			"project":           projectProp(),
			"cwd":               cwdProp(),
			"all_projects":      allProjectsProp(),
			"query":             strProp("Search text."),
			"match":             strProp("How query matches (default word).", "word", "prefix", "substring"),
			"ready":             boolProp("Only ready, unblocked leaf tasks, ordered by how much they unblock."),
			"stale":             boolProp("Only needs_update tasks, grouped by the task the staleness came from."),
			"view":              strProp("list (default) or tree.", "list", "tree"),
			"parent":            strProp("Only tasks directly under this task (list), everything under it (ready, tree)."),
			"status":            strProp("Filter by status.", "todo", "in_progress", "blocked", "done", "cancelled"),
			"owner_role":        strProp("Filter by owner.", "agent", "user"),
			"kind":              strProp("Filter by kind.", "task", "decision", "question", "bug", "chore", "epic"),
			"priority":          intProp("Filter by priority (0=critical … 3=low).", intPtr(0), intPtr(3)),
			"difficulty":        strProp("Filter by difficulty ('none' = unset).", "trivial", "easy", "medium", "hard", "expert", "none"),
			"tag":               strProp("Filter by tag."),
			"leaves_only":       boolProp("Only leaf tasks."),
			"top_level":         boolProp("Only tasks without a parent."),
			"blocked_only":      boolProp("Only blocked tasks."),
			"include_rolled_up": boolProp("Include subtasks that were rolled up into a parent."),
			"max_depth":         intProp("Tree depth (view tree).", intPtr(0), nil),
			"limit":             limitProp(50, 1000),
			"offset":            offsetProp(),
			"fields":            fieldsProp(),
			"compact":           compactProp(),
		}),
		Annotations: roHints(),
	}
	c.add(findDef, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			scopeArgs
			Query           string   `json:"query"`
			Match           string   `json:"match"`
			Ready           bool     `json:"ready"`
			Stale           bool     `json:"stale"`
			View            string   `json:"view"`
			Parent          string   `json:"parent"`
			Status          *string  `json:"status"`
			OwnerRole       *string  `json:"owner_role"`
			Kind            *string  `json:"kind"`
			Priority        *int     `json:"priority"`
			Difficulty      *string  `json:"difficulty"`
			Tag             string   `json:"tag"`
			LeavesOnly      bool     `json:"leaves_only"`
			TopLevel        bool     `json:"top_level"`
			BlockedOnly     bool     `json:"blocked_only"`
			IncludeRolledUp bool     `json:"include_rolled_up"`
			MaxDepth        *int     `json:"max_depth"`
			Limit           int      `json:"limit"`
			Offset          int      `json:"offset"`
			Fields          []string `json:"fields"`
			Compact         *bool    `json:"compact"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		query, view := strings.TrimSpace(in.Query), strings.TrimSpace(in.View)
		if view != "" && view != "list" && view != "tree" {
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid view %q", view), "Use list or tree.")
		}
		tree := view == "tree"
		modes := 0
		for _, set := range []bool{query != "", in.Ready, in.Stale, tree} {
			if set {
				modes++
			}
		}
		if modes > 1 {
			return nil, model.NewAppError(model.ErrCodeValidation, "query, ready, stale and view:\"tree\" are separate modes",
				"Pick one; combine the other filters with a plain list instead.")
		}
		if in.AllProjects {
			_, _ = s.store.EvaluateWaits(ctx, "", true)
		} else if projKey, err := s.resolveProjectRequired(ctx, in.Project, in.CWD); err == nil {
			_, _ = s.store.EvaluateWaits(ctx, projKey, false)
		}
		switch {
		case tree:
			return s.taskTree(ctx, treeArgs{Project: in.Project, CWD: in.CWD, Root: in.Parent, MaxDepth: in.MaxDepth,
				Status: in.Status, IncludeRolledUp: in.IncludeRolledUp, Compact: in.Compact})
		case in.Stale:
			return s.staleTasks(ctx, staleArgs{Project: in.Project, CWD: in.CWD, AllProjects: in.AllProjects, Compact: in.Compact})
		case query != "":
			return s.searchTasks(ctx, searchArgs{Project: in.Project, CWD: in.CWD, AllProjects: in.AllProjects, Query: in.Query,
				Match: in.Match, Limit: in.Limit, Offset: in.Offset, Fields: in.Fields, Compact: in.Compact})
		case in.Ready:
			return s.readyTasks(ctx, readyArgs{Project: in.Project, CWD: in.CWD, AllProjects: in.AllProjects,
				OwnerRole: deref(in.OwnerRole), Difficulty: deref(in.Difficulty), Under: in.Parent,
				Limit: in.Limit, Offset: in.Offset, Fields: in.Fields, Compact: in.Compact})
		default:
			return s.listTasks(ctx, listArgs{Project: in.Project, CWD: in.CWD, AllProjects: in.AllProjects, Parent: in.Parent,
				Status: in.Status, OwnerRole: in.OwnerRole, Kind: in.Kind, Priority: in.Priority, Difficulty: in.Difficulty,
				Tag: in.Tag, LeavesOnly: in.LeavesOnly, TopLevel: in.TopLevel, BlockedOnly: in.BlockedOnly,
				IncludeRolledUp: in.IncludeRolledUp, Limit: in.Limit, Offset: in.Offset, Fields: in.Fields, Compact: in.Compact})
		}
	})
}

// addAuditTool adds ptm_audit.
func (c *toolCatalog) addAuditTool() {
	// ptm_audit: lint and activity.
	auditDef := Tool{
		Name:        "ptm_audit",
		Description: "Check the plan's health. include: lint (default; oversized, stale or wrongly blocked tasks), activity (audit log), efficiency (verify rate, retries, escalations, tokens by difficulty and model), cost (tokens and cost per model and effort, expense tiers).",
		InputSchema: objSchema(map[string]any{
			"project":      projectProp(),
			"cwd":          cwdProp(),
			"all_projects": allProjectsProp(),
			"include": map[string]any{
				"type":        "array",
				"description": "Sections to return.",
				"items":       map[string]any{"type": "string", "enum": []string{"lint", "activity", "efficiency", "cost"}},
			},
			"limit": intProp("Activity events to return (1-200, default 50).", intPtr(1), intPtr(200)),
		}),
		Annotations: roHints(),
	}
	c.add(auditDef, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			scopeArgs
			Include json.RawMessage `json:"include"`
			Limit   int             `json:"limit"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		var include []string
		if len(in.Include) > 0 {
			if err := json.Unmarshal(in.Include, &include); err != nil {
				return nil, model.NewAppError(model.ErrCodeValidation, "include must be a list of strings", "")
			}
		}
		var err error
		if len(include) == 0 {
			include = []string{"lint"}
		}
		out := map[string]any{}
		for _, sec := range include {
			switch sec {
			case "lint":
				v, err := s.lintReport(ctx, lintArgs{Project: in.Project, CWD: in.CWD, AllProjects: in.AllProjects})
				if err != nil {
					return nil, err
				}
				out["lint"] = v
			case "activity":
				v, err := s.activityLog(ctx, activityArgs{Project: in.Project, CWD: in.CWD, AllProjects: in.AllProjects, Limit: in.Limit})
				if err != nil {
					return nil, err
				}
				out["activity"] = v
			case "efficiency", "cost":
				projKey := ""
				all := in.AllProjects
				if !all {
					if projKey, err = s.resolveProjectRequired(ctx, in.Project, in.CWD); err != nil {
						return nil, err
					}
				}
				var v any
				if sec == "cost" {
					v, err = s.store.CostReport(ctx, projKey, all)
				} else {
					v, err = s.store.EfficiencyReport(ctx, projKey, all)
				}
				if err != nil {
					return nil, err
				}
				out[sec] = v
			default:
				return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown include %q", sec), "Use lint, activity, efficiency and/or cost.")
			}
		}
		return out, nil
	})
}

// addProjectTool adds ptm_project.
func (c *toolCatalog) addProjectTool() {
	// ptm_project: list, create, update.
	projectDef := Tool{
		Name:        "ptm_project",
		Description: "Manage projects: list (default), create (key, name), update (project), rename (project, key), merge (project, into), reset (drop tasks and notes), delete, removals (who deleted what). reset and delete only report until confirm is the project key; only if the user asked.",
		InputSchema: objSchema(map[string]any{
			"action":           strProp("Default list.", "list", "create", "update", "rename", "merge", "reset", "delete", "removals"),
			"by_user":          boolProp("With reset, delete or archived: the user told you to."),
			"renumber":         boolProp("With rename: number the tasks from 1 without gaps."),
			"into":             strProp("merge: destination key."),
			"confirm":          strProp("With reset or delete: the project key."),
			"project":          strProp("Project key or slug."),
			"key":              strProp("New key, for create and rename: 2-10 uppercase letters/digits starting with a letter (e.g. LOWTEMP)."),
			"name":             strProp("Name."),
			"slug":             strProp("URL-safe slug."),
			"description":      strProp("Description."),
			"root_path":        strProp("Workspace directory (for cwd detection)."),
			"archived":         boolProp("update: archive or unarchive."),
			"include_archived": boolProp("With list: archived too."),
		}),
		Annotations: writeHints(false),
	}
	c.add(projectDef, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Action          string  `json:"action"`
			Renumber        bool    `json:"renumber"`
			Into            string  `json:"into"`
			Confirm         string  `json:"confirm"`
			ByUser          bool    `json:"by_user"`
			Project         string  `json:"project"`
			Key             string  `json:"key"`
			Name            *string `json:"name"`
			Slug            *string `json:"slug"`
			Description     *string `json:"description"`
			RootPath        *string `json:"root_path"`
			Archived        *bool   `json:"archived"`
			IncludeArchived bool    `json:"include_archived"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		switch action := strings.TrimSpace(in.Action); action {
		case "", "list":
			return s.projectList(ctx, projectListArgs{IncludeArchived: in.IncludeArchived})
		case "create":
			return s.projectCreate(ctx, projectCreateArgs{Key: in.Key, Name: deref(in.Name), Slug: deref(in.Slug),
				Description: deref(in.Description), RootPath: deref(in.RootPath)})
		case "update":
			return s.projectUpdate(ctx, projectUpdateArgs{Project: in.Project, Name: in.Name, Slug: in.Slug,
				Description: in.Description, RootPath: in.RootPath, Archived: in.Archived, ByUser: in.ByUser})
		case "removals":
			return s.store.ListProjectRemovals(ctx, 0)
		case "rename", "merge", "reset", "delete":
			return s.projectLifecycle(ctx, projectLifecycleArgs{Action: action, Project: in.Project, Key: in.Key,
				Renumber: in.Renumber, Into: in.Into, Confirm: in.Confirm, ByUser: in.ByUser})
		default:
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown action %q", action), "Use list, create, update, rename, merge, reset, delete or removals.")
		}
	})
}

type projectLifecycleArgs struct {
	Action   string // already trimmed
	Project  string
	Key      string
	Renumber bool
	Into     string
	Confirm  string
	ByUser   bool
}

func (s *Server) projectLifecycle(ctx context.Context, in projectLifecycleArgs) (any, error) {
	if strings.TrimSpace(in.Project) == "" {
		return nil, model.NewAppError(model.ErrCodeValidation, "project is required for "+in.Action, "")
	}
	role, name := s.opts.ActorRole, s.opts.ActorName
	remove := s.store.ResetProject
	switch in.Action {
	case "rename":
		return s.store.RenameProject(ctx, in.Project, in.Key, in.Renumber, role, name)
	case "merge":
		return s.store.MergeProject(ctx, in.Project, in.Into, role, name)
	case "reset":
	case "delete":
		remove = s.store.DeleteProject
	default:
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown action %q", in.Action), "Use rename, merge, reset or delete.")
	}
	preview, err := remove(ctx, in.Project, store.ProjectRemovalOptions{DryRun: true, ByUser: in.ByUser}, role, name)
	if err != nil || in.Confirm == "" {
		return preview, err
	}
	if !strings.EqualFold(strings.TrimSpace(in.Confirm), preview.Key) {
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("confirm must be the project key %s", preview.Key), "")
	}
	return remove(ctx, in.Project, store.ProjectRemovalOptions{ByUser: in.ByUser}, role, name)
}

// addGuideTool adds ptm_guide.
func (c *toolCatalog) addGuideTool() {
	c.add(Tool{
		Name:        "ptm_guide",
		Description: "Return the ptm agent guide: no topic for the short core guide; \"reference\" for fields and error codes; \"setup\" (with project) to set up or refresh ptm in a repository.",
		InputSchema: objSchema(map[string]any{
			"topic":   strProp("Optional topic (default core).", docs.GuideTopics...),
			"project": strProp("With topic setup: the project key to put in AGENTS.md."),
			"cwd":     cwdProp(),
		}),
		Annotations: roHints(),
	}, func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Topic   string `json:"topic"`
			Project string `json:"project"`
			CWD     string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		key := s.resolveProjectOptional(ctx, in.Project, in.CWD)
		if p, err := s.store.GetProject(ctx, key); key != "" && err == nil {
			key = p.Key
		}
		content, ok := s.guideTopic(in.Topic, key)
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
