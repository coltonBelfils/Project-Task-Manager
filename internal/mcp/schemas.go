package mcp

// Schema builders shared by the core tools and the hidden aliases they replaced. Each call
// returns a fresh map, so a caller may add or drop properties.

// addToolProps is the schema of one task to create (ptm_add).
func addToolProps() map[string]any {
	return map[string]any{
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
		"verify_cmds":         strArrayProp("Executable shell commands to verify completion, run in order."),
		"file_scope_policy":   strProp("Diff-scope check policy against file_refs.", fileScopeEnums...),
		"tags":                strArrayProp("Tags to attach."),
		"depends_on":          strArrayProp("Blocking prerequisite task keys."),
		"refs":                refsArrayProp("Non-blocking references to attach to this task."),
		"verbose":             verboseProp(),
	}
}

// updateToolProps is the schema of a task update (ptm_update).
func updateToolProps() map[string]any {
	return map[string]any{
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
		"verify_cmds":         strArrayProp("Replace executable verify commands ([] clears)."),
		"file_scope_policy":   strProp("Diff-scope policy against file_refs ('none' clears).", fileScopeUpdateEnums...),
		"tags":                strArrayProp("Replace tags."),
		"refs":                refsArrayProp("Non-blocking references to add or upsert on this task."),
		"resolution":          strProp("Update resolution text."),
		"clear_update":        boolProp("Atomically clear needs_update flag on this task."),
		"expected_version":    intProp("Optimistic concurrency version check.", intPtr(1), nil),
		"review_after":        strProp("Review date (YYYY-MM-DD) for a blocked task; empty string clears it."),
		"telemetry":           telemetryProp(),
		"verbose":             verboseProp(),
	}
}

// startToolProps is the schema of starting a task (ptm_start).
func startToolProps() map[string]any {
	return map[string]any{
		"task":      strProp("Task key to start."),
		"ack_stale": boolProp("Allow starting even if marked needs_update."),
		"project":   projectProp(),
		"cwd":       cwdProp(),
		"verbose":   verboseProp(),
	}
}

// doneToolProps is the schema of completing one task (ptm_done).
func doneToolProps() map[string]any {
	return map[string]any{
		"task":              strProp("Task key to complete."),
		"resolution":        strProp("Summary of implementation, outcome, or decision."),
		"by_user":           boolProp("Confirm completion as provided by the human user (for for:user tasks)."),
		"complete_children": boolProp("Also mark all open descendant subtasks done."),
		"ack_stale":         boolProp("Allow completing even if marked needs_update."),
		"file_refs":         strArrayProp("Replace the task's file references before completing (e.g. where the code actually landed)."),
		"telemetry":         telemetryProp(),
		"project":           projectProp(),
		"cwd":               cwdProp(),
		"verbose":           verboseProp(),
	}
}

// batchTasksProp is the tasks array of a batch create (ptm_add tasks, ptm_batch_add).
func batchTasksProp() map[string]any {
	return map[string]any{
		"type":        "array",
		"description": "Ordered list of tasks to create atomically.",
		"items": objSchema(map[string]any{
			"tmp_id":              strProp("Optional symbolic local ID (referenced as @tmp_id in parent, depends_on, or refs within this batch)."),
			"parent":              strProp("Optional parent task key or @tmp_id symbolic reference."),
			"title":               strProp("Imperative task title."),
			"description":         strProp("Detailed Markdown description."),
			"acceptance_criteria": strProp("Verification criteria / test command proving completion."),
			"kind":                strProp("Task kind (default 'task').", kindEnums...),
			"owner_role":          strProp("Owner role (default 'agent').", ownerEnums...),
			"priority":            intProp("Priority: 0 (critical), 1 (high), 2 (medium, default), 3 (low).", intPtr(0), intPtr(3)),
			"difficulty":          strProp("Estimated difficulty.", diffEnums...),
			"file_refs":           strArrayProp("Relevant file/symbol pointers."),
			"verify_cmds":         strArrayProp("Executable shell commands to verify completion, run in order."),
			"file_scope_policy":   strProp("Diff-scope check policy against file_refs.", fileScopeEnums...),
			"tags":                strArrayProp("Tags to attach."),
			"depends_on":          strArrayProp("Blocking prerequisite task keys or @tmp_id symbolic references."),
			"refs":                refsArrayProp("Non-blocking references to task keys or @tmp_id symbolic references."),
			"sort_order":          map[string]any{"type": "number", "description": "Optional explicit sort order."},
		}, "title"),
	}
}

// batchDoneItemsProp is the items array of a batch completion (ptm_done items, ptm_batch_done).
func batchDoneItemsProp() map[string]any {
	return map[string]any{
		"type":        "array",
		"description": "Tasks to complete, in order.",
		"items":       doneItemSchema(),
		"minItems":    1,
	}
}
