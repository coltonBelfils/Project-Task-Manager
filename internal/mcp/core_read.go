package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"ptm/internal/model"
)

// coreTools is the listed MCP surface, in display order. Every other registered tool stays
// callable under its old name but is hidden from tools/list (see aliasReplacement).
var coreTools = []string{
	"ptm_next", "ptm_show", "ptm_find", "ptm_add", "ptm_ask", "ptm_start", "ptm_done",
	"ptm_update", "ptm_resolve", "ptm_note", "ptm_delete", "ptm_project", "ptm_audit", "ptm_guide",
	"ptm_team", "ptm_feedback",
}

// aliasReplacement names the core tool that replaces each hidden legacy tool.
var aliasReplacement = map[string]string{
	"ptm_status": "ptm_next", "ptm_user_queue": "ptm_next",
	"ptm_context": "ptm_show", "ptm_why_blocked": "ptm_show", "ptm_dep_tree": "ptm_show",
	"ptm_list": "ptm_find", "ptm_ready": "ptm_find", "ptm_search": "ptm_find", "ptm_tree": "ptm_find", "ptm_stale": "ptm_find",
	"ptm_lint": "ptm_audit", "ptm_activity": "ptm_audit",
	"ptm_project_list": "ptm_project", "ptm_project_create": "ptm_project", "ptm_project_update": "ptm_project",
	"ptm_batch_add": "ptm_add", "ptm_split": "ptm_add",
	"ptm_batch_done":   "ptm_done",
	"ptm_batch_update": "ptm_update", "ptm_move": "ptm_update", "ptm_block": "ptm_update", "ptm_unblock": "ptm_update",
	"ptm_cancel": "ptm_update", "ptm_reopen": "ptm_update", "ptm_dep_add": "ptm_update", "ptm_dep_remove": "ptm_update",
	"ptm_ref_add": "ptm_update", "ptm_ref_remove": "ptm_update", "ptm_flag_update": "ptm_update",
	"ptm_clear_update": "ptm_update", "ptm_comment": "ptm_update",
}

// finalizeToolSurface orders the core tools and hides every other tool as a deprecated alias.
func (s *Server) finalizeToolSurface() {
	rank := make(map[string]int, len(coreTools))
	for i, n := range coreTools {
		rank[n] = i
	}
	s.replacedBy = map[string]string{}
	var listed []Tool
	for _, t := range s.toolList {
		if _, ok := rank[t.Name]; ok {
			listed = append(listed, t)
			continue
		}
		repl := aliasReplacement[t.Name]
		if repl == "" {
			repl = "ptm_guide"
		}
		s.replacedBy[t.Name] = repl
		s.hidden = append(s.hidden, t)
	}
	sort.SliceStable(listed, func(i, j int) bool { return rank[listed[i].Name] < rank[listed[j].Name] })
	s.toolList = listed
}

// trimNestedSchemas drops descriptions below the top-level parameters of the listed tools.
// Batch items, telemetry and the like repeat fields already described (or named plainly
// enough), and every session pays for each copy. tmp_id keeps its text: it exists only there.
func (s *Server) trimNestedSchemas() {
	var strip func(v any) any
	strip = func(v any) any {
		m, ok := v.(map[string]any)
		if !ok {
			return v
		}
		out := make(map[string]any, len(m))
		for k, c := range m {
			if _, text := c.(string); text && k == "description" {
				continue
			}
			if k == "tmp_id" {
				out[k] = c
				continue
			}
			out[k] = strip(c)
		}
		return out
	}
	for _, t := range s.toolList {
		props, _ := t.InputSchema["properties"].(map[string]any)
		for name, p := range props {
			m, ok := p.(map[string]any)
			if !ok {
				continue
			}
			// Keep the parameter's own description; copy, because legacy schemas share these maps.
			top := strip(m).(map[string]any)
			if d, ok := m["description"]; ok {
				top["description"] = d
			}
			props[name] = top
		}
	}
}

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

func (s *Server) registerCoreReadTools() {
	s.registerNextTool()
	s.registerShowTool()
	s.registerFindTool()
	s.registerAuditTool()
	s.registerProjectTool()
}

// registerNextTool registers ptm_next.
func (s *Server) registerNextTool() {
	// ptm_next: orientation.
	nextDef := Tool{
		Name:        "ptm_next",
		Description: "Start every session here: project summary, pinned notes, decisions waiting on the user (blocking_user, pending_tier_changes), stale and in-progress tasks, and the top ready tasks. section:\"user\" gives the full user queue.",
		InputSchema: objSchema(map[string]any{
			"project":       projectProp(),
			"cwd":           cwdProp(),
			"all_projects":  allProjectsProp(),
			"section":       strProp("Optional: \"user\" for the full queue of user decisions/tasks.", "user"),
			"limit":         intProp("Maximum tasks per section (default 10).", intPtr(1), intPtr(200)),
			"compact":       boolProp("Compact tasks (default true; omits user-task descriptions — use ptm_show, section:\"user\", or compact:false for full options)."),
			"include_notes": boolProp("Include pinned project notes (default true). Pass false once you have read them in this session."),
		}),
		Annotations: roHints(),
	}
	s.registerTool(nextDef, func(ctx context.Context, raw json.RawMessage) (any, error) {
		if _, err := argMap(raw, nextDef); err != nil {
			return nil, err
		}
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
		if strings.TrimSpace(in.Section) == "user" {
			return s.userQueue(ctx, in.scopeArgs)
		}
		next, err := s.nextReport(ctx, in.scopeArgs, in.Limit, in.Compact)
		if err != nil {
			return nil, err
		}
		if in.IncludeNotes != nil && !*in.IncludeNotes {
			next = stripNextNotes(next)
		} else {
			s.noteSeer(ctx).markShown(nextNotes(next))
		}
		if !in.AllProjects {
			if project := s.resolveProjectOptional(ctx, in.Project, in.CWD); project != "" {
				if next, err = s.addTeamToNext(ctx, project, next); err != nil {
					return nil, err
				}
			}
			return s.addLinkNotice(ctx, next), nil
		}
		projects, err := s.projectStatus(ctx, scopeArgs{AllProjects: true})
		if err != nil {
			return nil, err
		}
		return s.addLinkNotice(ctx, map[string]any{"projects": projects, "next": next}), nil
	})
}

// registerShowTool registers ptm_show.
func (s *Server) registerShowTool() {
	// ptm_show: one task, brief or full.
	showDef := Tool{
		Name:        "ptm_show",
		Description: "Show one task. detail: brief (default: children, dependencies, references, comments), full (adds ancestors, prerequisite resolutions, relevant notes, why blocked) or compact (full, token-budgeted). deps:\"up\"|\"down\" adds the dependency tree.",
		InputSchema: objSchema(map[string]any{
			"task":          strProp("Task key (e.g. LOW-42), or a bare number when the project is known."),
			"detail":        strProp("brief (default), full, or compact (full context, token-budgeted).", "brief", "full", "compact"),
			"deps":          strProp("Optional dependency tree: up (prerequisites) or down (dependents).", "up", "down"),
			"include_notes": boolProp("On detail:\"full\" or \"compact\": include full bodies of relevant/pinned notes (default true). Pass false once you have read them in this session to return only note_titles."),
			"project":       projectProp(),
			"cwd":           cwdProp(),
		}, "task"),
		Annotations: roHints(),
	}
	s.registerTool(showDef, func(ctx context.Context, raw json.RawMessage) (any, error) {
		if _, err := argMap(raw, showDef); err != nil {
			return nil, err
		}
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
				out = map[string]any{"context": shapeCompactContext(d, includeNotes, s.noteSeer(ctx))}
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

// registerFindTool registers ptm_find.
func (s *Server) registerFindTool() {
	// ptm_find: list, ready, search, tree, stale.
	findDef := Tool{
		Name:        "ptm_find",
		Description: "Find tasks: query (full-text search), ready:true (actionable leaves by impact), stale:true (needs_update by origin), view:\"tree\" (hierarchy), else a filtered list. Compact and paged.",
		InputSchema: objSchema(map[string]any{
			"project":           projectProp(),
			"cwd":               cwdProp(),
			"all_projects":      allProjectsProp(),
			"query":             strProp("Search text."),
			"match":             strProp("Search matching: word (default), prefix or substring.", "word", "prefix", "substring"),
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
	s.registerTool(findDef, func(ctx context.Context, raw json.RawMessage) (any, error) {
		if _, err := argMap(raw, findDef); err != nil {
			return nil, err
		}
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
		query, tree := strings.TrimSpace(in.Query), strings.TrimSpace(in.View) == "tree"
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

// registerAuditTool registers ptm_audit.
func (s *Server) registerAuditTool() {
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
				"description": "Sections to return: lint (default), activity, efficiency, cost.",
				"items":       map[string]any{"type": "string", "enum": []string{"lint", "activity", "efficiency", "cost"}},
			},
			"limit": intProp("Activity events to return (1-200, default 50).", intPtr(1), intPtr(200)),
		}),
		Annotations: roHints(),
	}
	s.registerTool(auditDef, func(ctx context.Context, raw json.RawMessage) (any, error) {
		if _, err := argMap(raw, auditDef); err != nil {
			return nil, err
		}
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

// registerProjectTool registers ptm_project.
func (s *Server) registerProjectTool() {
	// ptm_project: list, create, update.
	projectDef := Tool{
		Name:        "ptm_project",
		Description: "Manage projects: list (default), create (key, name), update (project), rename (project, key), merge (project, into), reset (drop its tasks and notes), delete. reset and delete only report until confirm is the project key; confirm only if the user asked.",
		InputSchema: objSchema(map[string]any{
			"action":           strProp("list (default), create, update, rename, merge, reset or delete.", "list", "create", "update", "rename", "merge", "reset", "delete"),
			"renumber":         boolProp("With rename: also number the tasks from 1 without gaps."),
			"into":             strProp("With merge: destination project key."),
			"confirm":          strProp("With reset or delete: the project key, to really do it."),
			"project":          strProp("Project key or slug to act on."),
			"key":              strProp("New key, for create and rename: 2-10 uppercase letters/digits starting with a letter, no - or _ (e.g. LOW, LOWTEMP)."),
			"name":             strProp("Project name."),
			"slug":             strProp("URL-safe slug."),
			"description":      strProp("Project description."),
			"root_path":        strProp("Workspace directory linked to the project (enables cwd detection)."),
			"archived":         boolProp("Archive (true) or unarchive (false) on update."),
			"include_archived": boolProp("Include archived projects in list."),
		}),
		Annotations: writeHints(false),
	}
	s.registerTool(projectDef, func(ctx context.Context, raw json.RawMessage) (any, error) {
		if _, err := argMap(raw, projectDef); err != nil {
			return nil, err
		}
		var in struct {
			Action          string  `json:"action"`
			Renumber        bool    `json:"renumber"`
			Into            string  `json:"into"`
			Confirm         string  `json:"confirm"`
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
				Description: in.Description, RootPath: in.RootPath, Archived: in.Archived})
		case "rename", "merge", "reset", "delete":
			return s.projectLifecycle(ctx, projectLifecycleArgs{Action: action, Project: in.Project, Key: in.Key,
				Renumber: in.Renumber, Into: in.Into, Confirm: in.Confirm})
		default:
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown action %q", action), "Use list, create, update, rename, merge, reset or delete.")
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
	preview, err := remove(ctx, in.Project, true, role, name)
	if err != nil || in.Confirm == "" {
		return preview, err
	}
	if !strings.EqualFold(strings.TrimSpace(in.Confirm), preview.Key) {
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("confirm must be the project key %s", preview.Key), "")
	}
	return remove(ctx, in.Project, false, role, name)
}
