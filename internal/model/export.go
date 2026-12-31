package model

// ProjectExport is a portable, deterministic, key-based snapshot of one project.
type ProjectExport struct {
	Project      ExportProjectMeta  `json:"project"`
	Tasks        []ExportTask       `json:"tasks"`
	Dependencies []ExportDependency `json:"dependencies"`
	References   []ExportReference  `json:"references"`
	Comments     []ExportComment    `json:"comments"`
	Notes        []ExportNote       `json:"notes"`
	StaleRules   []ExportStaleRule  `json:"stale_rules,omitempty"`
}

// ExportProjectMeta captures project-level metadata for JSONL export/import.
type ExportProjectMeta struct {
	Key         string `json:"key"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	RootPath    string `json:"root_path,omitempty"`
	NextTaskNum int64  `json:"next_task_num"`
	Archived    bool   `json:"archived,omitempty"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// ExportTask captures one task using stable task keys instead of database IDs.
type ExportTask struct {
	Key                  string          `json:"key"`
	TaskNum              int64           `json:"task_num"`
	ParentKey            string          `json:"parent_key,omitempty"`
	Title                string          `json:"title"`
	Description          string          `json:"description,omitempty"`
	AcceptanceCriteria   string          `json:"acceptance_criteria,omitempty"`
	Kind                 Kind            `json:"kind"`
	Status               Status          `json:"status"`
	Review               string          `json:"review,omitempty"`
	OwnerRole            OwnerRole       `json:"owner_role"`
	Priority             Priority        `json:"priority"`
	Difficulty           Difficulty      `json:"difficulty,omitempty"`
	FileRefs             []string        `json:"file_refs,omitempty"`
	VerifyCmds           []string        `json:"verify_cmds,omitempty"`
	FileScopePolicy      FileScopePolicy `json:"file_scope_policy,omitempty"`
	Resolution           string          `json:"resolution,omitempty"`
	BlockedReason        string          `json:"blocked_reason,omitempty"`
	ReviewAfter          string          `json:"review_after,omitempty"`
	WaitKind             WaitKind        `json:"wait_kind,omitempty"`
	WaitTarget           string          `json:"wait_target,omitempty"`
	WaitThen             string          `json:"wait_then,omitempty"`
	NeedsUpdate          bool            `json:"needs_update,omitempty"`
	NeedsUpdateSource    StaleSource     `json:"needs_update_source,omitempty"`
	NeedsUpdateOriginKey string          `json:"needs_update_origin_key,omitempty"`
	NeedsUpdateReason    string          `json:"needs_update_reason,omitempty"`
	NeedsUpdateAt        string          `json:"needs_update_at,omitempty"`
	RolledUpIntoKey      string          `json:"rolled_up_into_key,omitempty"`
	SortOrder            float64         `json:"sort_order"`
	Version              int64           `json:"version"`
	CreatedAt            string          `json:"created_at"`
	UpdatedAt            string          `json:"updated_at"`
	CompletedAt          string          `json:"completed_at,omitempty"`
	Tags                 []string        `json:"tags,omitempty"`
}

// ExportDependency captures a blocking dependency edge (Task depends on DependsOn).
type ExportDependency struct {
	Task      string `json:"task"`
	DependsOn string `json:"depends_on"`
	CreatedAt string `json:"created_at"`
}

// ExportReference captures a non-blocking typed reference edge.
type ExportReference struct {
	From         string       `json:"from"`
	To           string       `json:"to"`
	RelationType RelationType `json:"relation_type"`
	Note         string       `json:"note,omitempty"`
	CreatedAt    string       `json:"created_at"`
}

// ExportStaleRule captures a completion-triggered staleness rule.
type ExportStaleRule struct {
	When              string `json:"when"`
	Target            string `json:"target"`
	Reason            string `json:"reason,omitempty"`
	IncludeDone       bool   `json:"include_done,omitempty"`
	CascadeDependents bool   `json:"cascade_dependents,omitempty"`
	CreatedAt         string `json:"created_at"`
}

// ExportComment captures a task comment.
type ExportComment struct {
	Task       string    `json:"task"`
	AuthorRole OwnerRole `json:"author_role"`
	AuthorName string    `json:"author_name,omitempty"`
	Body       string    `json:"body"`
	CreatedAt  string    `json:"created_at"`
}

// ExportNote captures a durable project note.
type ExportNote struct {
	Title      string       `json:"title"`
	Summary    string       `json:"summary,omitempty"`
	Body       string       `json:"body,omitempty"`
	Audience   NoteAudience `json:"audience,omitempty"`
	Tags       []string     `json:"tags,omitempty"`
	FileRefs   []string     `json:"file_refs,omitempty"`
	Pinned     bool         `json:"pinned,omitempty"`
	Archived   bool         `json:"archived,omitempty"`
	AuthorRole string       `json:"author_role,omitempty"`
	CreatedAt  string       `json:"created_at"`
	UpdatedAt  string       `json:"updated_at"`
}

// ImportCounts counts the rows an import writes or a forced import removes.
type ImportCounts struct {
	Tasks        int `json:"tasks"`
	Dependencies int `json:"dependencies"`
	References   int `json:"references"`
	Comments     int `json:"comments"`
	Notes        int `json:"notes"`
	StaleRules   int `json:"stale_rules,omitempty"`
	Activity     int `json:"activity,omitempty"`
}

// ReplacedProject describes an existing project that a forced import deleted (or, in a dry
// run, would delete).
type ReplacedProject struct {
	Key    string       `json:"key"`
	Slug   string       `json:"slug"`
	Name   string       `json:"name"`
	Counts ImportCounts `json:"counts"`
}

// ImportResult reports an import. The project's fields are inlined so clients that expect a
// bare Project keep working.
type ImportResult struct {
	Project
	DryRun        bool              `json:"dry_run"`
	RequiresForce bool              `json:"requires_force,omitempty"`
	Imported      ImportCounts      `json:"imported"`
	Replaced      []ReplacedProject `json:"replaced,omitempty"`
	// Skipped lists the links and comments of the export that were not written.
	Skipped []ImportSkip `json:"skipped,omitempty"`
}

// ImportSkip is one row of an export that an import left out. Kind is dependency (From depends
// on To), reference, stale_rule (From is flagged when To is done), comment (on From),
// needs_update_origin or rolled_up_into.
type ImportSkip struct {
	Kind   string `json:"kind"`
	From   string `json:"from"`
	To     string `json:"to,omitempty"`
	Reason string `json:"reason"`
}

// StaleSummaryReminder follows operations that change task keys or counts wholesale.
const StaleSummaryReminder = "Session summaries printed before this are out of date; call ptm_next for the current state."

// ProjectRemoval reports what deleting or resetting a project removed (or, in a dry run, would).
type ProjectRemoval struct {
	ReplacedProject
	OpenTasks int `json:"open_tasks"`
	// ImpactedDependents are open tasks in other projects that lose a dependency.
	ImpactedDependents []TaskRef `json:"impacted_dependents"`
	DryRun             bool      `json:"dry_run,omitempty"`
	// Refused says, in a dry run, why the caller could not do it now.
	Refused string `json:"refused,omitempty"`
}

// ProjectRemovalRecord says who deleted, reset or replaced a project. It outlives the project.
type ProjectRemovalRecord struct {
	Action    string `json:"action"` // delete, reset or replace (a forced import)
	Key       string `json:"key"`
	Name      string `json:"name"`
	Tasks     int    `json:"tasks"`
	OpenTasks int    `json:"open_tasks"`
	Notes     int    `json:"notes"`
	ActorRole string `json:"actor_role"`
	ActorName string `json:"actor_name,omitempty"`
	ByUser    bool   `json:"by_user,omitempty"` // the agent said the user asked for it
	At        string `json:"at"`
}

// ProjectUpdate is an edited project, with what the edit stops.
type ProjectUpdate struct {
	Project
	Warnings []string `json:"warnings,omitempty"`
}

// RekeyResult reports a project rename or a move of tasks between projects.
type RekeyResult struct {
	Project Project `json:"project"`
	// Keys maps each old task key to its new one.
	Keys map[string]string `json:"keys"`
	// TextsUpdated counts the text fields where mentions of old keys were rewritten.
	TextsUpdated int `json:"texts_updated"`
	NotesMoved   int `json:"notes_moved,omitempty"`
}
