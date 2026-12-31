package model

import (
	"fmt"
	"strings"
)

// NoteAudience controls which agent role receives a note.
type NoteAudience string

const (
	NoteAudienceAll    NoteAudience = "all"
	NoteAudienceLead   NoteAudience = "lead"
	NoteAudienceWorker NoteAudience = "worker"
	NoteAudienceReview NoteAudience = "review"
)

// Valid reports whether a is a recognized NoteAudience.
func (a NoteAudience) Valid() bool {
	switch a {
	case NoteAudienceAll, NoteAudienceLead, NoteAudienceWorker, NoteAudienceReview:
		return true
	}
	return false
}

// NormalizeNoteAudience trims, lowercases, and defaults empty strings to "all".
func NormalizeNoteAudience(raw string) (NoteAudience, error) {
	v := NoteAudience(strings.ToLower(strings.TrimSpace(raw)))
	if v == "" {
		return NoteAudienceAll, nil
	}
	if !v.Valid() {
		return "", NewAppError(ErrCodeValidation,
			fmt.Sprintf("invalid note audience %q", raw),
			"Use all, lead, worker, or review.")
	}
	return v, nil
}

// Matches reports whether a note aimed at a should be shown to target.
func (a NoteAudience) Matches(target NoteAudience) bool {
	return a == "" || a == NoteAudienceAll || target == "" || target == NoteAudienceAll || a == target
}

// Note is a durable, task-independent piece of project or global memory: a convention, gotcha,
// engineering standard, architecture fact or decision context that agents should know.
type Note struct {
	ID         int64        `json:"id"`
	ProjectKey string       `json:"project_key,omitempty"`
	Global     bool         `json:"global,omitempty"`
	Audience   NoteAudience `json:"audience,omitempty"`
	BuiltinKey string       `json:"builtin_key,omitempty"`
	Customized bool         `json:"customized,omitempty"`
	Muted      bool         `json:"muted,omitempty"`
	Title      string       `json:"title"`
	Summary    string       `json:"summary,omitempty"`
	Body       string       `json:"body,omitempty"`
	Tags       []string     `json:"tags,omitempty"`
	FileRefs   []string     `json:"file_refs,omitempty"`
	Pinned     bool         `json:"pinned,omitempty"`
	Archived   bool         `json:"archived,omitempty"`
	AuthorRole string       `json:"author_role,omitempty"`
	CreatedAt  string       `json:"created_at"`
	UpdatedAt  string       `json:"updated_at"`
}
