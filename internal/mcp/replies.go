package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"ptm/internal/dossier"
	"ptm/internal/model"
	"ptm/internal/store"
)

// Write tools reply with a short summary by default: the task's key, title and state plus any
// side effects on other tasks. The task text the agent just sent is not echoed back unless
// verbose=true, which adds the full task under "task".

func verboseProp() map[string]any {
	return boolProp("Reply with full tasks, not a short summary.")
}

// taskSummary is the short form of a task used in write replies and compact listings.
type taskSummary struct {
	Key            string               `json:"key"`
	Title          string               `json:"title"`
	Status         model.Status         `json:"status"`
	EffectiveState model.EffectiveState `json:"effective_state"`
	OwnerRole      model.OwnerRole      `json:"owner_role,omitempty"`
	BlockedBy      []string             `json:"blocked_by,omitempty"`
	BlockedReason  string               `json:"blocked_reason,omitempty"`
	ReviewAfter    string               `json:"review_after,omitempty"`
	NeedsUpdate    bool                 `json:"needs_update,omitempty"`
	Version        int64                `json:"version"`
}

func summarizeTask(t model.Task) taskSummary {
	s := taskSummary{
		Key:            t.Key,
		Title:          t.Title,
		Status:         t.Status,
		EffectiveState: t.EffectiveState,
		BlockedBy:      blockerLabels(t.BlockingDeps),
		BlockedReason:  t.BlockedReason,
		ReviewAfter:    t.ReviewAfter,
		NeedsUpdate:    t.NeedsUpdate,
		Version:        t.Version,
	}
	if t.OwnerRole == model.OwnerUser {
		s.OwnerRole = t.OwnerRole
	}
	return s
}

// blockerLabels renders blocking deps as "KEY" or "KEY (via ANCESTOR)" for inherited ones.
func blockerLabels(refs []model.TaskRef) []string {
	if len(refs) == 0 {
		return nil
	}
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		if r.Inherited && r.ViaKey != "" {
			out = append(out, fmt.Sprintf("%s (via %s)", r.Key, r.ViaKey))
		} else {
			out = append(out, r.Key)
		}
	}
	return out
}

type writeReply struct {
	taskSummary
	model.WriteEffects
	// PossiblyStale lists open tasks touching the same files as a task just completed.
	PossiblyStale []model.TaskRef `json:"possibly_stale,omitempty"`
	// PossiblyStaleDirs lists open tasks whose directory-prefix file_refs overlap the completed task's.
	PossiblyStaleDirs []model.TaskRef `json:"possibly_stale_dirs,omitempty"`
	SkippedHubFiles   []string        `json:"possibly_stale_skipped_hubs,omitempty"`
	Warnings          []string        `json:"warnings,omitempty"`
	Task              *model.Task     `json:"task,omitempty"`
}

// writeOutcome is what a single-task write handler hands back to buildWriteReply.
type writeOutcome struct {
	task              model.Task
	warnings          []string
	possiblyStale     []model.TaskRef
	possiblyStaleDirs []model.TaskRef
	skippedHubs       []string
}

// runWrite executes fn with side-effect recording and builds the short (or verbose) reply.
func (s *Server) runWrite(ctx context.Context, verbose bool, fn func(ctx context.Context) (writeOutcome, error)) (*writeReply, error) {
	ctx, rec := store.WithEffects(ctx)
	out, err := fn(ctx)
	if err != nil {
		return nil, err
	}
	reply := &writeReply{
		taskSummary:  summarizeTask(out.task),
		WriteEffects: rec.Effects(out.task.Key),
		Warnings:     out.warnings,
	}
	reply.PossiblyStale = out.possiblyStale
	reply.PossiblyStaleDirs = out.possiblyStaleDirs
	reply.SkippedHubFiles = out.skippedHubs
	reply.Warnings = append(reply.Warnings, placementWarnings(out.task, reply.WriteEffects)...)
	if verbose {
		t := out.task
		reply.Task = &t
	}
	return reply, nil
}

// placementWarnings explains when the acted-on task (or a task it carries) became blocked only
// because of where it sits in the tree, which is otherwise easy to miss.
func placementWarnings(t model.Task, eff model.WriteEffects) []string {
	var inherited []string
	for _, b := range t.BlockingDeps {
		if b.Inherited {
			inherited = append(inherited, fmt.Sprintf("%s (via %s)", b.Key, b.ViaKey))
		}
	}
	if len(inherited) == 0 || t.Status.IsTerminal() {
		return nil
	}
	own := len(t.BlockingDeps) - len(inherited)
	if own > 0 {
		return nil
	}
	return []string{fmt.Sprintf("%s is blocked only by dependencies inherited from its ancestors: %s. ptm_show {detail: \"full\"} has the full chain.", t.Key, strings.Join(inherited, ", "))}
}

// multiWriteReply is used by tools that create or change several named tasks at once.
type multiWriteReply struct {
	Parent *taskSummary  `json:"parent,omitempty"`
	Tasks  []itemSummary `json:"tasks"`
	model.WriteEffects
	Warnings []string          `json:"warnings,omitempty"`
	IDMap    map[string]string `json:"id_map,omitempty"`
	Full     []model.Task      `json:"full_tasks,omitempty"`
}

type itemSummary struct {
	TmpID string `json:"tmp_id,omitempty"`
	taskSummary
	MissingFileRefs   []string        `json:"missing_file_refs,omitempty"`
	PossiblyStale     []model.TaskRef `json:"possibly_stale,omitempty"`
	PossiblyStaleDirs []model.TaskRef `json:"possibly_stale_dirs,omitempty"`
	SkippedHubFiles   []string        `json:"possibly_stale_skipped_hubs,omitempty"`
}

func summarizeTasks(tasks []model.Task, tmpByKey map[string]string) []itemSummary {
	out := make([]itemSummary, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, itemSummary{TmpID: tmpByKey[t.Key], taskSummary: summarizeTask(t)})
	}
	return out
}

func taskKeys(tasks []model.Task) []string {
	keys := make([]string, 0, len(tasks))
	for _, t := range tasks {
		keys = append(keys, t.Key)
	}
	return keys
}

// projectFields reduces a JSON-encodable value to the requested top-level fields. "key" is
// always kept so results stay identifiable.
func projectFields(v any, fields []string) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	out := make(map[string]any, len(fields)+1)
	if k, ok := m["key"]; ok {
		out["key"] = k
	}
	for _, f := range fields {
		if val, ok := m[f]; ok {
			out[f] = val
		}
	}
	return out, nil
}

// taskFieldNames lists the JSON field names a Task can return, for validating `fields`.
var taskFieldNames = func() []string {
	b, _ := json.Marshal(model.Task{
		ParentID: new(int64), NeedsUpdateOriginID: new(int64),
	})
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	names := make([]string, 0, len(m)+8)
	for k := range m {
		names = append(names, k)
	}
	// omitempty fields that the zero value above does not show
	names = append(names, "project_key", "parent_key", "difficulty", "verify_cmds", "file_scope_policy", "needs_update_source",
		"needs_update_origin_key", "needs_update_reason", "needs_update_at", "completed_at",
		"tags", "blocking_deps", "review_after", "claimed_by", "claimed_last_active")
	sort.Strings(names)
	return dedupeStrings(names)
}()

func dedupeStrings(in []string) []string {
	out := in[:0]
	var last string
	for i, s := range in {
		if i > 0 && s == last {
			continue
		}
		out = append(out, s)
		last = s
	}
	return out
}

func validateFields(fields []string) error {
	known := make(map[string]bool, len(taskFieldNames))
	for _, n := range taskFieldNames {
		known[n] = true
	}
	var bad []string
	for _, f := range fields {
		if !known[f] {
			bad = append(bad, f)
		}
	}
	if len(bad) > 0 {
		return model.NewAppError(model.ErrCodeValidation,
			fmt.Sprintf("unknown field(s): %s", strings.Join(bad, ", ")),
			"Valid fields: "+strings.Join(taskFieldNames, ", ")+".")
	}
	return nil
}

func fieldsProp() map[string]any {
	return map[string]any{
		"type":        "array",
		"description": "Only these task fields (plus key), e.g. [\"title\",\"status\",\"description\"]. Overrides compact.",
		"items":       map[string]any{"type": "string"},
	}
}

func compactProp() map[string]any {
	return boolProp("Compact tasks, without descriptions (default true).")
}

// shapeTasks renders a task list as compact summaries (default), selected fields, or full tasks.
func shapeTasks(tasks []model.Task, compact *bool, fields []string) (any, error) {
	if len(fields) > 0 {
		if err := validateFields(fields); err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(tasks))
		for _, t := range tasks {
			m, err := projectFields(t, fields)
			if err != nil {
				return nil, err
			}
			out = append(out, m)
		}
		return out, nil
	}
	if compact == nil || *compact {
		out := make([]model.CompactTask, 0, len(tasks))
		for _, t := range tasks {
			out = append(out, model.CompactTaskOf(t))
		}
		return out, nil
	}
	return nonNilTasks(tasks), nil
}

// pagedList wraps a list result with paging information so truncation is never silent.
type pagedList struct {
	Items     any  `json:"tasks"`
	Total     int  `json:"total"`
	Offset    int  `json:"offset,omitempty"`
	Returned  int  `json:"returned"`
	Truncated bool `json:"truncated"`
}

func pageTasks(tasks []model.Task, offset, limit int) ([]model.Task, int, bool) {
	total := len(tasks)
	offset = min(max(offset, 0), total)
	end := total
	if limit > 0 && offset+limit < total {
		end = offset + limit
	}
	return tasks[offset:end], total, end < total
}

func limitProp(def, max int) map[string]any {
	return intProp(fmt.Sprintf("Maximum tasks to return (default %d).", def), intPtr(1), intPtr(max))
}

func offsetProp() map[string]any {
	return intProp("Skip this many tasks.", intPtr(0), nil)
}

func clampLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}

func shapedPage(tasks []model.Task, offset, limit int, compact *bool, fields []string) (any, error) {
	if offset < 0 {
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid offset %d", offset), "Use 0 or more.")
	}
	page, total, truncated := pageTasks(tasks, offset, limit)
	items, err := shapeTasks(page, compact, fields)
	if err != nil {
		return nil, err
	}
	return pagedList{Items: items, Total: total, Offset: offset, Returned: len(page), Truncated: truncated}, nil
}

type compactUserItem struct {
	model.CompactTask
	WaitingTasks []string `json:"waiting_tasks,omitempty"`
	WaitingCount int      `json:"waiting_count,omitempty"`
	EditedBy     string   `json:"edited_by,omitempty"`
	// UnderBlock is the blocked parent of a question that waits on the user all the same.
	UnderBlock *model.ParentBlock `json:"under_block,omitempty"`
}

type compactStaleTask struct {
	model.CompactTask
	NeedsUpdateReason string `json:"needs_update_reason,omitempty"`
}

type compactBlockedTask struct {
	model.CompactTask
	BlockedReason string `json:"blocked_reason,omitempty"`
}

type compactNext struct {
	ProjectKey   string               `json:"project_key,omitempty"`
	ReadyAgent   []compactReadyTask   `json:"ready_agent"`
	BlockingUser []compactUserItem    `json:"blocking_user"`
	OtherUser    []compactUserItem    `json:"other_user"`
	NeedsUpdate  []compactStaleTask   `json:"needs_update"`
	InProgress   []model.CompactTask  `json:"in_progress"`
	DueForReview []compactBlockedTask `json:"due_for_review"`
	// PendingLandings land by themselves; a note says what one waits for.
	PendingLandings []model.PendingLanding `json:"pending_landings,omitempty"`
	// PendingTierChanges wait for the user: ptm_resolve {tier_change, approve, by_user}.
	PendingTierChanges     []model.ExpenseTierChange `json:"pending_tier_changes,omitempty"`
	PendingTierChangesHint string                    `json:"pending_tier_changes_hint,omitempty"`
	Summary                *model.ProjectSummary     `json:"summary,omitempty"`
	Notes                  []model.Note              `json:"notes,omitempty"`
	Team                   *nextTeam                 `json:"team,omitempty"`
}

// fullNext is ptm_next with compact: false.
type fullNext struct {
	model.NextReport
	ReadyAgent []fullReadyTask `json:"ready_agent"`
	Team       *nextTeam       `json:"team,omitempty"`
}

// A ready task names the agents working in its files (nextTeam.overlaps).
type compactReadyTask struct {
	model.CompactTask
	OverlapsAgents []string `json:"overlaps_agents,omitempty"`
}

type fullReadyTask struct {
	model.Task
	OverlapsAgents []string `json:"overlaps_agents,omitempty"`
}

const maxWaitingKeys = 5

func compactUserItems(items []model.UserQueueItem) []compactUserItem {
	out := make([]compactUserItem, 0, len(items))
	for _, it := range items {
		c := compactUserItem{CompactTask: model.CompactTaskOf(it.Task), WaitingCount: len(it.WaitingTasks), EditedBy: it.EditedBy, UnderBlock: it.UnderBlock}
		for i, w := range it.WaitingTasks {
			if i == maxWaitingKeys {
				break
			}
			c.WaitingTasks = append(c.WaitingTasks, w.Key)
		}
		out = append(out, c)
	}
	return out
}

type compactProject struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

type shapedContext struct {
	Project         compactProject              `json:"project"`
	Task            model.Task                  `json:"task"`
	Ancestors       []model.TaskRef             `json:"ancestors"`
	Children        []model.Task                `json:"children"`
	OwnDependencies []model.TaskRef             `json:"own_dependencies"`
	InheritedDeps   []model.TaskRef             `json:"inherited_dependencies"`
	Unblocks        []model.TaskRef             `json:"unblocks"`
	References      []model.Reference           `json:"references"`
	ReferencedBy    []model.Reference           `json:"referenced_by"`
	Comments        []model.Comment             `json:"comments"`
	StaleWhen       []model.InvalidationRule    `json:"stale_when,omitempty"`
	MakesStale      []model.InvalidationRule    `json:"makes_stale,omitempty"`
	Notes           []model.Note                `json:"notes,omitempty"`
	NoteTitles      []string                    `json:"note_titles,omitempty"`
	Telemetry       *model.TaskTelemetrySummary `json:"telemetry,omitempty"`
}

// compactContext is the compact dossier for the calling agent: a note it was already shown this
// session is only named.
func compactContext(d model.ContextDossier, includeNotes bool, seer noteSeer) dossier.Compact {
	out, shown := dossier.Shape(d, includeNotes, seer.seen)
	seer.markShown(shown)
	return out
}

// shapeContext trims a dossier for the reply. Notes come in full when includeNotes, except
// those the calling agent was already shown in full this session (seer), which come as titles.
func shapeContext(d model.ContextDossier, includeNotes bool, seer noteSeer) shapedContext {
	out := shapedContext{
		Project:         compactProject{Key: d.Project.Key, Name: d.Project.Name},
		Task:            d.Task,
		Ancestors:       d.Ancestors,
		Children:        d.Children,
		OwnDependencies: d.OwnDependencies,
		InheritedDeps:   d.InheritedDeps,
		Unblocks:        d.Unblocks,
		References:      d.References,
		ReferencedBy:    d.ReferencedBy,
		Comments:        d.Comments,
		StaleWhen:       d.StaleWhen,
		MakesStale:      d.MakesStale,
		Telemetry:       d.Telemetry,
	}
	for _, n := range d.Notes {
		if !n.Audience.Matches(model.NoteAudienceLead) {
			continue
		}
		if includeNotes && !seer.seen(n) {
			out.Notes = append(out.Notes, n)
			continue
		}
		label := fmt.Sprintf("#%d %s", n.ID, n.Title)
		if n.Pinned {
			label += " (pinned)"
		}
		if includeNotes {
			label += " (shown earlier this session)"
		}
		out.NoteTitles = append(out.NoteTitles, label)
	}
	seer.markShown(out.Notes)
	return out
}

func compactTasks(tasks []model.Task) []model.CompactTask {
	out := make([]model.CompactTask, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, model.CompactTaskOf(t))
	}
	return out
}

// shapeNext is the ptm_next reply for a report and the project's team, if it has one.
func shapeNext(r model.NextReport, team *nextTeam, compact bool) any {
	if compact {
		return compactNextReport(r, team)
	}
	out := fullNext{NextReport: r, ReadyAgent: make([]fullReadyTask, 0, len(r.ReadyAgent)), Team: team}
	for _, t := range r.ReadyAgent {
		out.ReadyAgent = append(out.ReadyAgent, fullReadyTask{Task: t, OverlapsAgents: team.overlapping(t.Key)})
	}
	return out
}

func compactNextReport(r model.NextReport, team *nextTeam) compactNext {
	out := compactNext{
		ProjectKey:             r.ProjectKey,
		ReadyAgent:             make([]compactReadyTask, 0, len(r.ReadyAgent)),
		BlockingUser:           compactUserItems(r.BlockingUser),
		OtherUser:              compactUserItems(r.OtherUser),
		NeedsUpdate:            make([]compactStaleTask, 0, len(r.NeedsUpdate)),
		InProgress:             compactTasks(r.InProgress),
		DueForReview:           make([]compactBlockedTask, 0, len(r.DueForReview)),
		PendingLandings:        r.PendingLandings,
		PendingTierChanges:     r.PendingTierChanges,
		PendingTierChangesHint: r.PendingTierChangesHint,
		Summary:                r.Summary,
		Notes:                  r.Notes,
		Team:                   team,
	}
	for _, t := range r.ReadyAgent {
		out.ReadyAgent = append(out.ReadyAgent, compactReadyTask{CompactTask: model.CompactTaskOf(t), OverlapsAgents: team.overlapping(t.Key)})
	}
	for _, t := range r.NeedsUpdate {
		out.NeedsUpdate = append(out.NeedsUpdate, compactStaleTask{CompactTask: model.CompactTaskOf(t), NeedsUpdateReason: t.NeedsUpdateReason})
	}
	for _, t := range r.DueForReview {
		out.DueForReview = append(out.DueForReview, compactBlockedTask{CompactTask: model.CompactTaskOf(t), BlockedReason: t.BlockedReason})
	}
	return out
}

type compactStaleGroup struct {
	Origin *compactStaleTask  `json:"origin,omitempty"`
	Tasks  []compactStaleTask `json:"tasks"`
}

func compactStaleGroups(groups []model.StaleGroup) []compactStaleGroup {
	out := make([]compactStaleGroup, 0, len(groups))
	for _, g := range groups {
		cg := compactStaleGroup{Tasks: make([]compactStaleTask, 0, len(g.Tasks))}
		if g.Origin != nil {
			cg.Origin = &compactStaleTask{CompactTask: model.CompactTaskOf(*g.Origin), NeedsUpdateReason: g.Origin.NeedsUpdateReason}
		}
		for _, t := range g.Tasks {
			cg.Tasks = append(cg.Tasks, compactStaleTask{CompactTask: model.CompactTaskOf(t), NeedsUpdateReason: t.NeedsUpdateReason})
		}
		out = append(out, cg)
	}
	return out
}
