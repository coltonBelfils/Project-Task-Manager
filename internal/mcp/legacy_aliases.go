package mcp

import (
	"context"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// legacyAliases are the tool names from before the 16 core tools. They stay callable but are
// not listed; a call is logged and its reply names the replacement. Each one only decodes its
// old arguments and calls what the core tool calls, so retiring them (PTM-817) is deleting this
// file, its use in catalog.go and the table in the guide's reference topic.
func legacyAliases() []toolEntry {
	task := strProp("Task key (e.g. LOW-42) or bare number when project/cwd is active.")
	// scoped adds the parameters that pick a project.
	scoped := func(props map[string]any) map[string]any {
		props["project"], props["cwd"] = projectProp(), cwdProp()
		return props
	}
	anyProject := func(props map[string]any) map[string]any {
		props["all_projects"] = allProjectsProp()
		return scoped(props)
	}
	paged := func(props map[string]any, def, limit int) map[string]any {
		props["compact"], props["fields"] = compactProp(), fieldsProp()
		props["limit"], props["offset"] = limitProp(def, limit), offsetProp()
		return props
	}
	write := func(props map[string]any) map[string]any {
		props["verbose"] = verboseProp()
		return scoped(props)
	}
	alias := func(name, replacedBy, desc string, hints *ToolAnnotations, h toolHandler, props map[string]any, required ...string) toolEntry {
		return toolEntry{
			def:     Tool{Name: name, Description: desc, InputSchema: objSchema(props, required...), Annotations: hints},
			handler: h, replacedBy: replacedBy,
		}
	}
	return []toolEntry{
		alias("ptm_status", "ptm_next",
			"Show compact project health summary (task counts, ready agent/user tasks, stale count).",
			roHints(), decoded((*Server).projectStatus), anyProject(map[string]any{})),
		alias("ptm_ready", "ptm_find",
			"List unblocked actionable leaf tasks ordered by downstream impact, priority, and sort order.",
			roHints(), decoded((*Server).readyTasks), paged(anyProject(map[string]any{
				"owner_role":      strProp("Filter by owner role.", ownerEnums...),
				"difficulty":      strProp("Filter by difficulty ('none' matches unset difficulty).", diffFilterEnums...),
				"under":           strProp("Restrict to descendants under a parent task key."),
				"include_stale":   boolProp("Include tasks flagged needs_update."),
				"include_parents": boolProp("Include composite parent tasks."),
			}), 50, 500)),
		alias("ptm_user_queue", "ptm_next",
			"List open unblocked for:user tasks and decisions sorted by how many downstream tasks they unblock.",
			roHints(), decoded((*Server).userQueue), anyProject(map[string]any{})),
		alias("ptm_context", "ptm_show",
			"Load complete single-call agent context dossier for a task (project, ancestors, subtasks, own & inherited dependencies with resolutions, unblocks, references, comments).",
			roHints(), decoded((*Server).taskContext), scoped(map[string]any{"task": task}), "task"),
		alias("ptm_list", "ptm_find",
			"List tasks with filters for status, owner_role, kind, priority, difficulty, parent, tag, staleness, and readiness. Returns compact tasks by default (pass fields or compact=false for more), paged with limit/offset.",
			roHints(), decoded((*Server).listTasks), paged(anyProject(map[string]any{
				"status":            strProp("Filter by status.", statusEnums...),
				"owner_role":        strProp("Filter by owner role.", ownerEnums...),
				"kind":              strProp("Filter by task kind.", kindEnums...),
				"priority":          intProp("Filter by priority (0=critical, 1=high, 2=medium, 3=low).", intPtr(0), intPtr(3)),
				"difficulty":        strProp("Filter by difficulty ('none' matches unset difficulty).", diffFilterEnums...),
				"parent":            strProp("Filter by direct parent task key."),
				"top_level":         boolProp("Only top-level tasks (no parent)."),
				"tag":               strProp("Filter by tag name."),
				"needs_update":      boolProp("True for only stale tasks, false to exclude stale tasks."),
				"ready_only":        boolProp("Only unblocked ready leaf tasks."),
				"blocked_only":      boolProp("Only blocked tasks."),
				"leaves_only":       boolProp("Only leaf tasks."),
				"include_rolled_up": boolProp("Include subtasks that were rolled up into a parent."),
			}), 100, 1000)),
		alias("ptm_tree", "ptm_find",
			"Return hierarchical task tree for a project or rooted under a specific task (supports compact, max_depth, and status filters).",
			roHints(), decoded((*Server).taskTree), scoped(map[string]any{
				"root":              strProp("Optional root task key to restrict the subtree."),
				"compact":           boolProp("Return compact nodes ({key, title, kind, status, effective_state, owner_role, priority, children}) without descriptions or timestamps. Default true; pass false for full tasks (can be very large)."),
				"max_depth":         intProp("Maximum tree depth to return (0 = roots only).", intPtr(0), nil),
				"status":            strProp("Filter to tasks with this status (preserving ancestors that have matching descendants).", statusEnums...),
				"include_rolled_up": boolProp("Include subtasks that were rolled up into a parent."),
			})),
		alias("ptm_search", "ptm_find",
			"Search tasks by key, text (titles ranked first), file refs and tags. Default match is whole-word: 'go' does not match 'good' or every '*.go' path. Returns compact tasks, paged.",
			roHints(), decoded((*Server).searchTasks), paged(anyProject(map[string]any{
				"query": strProp("Search query string or task key."),
				"match": strProp("Match mode: word (default; whole words, exact tags, file refs by path segment or file name), prefix (words/tags/segments starting with the query), or substring (anywhere, like the old behavior).", "word", "prefix", "substring"),
			}), 20, 200), "query"),
		alias("ptm_stale", "ptm_find",
			"List tasks flagged needs_update grouped by their originating root task.",
			roHints(), decoded((*Server).staleTasks), anyProject(map[string]any{
				"direct_only": boolProp("Only include directly flagged root tasks."),
				"compact":     boolProp("Return compact tasks (default true); pass false for full tasks."),
			})),
		alias("ptm_lint", "ptm_audit",
			"Audit the task graph for non-atomic tasks, cancelled dependencies, stale items, and missing user context.",
			roHints(), decoded((*Server).lintReport), anyProject(map[string]any{})),
		alias("ptm_dep_tree", "ptm_show",
			"Show upstream prerequisites (direction='up') or downstream dependents (direction='down') for a task.",
			roHints(), decoded(func(s *Server, ctx context.Context, in struct {
				taskArgs
				Direction string `json:"direction"`
			}) (any, error) {
				return s.depTree(ctx, in.taskArgs, in.Direction)
			}), scoped(map[string]any{
				"task":      task,
				"direction": strProp("Traversal direction: 'up' (prerequisites, default) or 'down' (dependents).", "up", "down"),
			}), "task"),
		alias("ptm_activity", "ptm_audit",
			"List recent audit activity events for a project or across all projects.",
			roHints(), decoded((*Server).activityLog), anyProject(map[string]any{
				"limit": intProp("Maximum events to return (1-200, default 50).", intPtr(1), intPtr(200)),
			})),

		alias("ptm_project_list", "ptm_project",
			"List registered projects with task health counters.",
			roHints(), decoded((*Server).projectList), map[string]any{
				"include_archived": boolProp("Include archived projects."),
			}),
		alias("ptm_project_create", "ptm_project",
			"Register a new project with a unique uppercase key and optional root_path for cwd auto-detection.",
			writeHints(false), decoded((*Server).projectCreate), map[string]any{
				"key":         strProp("Uppercase project key: 2-10 letters/digits starting with a letter, no - or _ (e.g. LOW, LOWTEMP)."),
				"name":        strProp("Human-readable project name."),
				"slug":        strProp("Optional URL/CLI slug (derived from name if omitted)."),
				"description": strProp("Optional project description."),
				"root_path":   strProp("Optional filesystem root directory for cwd project detection."),
			}, "key", "name"),
		alias("ptm_project_update", "ptm_project",
			"Update mutable metadata or archive status on an existing project.",
			writeHints(true), decoded((*Server).projectUpdate), map[string]any{
				"project":     strProp("Target project key or slug."),
				"name":        strProp("New project name."),
				"slug":        strProp("New project slug."),
				"description": strProp("New project description."),
				"root_path":   strProp("New root path (pass empty string to clear)."),
				"archived":    boolProp("Set archived status."),
			}, "project"),

		alias("ptm_move", "ptm_update",
			"Reparent a task under a new parent or promote it to top-level (parent='none').",
			writeHints(true), decoded(func(s *Server, ctx context.Context, in struct {
				updateScope
				Task   string `json:"task"`
				Parent string `json:"parent"`
			}) (any, error) {
				if strings.TrimSpace(in.Parent) == "" {
					return nil, model.NewAppError(model.ErrCodeValidation, "parent is required", "Pass a parent task key or 'none' for top-level.")
				}
				return s.updateOne(ctx, in.updateScope, coreUpdateItem{updateArgs: updateArgs{Task: in.Task}, Parent: &in.Parent})
			}), write(map[string]any{
				"task":   strProp("Task key to move."),
				"parent": strProp("Target parent task key, or 'none' to promote to top-level."),
			}), "task", "parent"),
		alias("ptm_split", "ptm_add",
			"Decompose a task into 2 or more atomic child subtasks (accepting string titles or rich task objects, optionally chained sequentially).",
			writeHints(false), decoded((*Server).splitTask), write(map[string]any{
				"task": strProp("Parent task key to split."),
				"subtasks": map[string]any{
					"type":        "array",
					"description": "List of at least 2 subtasks (each either a string title or a rich object with title and optional description, acceptance_criteria, difficulty, file_refs, verify_cmds, file_scope_policy, tags, depends_on, refs, tmp_id).",
					"items": map[string]any{
						"oneOf": []any{
							map[string]any{"type": "string"},
							objSchema(map[string]any{
								"title":               strProp("Imperative subtask title."),
								"tmp_id":              strProp("Optional local symbolic ID (referenced as @tmp_id in depends_on or refs)."),
								"description":         strProp("Detailed Markdown description."),
								"acceptance_criteria": strProp("What proves completion: criteria, a test command."),
								"kind":                strProp("Task kind (default 'task').", kindEnums...),
								"owner_role":          strProp("Owner role (inherits parent/override if omitted).", ownerEnums...),
								"priority":            intProp("Priority 0-3 (inherits parent if omitted).", intPtr(0), intPtr(3)),
								"difficulty":          strProp("Estimated difficulty ('none' clears inherited difficulty).", diffFilterEnums...),
								"file_refs":           strArrayProp("Relevant file/symbol pointers."),
								"verify_cmds":         strArrayProp("Shell commands that verify completion, run in order."),
								"file_scope_policy":   strProp("Diff-scope check policy against file_refs.", fileScopeEnums...),
								"tags":                strArrayProp("Tags to attach."),
								"depends_on":          strArrayProp("Blocking prerequisite task keys or @tmp_id references."),
								"refs":                refsArrayProp("Non-blocking references from this subtask."),
							}, "title"),
						},
					},
				},
				"chain":      boolProp("Chain created subtasks sequentially via depends_on."),
				"owner_role": strProp("Override owner role for created subtasks.", ownerEnums...),
			}), "task", "subtasks"),
		alias("ptm_block", "ptm_update",
			"Mark a task externally blocked with a reason.",
			writeHints(true), decoded(func(s *Server, ctx context.Context, in struct {
				updateScope
				Task        string `json:"task"`
				Reason      string `json:"reason"`
				ReviewAfter string `json:"review_after"`
			}) (any, error) {
				return s.updateOne(ctx, in.updateScope, coreUpdateItem{
					updateArgs: updateArgs{Task: in.Task, ReviewAfter: &in.ReviewAfter}, Action: "block", Reason: in.Reason,
				})
			}), write(map[string]any{
				"task":         strProp("Task key to block."),
				"reason":       strProp("Reason for external blocker (required)."),
				"review_after": strProp("Optional date (YYYY-MM-DD) to revisit the block. Once it passes, the task appears in ptm_next's due_for_review section. Use this to defer work by time."),
			}), "task", "reason"),
		alias("ptm_unblock", "ptm_update",
			"Clear an external block on a task.",
			writeHints(true), updateAction("unblock"), write(map[string]any{"task": strProp("Task key to unblock.")}), "task"),
		alias("ptm_cancel", "ptm_update",
			"Cancel a task (and its open subtasks) and surface any impacted downstream dependents.",
			writeHints(true), decoded(func(s *Server, ctx context.Context, in struct {
				updateScope
				Task           string `json:"task"`
				Reason         string `json:"reason"`
				FlagDependents bool   `json:"flag_dependents"`
			}) (any, error) {
				return s.updateOne(ctx, in.updateScope, coreUpdateItem{
					updateArgs: updateArgs{Task: in.Task}, Action: "cancel", Reason: in.Reason, FlagDependents: in.FlagDependents,
				})
			}), write(map[string]any{
				"task":            strProp("Task key to cancel."),
				"reason":          strProp("Optional cancellation reason."),
				"flag_dependents": boolProp("Mark downstream dependents as needs_update."),
			}), "task"),
		alias("ptm_reopen", "ptm_update",
			"Reopen a done or cancelled task back to todo.",
			writeHints(true), updateAction("reopen"), write(map[string]any{"task": strProp("Task key to reopen.")}), "task"),
		alias("ptm_comment", "ptm_update",
			"Append a comment to a task.",
			writeHints(false), decoded(func(s *Server, ctx context.Context, in struct {
				taskArgs
				Body string `json:"body"`
			}) (any, error) {
				return s.store.AddComment(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Body, s.opts.ActorRole, s.opts.ActorName)
			}), scoped(map[string]any{
				"task": strProp("Task key to comment on."),
				"body": strProp("Comment text (non-empty)."),
			}), "task", "body"),
		alias("ptm_batch_add", "ptm_add",
			"Atomically create a batch of tasks with symbolic local IDs (@tmp_id) for parent, depends_on, and refs in a single transaction.",
			writeHints(false), decoded((*Server).batchAdd), write(map[string]any{"tasks": batchTasksProp()}), "tasks"),

		// These reply with the link or flag they changed, in shapes of their own.
		alias("ptm_dep_add", "ptm_update",
			"Make task depend on depends_on (blocking dependency with combined parent/child cycle detection).",
			writeHints(true), decoded(func(s *Server, ctx context.Context, in depArgs) (any, error) {
				ctx, rec := store.WithEffects(ctx)
				taskKey, depKey, err := s.store.AddDependency(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.DependsOn, s.opts.ActorRole, s.opts.ActorName)
				if err != nil {
					return nil, err
				}
				return depReply{Task: taskKey, DependsOn: depKey, WriteEffects: rec.Effects()}, nil
			}), scoped(map[string]any{
				"task":       strProp("Dependent task key."),
				"depends_on": strProp("Prerequisite task key that must complete first."),
			}), "task", "depends_on"),
		alias("ptm_dep_remove", "ptm_update",
			"Remove a blocking dependency edge between task and depends_on.",
			writeHints(true), decoded(func(s *Server, ctx context.Context, in depArgs) (any, error) {
				ctx, rec := store.WithEffects(ctx)
				taskKey, depKey, err := s.store.RemoveDependency(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.DependsOn, s.opts.ActorRole, s.opts.ActorName)
				if err != nil {
					return nil, err
				}
				return depReply{Removed: true, Task: taskKey, DependsOn: depKey, WriteEffects: rec.Effects()}, nil
			}), scoped(map[string]any{
				"task":       strProp("Dependent task key."),
				"depends_on": strProp("Prerequisite task key to remove."),
			}), "task", "depends_on"),
		alias("ptm_ref_add", "ptm_update",
			"Link two tasks with a typed non-blocking reference.",
			writeHints(true), decoded(func(s *Server, ctx context.Context, in struct {
				refArgs
				Note string `json:"note"`
			}) (any, error) {
				rt := model.RelationType(strings.TrimSpace(in.RelationType))
				if rt == "" {
					rt = model.RelRelated
				}
				from, to, normType, err := s.store.AddReference(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.From, in.To, rt, in.Note, s.opts.ActorRole, s.opts.ActorName)
				if err != nil {
					return nil, err
				}
				return map[string]any{"from": from, "to": to, "relation_type": normType, "note": in.Note}, nil
			}), scoped(map[string]any{
				"from":          strProp("Source task key."),
				"to":            strProp("Target task key."),
				"relation_type": strProp("Reference type (default 'related').", relEnums...),
				"note":          strProp("Optional note describing the link."),
			}), "from", "to"),
		alias("ptm_ref_remove", "ptm_update",
			"Remove a non-blocking reference between two tasks.",
			writeHints(true), decoded(func(s *Server, ctx context.Context, in refArgs) (any, error) {
				from, to, err := s.store.RemoveReference(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.From, in.To, model.RelationType(in.RelationType), s.opts.ActorRole, s.opts.ActorName)
				if err != nil {
					return nil, err
				}
				return map[string]any{"removed": true, "from": from, "to": to}, nil
			}), scoped(map[string]any{
				"from":          strProp("Source task key."),
				"to":            strProp("Target task key."),
				"relation_type": strProp("Specific relation type to remove (all if omitted).", relEnums...),
			}), "from", "to"),
		alias("ptm_flag_update", "ptm_update",
			"Flag a task and all its non-terminal descendants recursively as needs_update when code changes invalidate planned work.",
			writeHints(true), decoded(func(s *Server, ctx context.Context, in struct {
				taskArgs
				Reason            string `json:"reason"`
				IncludeDone       bool   `json:"include_done"`
				CascadeDependents bool   `json:"cascade_dependents"`
			}) (any, error) {
				return s.store.FlagNeedsUpdate(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Reason, in.IncludeDone, in.CascadeDependents, s.opts.ActorRole, s.opts.ActorName)
			}), scoped(map[string]any{
				"task":               strProp("Root task key to flag."),
				"reason":             strProp("Explanation of what code change invalidated this task subtree (required)."),
				"include_done":       boolProp("Also flag already-completed descendants."),
				"cascade_dependents": boolProp("Also flag transitive downstream dependents."),
			}), "task", "reason"),
		alias("ptm_clear_update", "ptm_update",
			"Clear the needs_update flag on a task (and optionally recursively on descendants originating from it).",
			writeHints(true), decoded(func(s *Server, ctx context.Context, in struct {
				taskArgs
				Recursive bool   `json:"recursive"`
				ForceAll  bool   `json:"force_all"`
				Note      string `json:"note"`
			}) (any, error) {
				return s.store.ClearNeedsUpdate(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task, in.Recursive, in.ForceAll, in.Note, s.opts.ActorRole, s.opts.ActorName)
			}), scoped(map[string]any{
				"task":      strProp("Task key to clear."),
				"recursive": boolProp("Also clear descendants whose flag originated from this task."),
				"force_all": boolProp("With recursive=true, clear all descendant flags regardless of origin."),
				"note":      strProp("Optional note explaining the spec update."),
			}), "task"),

		alias("ptm_why_blocked", "ptm_show",
			"Explain why a task is blocked: own dependencies, dependencies and external blocks inherited from ancestors (a dependency on a parent means everything under it), and the root blockers at the bottom of each chain with the path to them.",
			roHints(), decoded((*Server).whyBlocked), scoped(map[string]any{"task": task}), "task"),
		alias("ptm_batch_done", "ptm_done",
			"Complete several tasks in one atomic call (same guardrails as ptm_done; items apply in order, so a dependency listed before its dependent unblocks it). If any item fails, nothing is applied and the error names the item.",
			writeHints(false), decoded((*Server).batchDone), write(map[string]any{"items": batchDoneItemsProp()}), "items"),
		alias("ptm_batch_update", "ptm_update",
			"Update several tasks in one atomic call (same fields and guardrails as ptm_update). Use it for replanning: retitling, re-describing, re-tagging, re-prioritizing or clearing needs_update across many tasks. If any item fails, nothing is applied and the error names the item.",
			writeHints(true), decoded(func(s *Server, ctx context.Context, in struct {
				updateScope
				Items []updateArgs `json:"items"`
			}) (any, error) {
				if len(in.Items) == 0 {
					return nil, model.NewAppError(model.ErrCodeValidation, "items is empty", "Pass at least one {task, ...changes} item.")
				}
				items := make([]coreUpdateItem, len(in.Items))
				for i, it := range in.Items {
					items[i].updateArgs = it
				}
				return s.updateMany(ctx, in.updateScope, items)
			}), write(map[string]any{
				"items": map[string]any{
					"type":        "array",
					"description": "Per-task changes, applied in order.",
					"items":       updateItemSchema(),
					"minItems":    1,
				},
			}), "items"),
	}
}

// updateAction is the handler of an alias that is one ptm_update action on one task.
func updateAction(action string) toolHandler {
	return decoded(func(s *Server, ctx context.Context, in struct {
		updateScope
		Task string `json:"task"`
	}) (any, error) {
		return s.updateOne(ctx, in.updateScope, coreUpdateItem{updateArgs: updateArgs{Task: in.Task}, Action: action})
	})
}

type depArgs struct {
	taskArgs
	DependsOn string `json:"depends_on"`
}

type depReply struct {
	Removed   bool   `json:"removed,omitempty"`
	Task      string `json:"task"`
	DependsOn string `json:"depends_on"`
	model.WriteEffects
}

type refArgs struct {
	From         string `json:"from"`
	To           string `json:"to"`
	RelationType string `json:"relation_type"`
	Project      string `json:"project"`
	CWD          string `json:"cwd"`
}

// updateItemSchema is an item of ptm_batch_update.
func updateItemSchema() map[string]any {
	return objSchema(map[string]any{
		"task":                strProp("Task key."),
		"title":               strProp("New task title."),
		"description":         strProp("New description."),
		"acceptance_criteria": strProp("New acceptance criteria."),
		"kind":                strProp("New task kind.", kindEnums...),
		"owner_role":          strProp("New owner role.", ownerEnums...),
		"priority":            intProp("New priority (0-3).", intPtr(0), intPtr(3)),
		"difficulty":          strProp("New difficulty ('none' clears difficulty).", diffFilterEnums...),
		"file_refs":           strArrayProp("Replace file references."),
		"verify_cmds":         strArrayProp("Replace executable verify commands ([] clears)."),
		"file_scope_policy":   strProp("Diff-scope policy against file_refs ('none' clears).", fileScopeUpdateEnums...),
		"tags":                strArrayProp("Replace tags."),
		"refs":                refsArrayProp("Non-blocking references to add or upsert."),
		"resolution":          strProp("Update resolution text."),
		"clear_update":        boolProp("Clear the needs_update flag."),
		"expected_version":    intProp("Optimistic concurrency version check.", intPtr(1), nil),
		"review_after":        strProp("Review date (YYYY-MM-DD) for a blocked task; empty string clears it."),
		"telemetry":           telemetryProp(),
	}, "task")
}
