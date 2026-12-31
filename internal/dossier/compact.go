// Package dossier turns a task's context dossier into what an agent reads: the compact dossier
// the MCP tools return and the brief a dispatched worker starts with (PTM-859). It knows
// nothing of MCP, the store or the dispatch engine.
package dossier

import (
	"fmt"
	"strings"

	"ptm/internal/model"
)

// Limits for the compact dossier (PTM-246). Prerequisite resolutions and comments are the
// long, repeated parts of a full dossier; the task's own description, acceptance criteria
// and file refs are never cut.
const (
	compactResolutionRunes = 400
	compactCommentRunes    = 300
	MaxComments            = 3
)

// Compact is the token-budgeted context ptm_start {compact: true} and
// ptm_show {detail: "compact"} return: what a fresh session needs to do the task and no
// more. Pointers are "KEY title" strings; full text stays one ptm_show away.
type Compact struct {
	Project       string           `json:"project"`
	Task          CompactTask      `json:"task"`
	Ancestors     []string         `json:"ancestors,omitempty"`
	Children      []string         `json:"children,omitempty"`
	Prerequisites []CompactPrereq  `json:"prerequisites,omitempty"`
	Unblocks      []string         `json:"unblocks,omitempty"`
	References    []string         `json:"references,omitempty"`
	Comments      []CompactComment `json:"comments,omitempty"`
	OlderComments int              `json:"older_comments,omitempty"`
	StaleWhen     []string         `json:"stale_when,omitempty"`
	MakesStale    []string         `json:"makes_stale,omitempty"`
	Notes         []CompactNote    `json:"notes,omitempty"`
	NoteTitles    []string         `json:"note_titles,omitempty"`
	Attempts      int              `json:"attempts,omitempty"`
	Truncated     string           `json:"truncated,omitempty"`
}

type CompactTask struct {
	Key                string                `json:"key"`
	Title              string                `json:"title"`
	Kind               model.Kind            `json:"kind"`
	Status             model.Status          `json:"status"`
	EffectiveState     model.EffectiveState  `json:"effective_state"`
	Priority           model.Priority        `json:"priority"`
	Difficulty         model.Difficulty      `json:"difficulty,omitempty"`
	ParentKey          string                `json:"parent_key,omitempty"`
	ClaimedBy          string                `json:"claimed_by,omitempty"`
	Description        string                `json:"description,omitempty"`
	AcceptanceCriteria string                `json:"acceptance_criteria,omitempty"`
	FileRefs           []string              `json:"file_refs,omitempty"`
	VerifyCmds         []string              `json:"verify_cmds,omitempty"`
	FileScopePolicy    model.FileScopePolicy `json:"file_scope_policy,omitempty"`
	Tags               []string              `json:"tags,omitempty"`
	BlockedReason      string                `json:"blocked_reason,omitempty"`
	WaitError          string                `json:"wait_error,omitempty"` // why its external wait cannot be checked
	NeedsUpdateReason  string                `json:"needs_update_reason,omitempty"`
	Resolution         string                `json:"resolution,omitempty"`
}

type CompactPrereq struct {
	Key        string       `json:"key"`
	Title      string       `json:"title"`
	Status     model.Status `json:"status"`
	Via        string       `json:"via,omitempty"`
	Resolution string       `json:"resolution,omitempty"`
}

type CompactComment struct {
	Author string `json:"author"`
	At     string `json:"at"`
	Body   string `json:"body"`
}

type CompactNote struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

// Shape builds the compact dossier for interactive/lead sessions.
func Shape(d model.ContextDossier, includeNotes bool, seen func(model.Note) bool) (Compact, []model.Note) {
	return ShapeForAudience(d, includeNotes, seen, model.NoteAudienceLead)
}

// ShapeForAudience builds the compact dossier filtered to notes matching target audience.
// Only notes that share a file or tag with the task come in full (pinned-only notes are
// ptm_next's job), and not those seen reports as already shown to the reader (nil: none were);
// the rest are note_titles. It also returns the notes it gave in full, for the caller to remember.
func ShapeForAudience(d model.ContextDossier, includeNotes bool, seen func(model.Note) bool, target model.NoteAudience) (Compact, []model.Note) {
	t := d.Task
	out := Compact{
		Project: d.Project.Key,
		Task: CompactTask{
			Key: t.Key, Title: t.Title, Kind: t.Kind, Status: t.Status, EffectiveState: t.EffectiveState,
			Priority: t.Priority, Difficulty: t.Difficulty, ParentKey: t.ParentKey, ClaimedBy: t.ClaimedBy,
			Description: t.Description, AcceptanceCriteria: t.AcceptanceCriteria, FileRefs: t.FileRefs,
			VerifyCmds: t.VerifyCmds, FileScopePolicy: t.FileScopePolicy, Tags: t.Tags,
			BlockedReason: t.BlockedReason, NeedsUpdateReason: t.NeedsUpdateReason, Resolution: t.Resolution,
		},
	}
	if t.WaitCheck != nil {
		out.Task.WaitError = t.WaitCheck.LastError
	}
	truncated := false
	clip := func(s string, n int) string {
		c, cut := ClipRunes(s, n)
		truncated = truncated || cut
		return c
	}

	for _, a := range d.Ancestors {
		out.Ancestors = append(out.Ancestors, a.Key+" "+a.Title)
	}
	for _, c := range d.Children {
		out.Children = append(out.Children, fmt.Sprintf("%s [%s] %s", c.Key, c.EffectiveState, c.Title))
	}
	addPrereq := func(r model.TaskRef) {
		p := CompactPrereq{Key: r.Key, Title: r.Title, Status: r.Status, Resolution: clip(r.Resolution, compactResolutionRunes)}
		if r.Inherited {
			p.Via = r.ViaKey
		}
		out.Prerequisites = append(out.Prerequisites, p)
	}
	for _, r := range d.OwnDependencies {
		addPrereq(r)
	}
	for _, r := range d.InheritedDeps {
		addPrereq(r)
	}
	for _, r := range d.Unblocks {
		out.Unblocks = append(out.Unblocks, r.Key+" "+r.Title)
	}
	for _, r := range d.References {
		out.References = append(out.References, fmt.Sprintf("%s %s [%s] %s", r.RelationType, r.ToKey, r.ToStatus, r.ToTitle))
	}
	for _, r := range d.ReferencedBy {
		out.References = append(out.References, fmt.Sprintf("%s from %s [%s] %s", r.RelationType, r.FromKey, r.FromStatus, r.FromTitle))
	}

	comments := d.Comments
	if len(comments) > MaxComments {
		out.OlderComments = len(comments) - MaxComments
		comments = comments[len(comments)-MaxComments:]
		truncated = true
	}
	for _, c := range comments {
		author := c.AuthorName
		if author == "" {
			author = string(c.AuthorRole)
		}
		out.Comments = append(out.Comments, CompactComment{Author: author, At: dateOnly(c.CreatedAt), Body: clip(c.Body, compactCommentRunes)})
	}

	for _, r := range d.StaleWhen {
		out.StaleWhen = append(out.StaleWhen, r.WhenKey+": "+r.Reason)
	}
	for _, r := range d.MakesStale {
		out.MakesStale = append(out.MakesStale, r.TargetKey+": "+r.Reason)
	}

	var shown []model.Note
	for _, n := range d.Notes {
		if !n.Audience.Matches(target) {
			continue
		}
		overlaps := model.NoteOverlapsTask(n, t.Tags, t.FileRefs)
		if includeNotes && overlaps && (seen == nil || !seen(n)) {
			out.Notes = append(out.Notes, CompactNote{ID: n.ID, Title: n.Title, Body: n.Body})
			shown = append(shown, n)
			continue
		}
		label := fmt.Sprintf("#%d %s", n.ID, n.Title)
		if n.Pinned {
			label += " (pinned)"
		}
		out.NoteTitles = append(out.NoteTitles, label)
	}

	if d.Telemetry != nil && d.Telemetry.AttemptCount > 1 {
		out.Attempts = d.Telemetry.AttemptCount
	}
	if truncated {
		out.Truncated = `Long resolutions or comments were cut or left out. Read a task in full with ptm_show {task, detail: "full"}.`
	}
	return out, shown
}

// ClipRunes cuts s to about n runes at a word boundary, marking the cut with "…".
func ClipRunes(s string, n int) (string, bool) {
	r := []rune(s)
	if len(r) <= n {
		return s, false
	}
	cut := string(r[:n])
	if i := strings.LastIndexAny(cut, " \n\t"); i > n/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " \n\t.,;:") + "…", true
}

// dateOnly keeps the YYYY-MM-DD part of an RFC 3339 timestamp.
func dateOnly(ts string) string {
	if len(ts) >= 10 {
		return ts[:10]
	}
	return ts
}
