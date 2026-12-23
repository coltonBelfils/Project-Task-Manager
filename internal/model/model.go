package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Kind describes the semantic nature of a task.
type Kind string

const (
	KindTask     Kind = "task"
	KindDecision Kind = "decision"
	KindQuestion Kind = "question"
	KindBug      Kind = "bug"
	KindChore    Kind = "chore"
	KindEpic     Kind = "epic"
)

var ValidKinds = []Kind{KindTask, KindDecision, KindQuestion, KindBug, KindChore, KindEpic}

func (k Kind) Valid() bool {
	for _, v := range ValidKinds {
		if k == v {
			return true
		}
	}
	return false
}

// Status describes the lifecycle state of a task.
type Status string

const (
	StatusTodo       Status = "todo"
	StatusInProgress Status = "in_progress"
	StatusBlocked    Status = "blocked"
	StatusDone       Status = "done"
	StatusCancelled  Status = "cancelled"
)

var ValidStatuses = []Status{StatusTodo, StatusInProgress, StatusBlocked, StatusDone, StatusCancelled}

func (s Status) Valid() bool {
	for _, v := range ValidStatuses {
		if s == v {
			return true
		}
	}
	return false
}

func (s Status) IsTerminal() bool {
	return s == StatusDone || s == StatusCancelled
}

// OwnerRole indicates whether an agent or the human user owns executing/answering a task.
type OwnerRole string

const (
	OwnerAgent OwnerRole = "agent"
	OwnerUser  OwnerRole = "user"
)

func (r OwnerRole) Valid() bool {
	return r == OwnerAgent || r == OwnerUser
}

// Priority ranks scheduling importance (0=critical, 1=high, 2=medium, 3=low).
type Priority int

const (
	PriorityCritical Priority = 0
	PriorityHigh     Priority = 1
	PriorityMedium   Priority = 2
	PriorityLow      Priority = 3
)

func (p Priority) Valid() bool {
	return p >= PriorityCritical && p <= PriorityLow
}

func (p Priority) Label() string {
	switch p {
	case PriorityCritical:
		return "P0-critical"
	case PriorityHigh:
		return "P1-high"
	case PriorityMedium:
		return "P2-medium"
	case PriorityLow:
		return "P3-low"
	default:
		return fmt.Sprintf("P%d", p)
	}
}

// Difficulty estimates the complexity/effort of a task (optional; "" means unset).
type Difficulty string

const (
	DifficultyNone    Difficulty = ""
	DifficultyTrivial Difficulty = "trivial"
	DifficultyEasy    Difficulty = "easy"
	DifficultyMedium  Difficulty = "medium"
	DifficultyHard    Difficulty = "hard"
	DifficultyExpert  Difficulty = "expert"
)

var ValidDifficulties = []Difficulty{
	DifficultyTrivial,
	DifficultyEasy,
	DifficultyMedium,
	DifficultyHard,
	DifficultyExpert,
}

func (d Difficulty) Valid() bool {
	if d == DifficultyNone {
		return true
	}
	for _, v := range ValidDifficulties {
		if d == v {
			return true
		}
	}
	return false
}

// NormalizeDifficulty trims/lowercases raw difficulty strings ("none" maps to "").
func NormalizeDifficulty(raw string) (Difficulty, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "none" {
		return DifficultyNone, nil
	}
	d := Difficulty(s)
	if !d.Valid() {
		return "", NewAppError(
			ErrCodeValidation,
			fmt.Sprintf("invalid difficulty %q", raw),
			"Valid difficulties: trivial, easy, medium, hard, expert (or none to clear).",
		)
	}
	return d, nil
}

// FileScopePolicy controls how strictly a verification harness checks edited files against file_refs.
type FileScopePolicy string

const (
	FileScopeUnset  FileScopePolicy = ""
	FileScopeOff    FileScopePolicy = "off"
	FileScopeWarn   FileScopePolicy = "warn"
	FileScopeStrict FileScopePolicy = "strict"
)

var ValidFileScopePolicies = []FileScopePolicy{
	FileScopeOff,
	FileScopeWarn,
	FileScopeStrict,
}

func (p FileScopePolicy) Valid() bool {
	if p == FileScopeUnset {
		return true
	}
	for _, v := range ValidFileScopePolicies {
		if p == v {
			return true
		}
	}
	return false
}

// NormalizeFileScopePolicy trims/lowercases raw policy strings ("none" maps to "").
func NormalizeFileScopePolicy(raw string) (FileScopePolicy, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "none" {
		return FileScopeUnset, nil
	}
	p := FileScopePolicy(s)
	if !p.Valid() {
		return "", NewAppError(
			ErrCodeValidation,
			fmt.Sprintf("invalid file_scope_policy %q", raw),
			"Valid file_scope_policy values: off, warn, strict (or none to clear).",
		)
	}
	return p, nil
}

// RelationType classifies non-blocking references between tasks.
type RelationType string

const (
	RelRelated        RelationType = "related"
	RelSeeAlso        RelationType = "see_also"
	RelSupersedes     RelationType = "supersedes"
	RelInformedBy     RelationType = "informed_by"
	RelDuplicates     RelationType = "duplicates"
	RelDiscoveredFrom RelationType = "discovered_from"
)

var ValidRelationTypes = []RelationType{RelRelated, RelSeeAlso, RelSupersedes, RelInformedBy, RelDuplicates, RelDiscoveredFrom}

func (rt RelationType) Valid() bool {
	for _, v := range ValidRelationTypes {
		if rt == v {
			return true
		}
	}
	return false
}

// StaleSource distinguishes direct staleness flags from ancestor-propagated flags.
type StaleSource string

const (
	StaleDirect     StaleSource = "direct"
	StalePropagated StaleSource = "propagated"
)

// WaitKind classifies self-clearing external waits attached to blocked tasks.
type WaitKind string

const (
	WaitNone  WaitKind = ""
	WaitDate  WaitKind = "date"
	WaitGHPR  WaitKind = "gh_pr"
	WaitGHRun WaitKind = "gh_run"
)

var ValidWaitKinds = []WaitKind{WaitDate, WaitGHPR, WaitGHRun}

// WaitThenDone makes a cleared wait complete its task instead of only unblocking it: a task
// whose work waits in a pull request is done once that PR merges (PTM-472).
const WaitThenDone = "done"

func (w WaitKind) Valid() bool {
	if w == WaitNone {
		return true
	}
	for _, v := range ValidWaitKinds {
		if w == v {
			return true
		}
	}
	return false
}

// EffectiveState represents computed schedulability of a task.
type EffectiveState string

const (
	EffectiveReady           EffectiveState = "ready"
	EffectiveBlockedByDeps   EffectiveState = "blocked_by_deps"
	EffectiveBlockedExternal EffectiveState = "blocked_external"
	EffectiveInProgress      EffectiveState = "in_progress"
	EffectiveNeedsUpdate     EffectiveState = "needs_update"
	EffectiveComposite       EffectiveState = "composite"
	EffectiveDone            EffectiveState = "done"
	EffectiveCancelled       EffectiveState = "cancelled"
	EffectiveInReview        EffectiveState = "in_review" // waits for the user to accept or reject it
)

var ValidEffectiveStates = []EffectiveState{
	EffectiveReady, EffectiveBlockedByDeps, EffectiveBlockedExternal, EffectiveInProgress,
	EffectiveNeedsUpdate, EffectiveComposite, EffectiveDone, EffectiveCancelled, EffectiveInReview,
}

var ProjectKeyRegex = regexp.MustCompile(`^[A-Z][A-Z0-9]{1,9}$`)

// ProjectKeyRule describes valid project keys for help text and errors.
const ProjectKeyRule = "Project keys are 2-10 characters: an uppercase letter, then uppercase letters or digits (e.g. LOW, PTM, LOWTEMP). No hyphens, underscores or spaces: task keys are KEY-N."

// NormalizeProjectKey uppercases and validates a project key.
func NormalizeProjectKey(raw string) (string, error) {
	k := strings.ToUpper(strings.TrimSpace(raw))
	if !ProjectKeyRegex.MatchString(k) {
		hint := ProjectKeyRule
		if stripped := strings.Map(func(r rune) rune {
			if r == '-' || r == '_' || r == ' ' || r == '.' {
				return -1
			}
			return r
		}, k); stripped != k && ProjectKeyRegex.MatchString(stripped) {
			hint += fmt.Sprintf(" Try %s.", stripped)
		}
		return "", NewAppError(ErrCodeValidation, fmt.Sprintf("invalid project key %q", raw), hint)
	}
	return k, nil
}

// Slugify produces a URL/CLI friendly slug from a project name.
func Slugify(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	// Returns "" when the name has no ASCII letters or digits; callers fall back to the key.
	return strings.Trim(b.String(), "-")
}

// Project represents a tracked software project.
type Project struct {
	ID          int64  `json:"id"`
	Key         string `json:"key"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
	RootPath    string `json:"root_path,omitempty"`
	NextTaskNum int64  `json:"next_task_num"`
	Archived    bool   `json:"archived"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// WaitCheck is how the last check of a task's external wait went (gh_pr, gh_run).
type WaitCheck struct {
	LastCheckedAt string `json:"last_checked_at"`
	LastError     string `json:"last_error,omitempty"`
	Failures      int    `json:"failures,omitempty"` // checks in a row that failed
	FailingSince  string `json:"failing_since,omitempty"`
}

// ProjectSummary pairs a project with live task health counters.
type ProjectSummary struct {
	Project
	TotalTasks int `json:"total_tasks"`
	OpenTasks  int `json:"open_tasks"`
	ReadyAgent int `json:"ready_agent"`
	// ReadyUser counts what the user queue lists: unblocked user tasks awaiting the user,
	// including started and needs_update ones. UserBlocking is the part that unblocks other work.
	ReadyUser    int `json:"ready_user"`
	UserBlocking int `json:"user_blocking"`
	// NeedsUpdateCount counts every flagged task, including done ones flagged with include_done.
	NeedsUpdateCount int `json:"needs_update_count"`
	InProgressCount  int `json:"in_progress_count"`
	DoneCount        int `json:"done_count"`
	TotalLeaves      int `json:"total_leaves"`
	OpenLeaves       int `json:"open_leaves"`
	ReadyLeaves      int `json:"ready_leaves"`
	DoneLeaves       int `json:"done_leaves"`
	CompositeTasks   int `json:"composite_tasks"`
	DueForReview     int `json:"due_for_review"`
	// AbandonedClaims counts started tasks that nobody works on (lint's ABANDONED_CLAIM).
	AbandonedClaims int `json:"abandoned_claims,omitempty"`
	// InReview counts tasks that wait for the user to accept or reject them. They are not open work.
	InReview int `json:"in_review,omitempty"`
}

// Task is the core atomic or composite work item.
type Task struct {
	ID                   int64           `json:"id"`
	ProjectID            int64           `json:"project_id"`
	ProjectKey           string          `json:"project_key,omitempty"`
	TaskNum              int64           `json:"task_num"`
	Key                  string          `json:"key"`
	ParentID             *int64          `json:"parent_id,omitempty"`
	ParentKey            string          `json:"parent_key,omitempty"`
	Title                string          `json:"title"`
	Description          string          `json:"description"`
	AcceptanceCriteria   string          `json:"acceptance_criteria"`
	Kind                 Kind            `json:"kind"`
	Status               Status          `json:"status"`
	Review               string          `json:"review,omitempty"` // ReviewPending, with status cancelled
	OwnerRole            OwnerRole       `json:"owner_role"`
	Priority             Priority        `json:"priority"`
	Difficulty           Difficulty      `json:"difficulty,omitempty"`
	FileRefs             []string        `json:"file_refs"`
	VerifyCmds           []string        `json:"verify_cmds,omitempty"`
	FileScopePolicy      FileScopePolicy `json:"file_scope_policy,omitempty"`
	Resolution           string          `json:"resolution"`
	BlockedReason        string          `json:"blocked_reason"`
	ReviewAfter          string          `json:"review_after,omitempty"`
	WaitKind             WaitKind        `json:"wait_kind,omitempty"`
	WaitTarget           string          `json:"wait_target,omitempty"`
	WaitThen             string          `json:"wait_then,omitempty"` // WaitThenDone: the cleared wait completes the task
	WaitCheck            *WaitCheck      `json:"wait_check,omitempty"`
	NeedsUpdate          bool            `json:"needs_update"`
	NeedsUpdateSource    StaleSource     `json:"needs_update_source,omitempty"`
	NeedsUpdateOriginID  *int64          `json:"needs_update_origin_id,omitempty"`
	NeedsUpdateOriginKey string          `json:"needs_update_origin_key,omitempty"`
	NeedsUpdateReason    string          `json:"needs_update_reason,omitempty"`
	NeedsUpdateAt        string          `json:"needs_update_at,omitempty"`
	RolledUpIntoID       *int64          `json:"rolled_up_into_id,omitempty"`
	RolledUpIntoKey      string          `json:"rolled_up_into_key,omitempty"`
	SortOrder            float64         `json:"sort_order"`
	Version              int64           `json:"version"`
	CreatedAt            string          `json:"created_at"`
	UpdatedAt            string          `json:"updated_at"`
	CompletedAt          string          `json:"completed_at,omitempty"`

	// Computed fields populated on read queries.
	Tags              []string       `json:"tags,omitempty"`
	IsLeaf            bool           `json:"is_leaf"`
	ChildrenTotal     int            `json:"children_total"`
	ChildrenDone      int            `json:"children_done"`
	ChildrenOpen      int            `json:"children_open"`
	EffectiveState    EffectiveState `json:"effective_state"`
	ClaimedBy         string         `json:"claimed_by,omitempty"`
	ClaimedLastActive string         `json:"claimed_last_active,omitempty"`
	ClaimLive         bool           `json:"-"` // the holder is an agent that is on the team
	BlockingDeps      []TaskRef      `json:"blocking_deps,omitempty"`
	UnblocksCount     int            `json:"unblocks_count"`
}

// TaskRef is a compact task pointer used in dependencies, queues, and rollups.
type TaskRef struct {
	ID         int64      `json:"id"`
	Key        string     `json:"key"`
	Title      string     `json:"title"`
	Status     Status     `json:"status"`
	OwnerRole  OwnerRole  `json:"owner_role"`
	Kind       Kind       `json:"kind"`
	Priority   Priority   `json:"priority"`
	Difficulty Difficulty `json:"difficulty,omitempty"`
	Resolution string     `json:"resolution,omitempty"`
	Inherited  bool       `json:"inherited,omitempty"`
	ViaKey     string     `json:"via_key,omitempty"`
}

// TaskNode represents a task inside a nested tree response.
type TaskNode struct {
	Task
	Children []*TaskNode `json:"children"`
}

// CompactTaskNode is a lightweight representation of a TaskNode for compact tree views.
type CompactTaskNode struct {
	Key            string             `json:"key"`
	Title          string             `json:"title"`
	Kind           Kind               `json:"kind"`
	Status         Status             `json:"status"`
	EffectiveState EffectiveState     `json:"effective_state"`
	OwnerRole      OwnerRole          `json:"owner_role"`
	Priority       Priority           `json:"priority"`
	Difficulty     Difficulty         `json:"difficulty,omitempty"`
	NeedsUpdate    bool               `json:"needs_update,omitempty"`
	ChildrenTotal  int                `json:"children_total,omitempty"`
	ChildrenDone   int                `json:"children_done,omitempty"`
	Children       []*CompactTaskNode `json:"children"`
}

// CompactTree converts a full TaskNode tree into a lightweight CompactTaskNode tree.
func CompactTree(nodes []*TaskNode) []*CompactTaskNode {
	out := make([]*CompactTaskNode, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			continue
		}
		out = append(out, &CompactTaskNode{
			Key:            n.Key,
			Title:          n.Title,
			Kind:           n.Kind,
			Status:         n.Status,
			EffectiveState: n.EffectiveState,
			OwnerRole:      n.OwnerRole,
			Priority:       n.Priority,
			Difficulty:     n.Difficulty,
			NeedsUpdate:    n.NeedsUpdate,
			ChildrenTotal:  n.ChildrenTotal,
			ChildrenDone:   n.ChildrenDone,
			Children:       CompactTree(n.Children),
		})
	}
	return out
}

// CompactTask is a lightweight list representation of a Task without long text fields.
type CompactTask struct {
	Key               string         `json:"key"`
	Title             string         `json:"title"`
	Kind              Kind           `json:"kind"`
	Status            Status         `json:"status"`
	EffectiveState    EffectiveState `json:"effective_state"`
	ClaimedBy         string         `json:"claimed_by,omitempty"`
	ClaimedLastActive string         `json:"claimed_last_active,omitempty"`
	OwnerRole         OwnerRole      `json:"owner_role"`
	Priority          Priority       `json:"priority"`
	Difficulty        Difficulty     `json:"difficulty,omitempty"`
	ParentKey         string         `json:"parent_key,omitempty"`
	BlockedBy         []string       `json:"blocked_by,omitempty"`
	ReviewAfter       string         `json:"review_after,omitempty"`
	NeedsUpdate       bool           `json:"needs_update,omitempty"`
	UnblocksCount     int            `json:"unblocks_count,omitempty"`
	ChildrenTotal     int            `json:"children_total,omitempty"`
	ChildrenDone      int            `json:"children_done,omitempty"`
	// WorkerReady marks small-model-eligible leaves with full scaffolding (see WorkerReady).
	WorkerReady bool `json:"worker_ready,omitempty"`
}

// CompactTaskOf converts a Task into its compact list form.
func CompactTaskOf(t Task) CompactTask {
	c := CompactTask{
		Key:               t.Key,
		Title:             t.Title,
		Kind:              t.Kind,
		Status:            t.Status,
		EffectiveState:    t.EffectiveState,
		ClaimedBy:         t.ClaimedBy,
		ClaimedLastActive: t.ClaimedLastActive,
		OwnerRole:         t.OwnerRole,
		Priority:          t.Priority,
		Difficulty:        t.Difficulty,
		ParentKey:         t.ParentKey,
		ReviewAfter:       t.ReviewAfter,
		NeedsUpdate:       t.NeedsUpdate,
		UnblocksCount:     t.UnblocksCount,
		ChildrenTotal:     t.ChildrenTotal,
		ChildrenDone:      t.ChildrenDone,
		WorkerReady:       WorkerReady(t),
	}
	for _, b := range t.BlockingDeps {
		if b.Inherited && b.ViaKey != "" {
			c.BlockedBy = append(c.BlockedBy, b.Key+" (via "+b.ViaKey+")")
		} else {
			c.BlockedBy = append(c.BlockedBy, b.Key)
		}
	}
	return c
}

// ClearedWait describes a self-clearing wait that unblocked a task.
type ClearedWait struct {
	Key        string   `json:"key"`
	Title      string   `json:"title"`
	WaitKind   WaitKind `json:"wait_kind"`
	WaitTarget string   `json:"wait_target"`
	Note       string   `json:"note,omitempty"`
}

// RollupResult reports the outcome of rolling up a completed epic's subtasks.
type RollupResult struct {
	Task          Task     `json:"task"`
	RolledUpCount int      `json:"rolled_up_count"`
	RolledUpKeys  []string `json:"rolled_up_keys"`
}

// Reference links two tasks without blocking execution.
type Reference struct {
	FromKey      string       `json:"from_key"`
	FromTitle    string       `json:"from_title,omitempty"`
	FromStatus   Status       `json:"from_status,omitempty"`
	ToKey        string       `json:"to_key"`
	ToTitle      string       `json:"to_title,omitempty"`
	ToStatus     Status       `json:"to_status,omitempty"`
	RelationType RelationType `json:"relation_type"`
	Note         string       `json:"note,omitempty"`
	CreatedAt    string       `json:"created_at"`
}

// Tag represents a project-scoped label.
type Tag struct {
	ID        int64  `json:"id"`
	ProjectID int64  `json:"project_id"`
	Name      string `json:"name"`
	Color     string `json:"color,omitempty"`
}

// Comment records discussion or updates on a task.
type Comment struct {
	ID         int64     `json:"id"`
	TaskID     int64     `json:"task_id"`
	TaskKey    string    `json:"task_key,omitempty"`
	AuthorRole OwnerRole `json:"author_role"`
	AuthorName string    `json:"author_name,omitempty"`
	Body       string    `json:"body"`
	CreatedAt  string    `json:"created_at"`
}

// ActivityEvent records audit log entries across a project.
type ActivityEvent struct {
	ID         int64  `json:"id"`
	ProjectID  int64  `json:"project_id"`
	ProjectKey string `json:"project_key,omitempty"`
	TaskID     *int64 `json:"task_id,omitempty"`
	TaskKey    string `json:"task_key,omitempty"`
	ActorRole  string `json:"actor_role"`
	ActorName  string `json:"actor_name,omitempty"`
	Action     string `json:"action"`
	Payload    any    `json:"payload,omitempty"`
	CreatedAt  string `json:"created_at"`
}

// TaskDetail holds a task plus its direct children, dependencies, dependents, references, and comments.
type TaskDetail struct {
	Task
	Children     []Task      `json:"children"`
	Dependencies []TaskRef   `json:"dependencies"`
	Dependents   []TaskRef   `json:"dependents"`
	References   []Reference `json:"references"`
	ReferencedBy []Reference `json:"referenced_by"`
	Comments     []Comment   `json:"comments"`
	// StaleWhen are rules that flag this task when another is done; MakesStale are the
	// rules that completing this task triggers.
	StaleWhen  []InvalidationRule    `json:"stale_when,omitempty"`
	MakesStale []InvalidationRule    `json:"makes_stale,omitempty"`
	Telemetry  *TaskTelemetrySummary `json:"telemetry,omitempty"`
}

// ContextDossier is the single-call rich context returned to AI agents by ptm_show.
type ContextDossier struct {
	Project         Project     `json:"project"`
	Task            Task        `json:"task"`
	Ancestors       []TaskRef   `json:"ancestors"`
	Children        []Task      `json:"children"`
	OwnDependencies []TaskRef   `json:"own_dependencies"`
	InheritedDeps   []TaskRef   `json:"inherited_dependencies"`
	Unblocks        []TaskRef   `json:"unblocks"`
	References      []Reference `json:"references"`
	ReferencedBy    []Reference `json:"referenced_by"`
	Comments        []Comment   `json:"comments"`
	// StaleWhen are rules that flag this task when another is done; MakesStale are the
	// rules that completing this task triggers.
	StaleWhen  []InvalidationRule `json:"stale_when,omitempty"`
	MakesStale []InvalidationRule `json:"makes_stale,omitempty"`
	// Notes are project notes relevant to the task: pinned, or sharing a tag or file.
	Notes []Note `json:"notes,omitempty"`
	// OtherNotes are the project's remaining active notes, for the worker packet's one-line
	// digest (PTM-336). Not serialized: dossier replies list only relevant notes.
	OtherNotes []Note                `json:"-"`
	Telemetry  *TaskTelemetrySummary `json:"telemetry,omitempty"`
}

// NextReport summarizes what an AI agent should do right now.
type NextReport struct {
	ProjectKey   string          `json:"project_key,omitempty"`
	ReadyAgent   []Task          `json:"ready_agent"`
	BlockingUser []UserQueueItem `json:"blocking_user"`
	OtherUser    []UserQueueItem `json:"other_user"`
	NeedsUpdate  []Task          `json:"needs_update"`
	InProgress   []Task          `json:"in_progress"`
	// DueForReview lists blocked tasks whose review_after date has arrived: unblock them,
	// push the date, or cancel them.
	DueForReview []Task `json:"due_for_review"`
	// PendingLandings are done parents whose integration branch has not landed yet.
	PendingLandings []PendingLanding `json:"pending_landings,omitempty"`
	// PendingTierChanges are expense tier moves waiting for the user's approve/reject
	// (PTM-368): moving a model to a cheaper tier would stop it needing approval.
	PendingTierChanges     []ExpenseTierChange `json:"pending_tier_changes,omitempty"`
	PendingTierChangesHint string              `json:"pending_tier_changes_hint,omitempty"`
	// Summary holds the project's counts (single-project reports only).
	Summary *ProjectSummary `json:"summary,omitempty"`
	// Notes are the project's pinned notes (single-project reports only).
	Notes []Note `json:"notes,omitempty"`
}

// UserQueueItem highlights a user-owned task and the downstream work waiting on it.
type UserQueueItem struct {
	Task
	WaitingTasks []TaskRef `json:"waiting_tasks"`
	// EditedBy is the agent that last changed the text of the question; a comment on the task
	// holds the text from before.
	EditedBy string `json:"edited_by,omitempty"`
	EditedAt string `json:"edited_at,omitempty"`
	// UnderBlock is the blocked parent the question sits under, if any: work there is parked,
	// but the user can still answer.
	UnderBlock *ParentBlock `json:"under_block,omitempty"`
}

// ParentBlock names an externally blocked parent and why it is blocked.
type ParentBlock struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// StaleGroup groups needs_update tasks under their originating root task.
type StaleGroup struct {
	Origin *Task  `json:"origin,omitempty"`
	Tasks  []Task `json:"tasks"`
}

// FlagUpdateResult reports what happened when flagging a task as needs_update.
type FlagUpdateResult struct {
	RootKey            string    `json:"root_key"`
	FlaggedKeys        []string  `json:"flagged_keys"`
	AlreadyDirectKeys  []string  `json:"already_direct_keys,omitempty"`
	ImpactedDependents []TaskRef `json:"impacted_dependents,omitempty"`
}

// DeleteResult reports what a delete removed.
type DeleteResult struct {
	Deleted string `json:"deleted"`
	// RemovedSubtasks are the keys of every descendant deleted along with the task
	// (including cancelled ones, which do not need cascade).
	RemovedSubtasks    []string  `json:"removed_subtasks"`
	ImpactedDependents []TaskRef `json:"impacted_dependents"`
}

// ClearUpdateResult reports what happened when clearing needs_update flags.
type ClearUpdateResult struct {
	ClearedKeys   []string `json:"cleared_keys"`
	AutoCompleted []string `json:"auto_completed,omitempty"`
	SkippedDirect []string `json:"skipped_direct,omitempty"`
}

// InvalidationRule defines a completion-triggered rule that marks TargetTaskID (and its subtree)
// as needs_update whenever WhenTaskID is completed.
type InvalidationRule struct {
	ID                int64  `json:"id"`
	WhenTaskID        int64  `json:"when_task_id"`
	WhenKey           string `json:"when_key,omitempty"`
	WhenTitle         string `json:"when_title,omitempty"`
	WhenStatus        Status `json:"when_status,omitempty"`
	TargetTaskID      int64  `json:"target_task_id"`
	TargetKey         string `json:"target_key,omitempty"`
	TargetTitle       string `json:"target_title,omitempty"`
	TargetStatus      Status `json:"target_status,omitempty"`
	Reason            string `json:"reason"`
	IncludeDone       bool   `json:"include_done"`
	CascadeDependents bool   `json:"cascade_dependents"`
	CreatedAt         string `json:"created_at"`
}

// CompleteResult reports completion plus any auto-completed parents, newly unblocked tasks,
// and tasks flagged needs_update by completion-triggered invalidation rules.
type CompleteResult struct {
	Task           Task      `json:"task"`
	AutoCompleted  []string  `json:"auto_completed,omitempty"`
	NewlyUnblocked []TaskRef `json:"newly_unblocked,omitempty"`
	FlaggedStale   []string  `json:"flagged_stale,omitempty"`
	// MissingFileRefs lists file_refs that do not exist under the project's root_path.
	MissingFileRefs []string `json:"missing_file_refs,omitempty"`
	// PossiblyStale lists open tasks whose file_refs match the completed task's files: their plans
	// may no longer match the code. Review them and flag the ones that need it.
	PossiblyStale []TaskRef `json:"possibly_stale,omitempty"`
	// PossiblyStaleDirs lists open tasks whose directory-prefix file_refs overlap the completed task's.
	PossiblyStaleDirs []TaskRef `json:"possibly_stale_dirs,omitempty"`
	// SkippedHubFiles lists the completed task's files that most tasks reference (a spec, a
	// plan); sharing only those does not put a task in PossiblyStale.
	SkippedHubFiles []string `json:"possibly_stale_skipped_hubs,omitempty"`
}

// EffectRef is a minimal task pointer used in write side-effect reports.
type EffectRef struct {
	Key   string `json:"key"`
	Title string `json:"title"`
}

// WriteEffects lists changes a write made to tasks other than the one(s) it named.
type WriteEffects struct {
	AutoCompleted  []string    `json:"auto_completed,omitempty"`
	Reopened       []string    `json:"reopened,omitempty"`
	Cancelled      []string    `json:"cancelled,omitempty"`
	NewlyUnblocked []EffectRef `json:"newly_unblocked,omitempty"`
	NewlyBlocked   []EffectRef `json:"newly_blocked,omitempty"`
	FlaggedStale   []string    `json:"flagged_stale,omitempty"`
}

// BlockReason is one direct reason a task cannot be worked on now.
type BlockReason struct {
	// Kind is dependency, inherited_dependency, external_block, ancestor_external_block,
	// or needs_update.
	Kind      string    `json:"kind"`
	Key       string    `json:"key"`
	Title     string    `json:"title"`
	Status    Status    `json:"status,omitempty"`
	OwnerRole OwnerRole `json:"owner_role,omitempty"`
	// Via is the ancestor that carries an inherited dependency or external block.
	Via    string `json:"via,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// RootBlocker is a task at the bottom of a blocking chain: nothing else stands in its way,
// so acting on it (or on the user's answer for it) is what eventually unblocks the target.
type RootBlocker struct {
	Key       string    `json:"key"`
	Title     string    `json:"title"`
	Status    Status    `json:"status"`
	OwnerRole OwnerRole `json:"owner_role"`
	// Kind is ready, in_progress, for_user, external_block, needs_update or cancelled.
	Kind string `json:"kind"`
	// Path is the chain from the target to this task.
	Path   []string `json:"path"`
	Detail string   `json:"detail,omitempty"`
}

// BlockExplanation answers "why can't I work on this task?".
type BlockExplanation struct {
	Key            string         `json:"key"`
	Title          string         `json:"title"`
	Status         Status         `json:"status"`
	EffectiveState EffectiveState `json:"effective_state"`
	Blocked        bool           `json:"blocked"`
	Reasons        []BlockReason  `json:"reasons"`
	RootBlockers   []RootBlocker  `json:"root_blockers"`
	// OnlyInherited is true when every blocker comes from an ancestor, i.e. the task is
	// blocked only because of where it sits in the tree.
	OnlyInherited bool   `json:"only_inherited,omitempty"`
	Summary       string `json:"summary"`
}

// DepTreeNode represents a node in an upstream/downstream dependency tree.
type DepTreeNode struct {
	TaskRef
	NeedsUpdate bool           `json:"needs_update"`
	Children    []*DepTreeNode `json:"children"`
	// Repeated marks a task shown in full elsewhere in the tree: only its key and status are set.
	Repeated bool `json:"repeated,omitempty"`
	// Omitted counts the children left out because the tree is too large.
	Omitted int `json:"omitted,omitempty"`
}

// MarshalJSON writes a repeated node as just its key and status.
func (n *DepTreeNode) MarshalJSON() ([]byte, error) {
	if n.Repeated {
		return json.Marshal(struct {
			Key      string `json:"key"`
			Status   Status `json:"status"`
			Repeated bool   `json:"repeated"`
		}{n.Key, n.Status, true})
	}
	type plain DepTreeNode
	return json.Marshal((*plain)(n))
}

// GraphNode and GraphEdge power the Web UI dependency DAG view.
type GraphNode struct {
	ID            int64          `json:"id"`
	Key           string         `json:"key"`
	ProjectKey    string         `json:"project_key"`
	External      bool           `json:"external,omitempty"` // belongs to another project; shown only as a cross-project edge endpoint
	Title         string         `json:"title"`
	Status        Status         `json:"status"`
	Effective     EffectiveState `json:"effective_state"`
	OwnerRole     OwnerRole      `json:"owner_role"`
	Kind          Kind           `json:"kind"`
	Priority      Priority       `json:"priority"`
	Difficulty    Difficulty     `json:"difficulty,omitempty"`
	IsLeaf        bool           `json:"is_leaf"`
	NeedsUpdate   bool           `json:"needs_update"`
	ParentKey     string         `json:"parent_key,omitempty"`
	ChildrenTotal int            `json:"children_total"`
	ChildrenDone  int            `json:"children_done"`
}

type GraphEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Type string `json:"type"` // "depends_on" | "parent" | "reference" | "makes_stale"
	Note string `json:"note,omitempty"`
}

type GraphData struct {
	ProjectKey string      `json:"project_key"`
	Nodes      []GraphNode `json:"nodes"`
	Edges      []GraphEdge `json:"edges"`
}

// LintIssue identifies potential quality or structural problems in a project's task graph.
type LintIssue struct {
	Severity string `json:"severity"` // "warning" | "info"
	Code     string `json:"code"`
	TaskKey  string `json:"task_key"`
	Title    string `json:"title"`
	Message  string `json:"message"`
	Hint     string `json:"hint,omitempty"`
}

// Standardized application error codes and exit codes.
const (
	ExitOK         = 0
	ExitGeneral    = 1
	ExitValidation = 2
	ExitNotFound   = 3
	ExitConflict   = 4
	ExitGuardrail  = 5
	ExitPermission = 6
)

const (
	ErrCodeGeneral            = "INTERNAL_ERROR"
	ErrCodeValidation         = "VALIDATION_ERROR"
	ErrCodeNotFound           = "NOT_FOUND"
	ErrCodeUnauthorized       = "UNAUTHORIZED"
	ErrCodeAccessDenied       = "ACCESS_DENIED"
	ErrCodeForbidden          = "FORBIDDEN"
	ErrCodeConflict           = "CONFLICT"
	ErrCodeCycle              = "DEPENDENCY_CYCLE"
	ErrCodeVersionMismatch    = "VERSION_MISMATCH"
	ErrCodeGuardrailUserTask  = "GUARDRAIL_USER_TASK"
	ErrCodeGuardrailStaleTask = "GUARDRAIL_NEEDS_UPDATE"
	ErrCodeGuardrailComposite = "GUARDRAIL_COMPOSITE_TASK"
	ErrCodeGuardrailBlocked   = "GUARDRAIL_BLOCKED_TASK"
	// ErrCodeProjectArchived refuses writes to an archived project (PTM-75): unarchive it first.
	ErrCodeProjectArchived = "PROJECT_ARCHIVED"
	// ErrCodeRateLimited refuses a write because the caller sent too many in a short time.
	ErrCodeRateLimited = "RATE_LIMITED"
)

// AppError provides structured code, message, and hint for both CLI and HTTP API.
type AppError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

func (e *AppError) Error() string {
	if e.Hint != "" {
		return fmt.Sprintf("%s (hint: %s)", e.Message, e.Hint)
	}
	return e.Message
}

// ErrorCodes lists every AppError code.
var ErrorCodes = []string{
	ErrCodeGeneral, ErrCodeValidation, ErrCodeNotFound, ErrCodeUnauthorized, ErrCodeAccessDenied, ErrCodeForbidden,
	ErrCodeConflict, ErrCodeCycle, ErrCodeVersionMismatch, ErrCodeGuardrailUserTask, ErrCodeGuardrailStaleTask,
	ErrCodeGuardrailComposite, ErrCodeGuardrailBlocked, ErrCodeProjectArchived, ErrCodeRateLimited,
}

// SchemaEnums are the values that ptm's fields accept, for ptm://schema.
func SchemaEnums() map[string]any {
	return map[string]any{
		"kind":              ValidKinds,
		"status":            ValidStatuses,
		"effective_state":   ValidEffectiveStates,
		"owner_role":        []OwnerRole{OwnerAgent, OwnerUser},
		"priority":          []int{0, 1, 2, 3},
		"difficulty":        ValidDifficulties,
		"file_scope_policy": ValidFileScopePolicies,
		"relation_type":     ValidRelationTypes,
		"stale_source":      []StaleSource{StaleDirect, StalePropagated},
		"wait_kind":         ValidWaitKinds,
	}
}

func NewAppError(code, message, hint string) *AppError {
	return &AppError{Code: code, Message: message, Hint: hint}
}

func ExitCodeFor(err error) int {
	if err == nil {
		return ExitOK
	}
	var appErr *AppError
	if !errors.As(err, &appErr) {
		return ExitGeneral
	}
	switch appErr.Code {
	case ErrCodeValidation:
		return ExitValidation
	case ErrCodeNotFound:
		return ExitNotFound
	case ErrCodeConflict, ErrCodeCycle, ErrCodeVersionMismatch:
		return ExitConflict
	case ErrCodeGuardrailUserTask, ErrCodeGuardrailStaleTask, ErrCodeGuardrailComposite, ErrCodeGuardrailBlocked, ErrCodeProjectArchived,
		ErrCodeRateLimited:
		return ExitGuardrail
	case ErrCodeUnauthorized, ErrCodeAccessDenied:
		return ExitPermission
	default:
		return ExitGeneral
	}
}

func HTTPStatusFor(err error) int {
	if err == nil {
		return http.StatusOK
	}
	var appErr *AppError
	if !errors.As(err, &appErr) {
		return http.StatusInternalServerError
	}
	switch appErr.Code {
	case ErrCodeValidation:
		return http.StatusBadRequest
	case ErrCodeNotFound:
		return http.StatusNotFound
	case ErrCodeConflict, ErrCodeCycle, ErrCodeVersionMismatch:
		return http.StatusConflict
	case ErrCodeGuardrailUserTask, ErrCodeGuardrailStaleTask, ErrCodeGuardrailComposite, ErrCodeGuardrailBlocked, ErrCodeProjectArchived:
		return http.StatusUnprocessableEntity
	case ErrCodeRateLimited:
		return http.StatusTooManyRequests
	case ErrCodeUnauthorized:
		return http.StatusUnauthorized
	case ErrCodeAccessDenied, ErrCodeForbidden:
		return http.StatusForbidden
	default:
		return http.StatusInternalServerError
	}
}
