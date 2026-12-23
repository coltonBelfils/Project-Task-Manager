package model

import "encoding/json"

// ReviewPending is Task.Review of a task that waits for the user to accept or reject it
// (PTM-934). Its status is cancelled until then, so nothing treats it as work.
const ReviewPending = "pending"

// StatusFilterInReview filters a task list for tasks in review. It is not a status of its own.
const StatusFilterInReview Status = "in_review"

// ValidFilter reports whether a task list can be filtered by s.
func (s Status) ValidFilter() bool { return s.Valid() || s == StatusFilterInReview }

// StatusFilterHint names the values ValidFilter accepts.
const StatusFilterHint = "Valid: todo, in_progress, blocked, done, cancelled, in_review."

// FeedbackCategories lists what feedback about ptm can be about, most specific first.
var FeedbackCategories = []string{"ergonomics", "efficiency", "missing_capability", "docs", "error_message", "bug", "praise", "other"}

// FeedbackSeverities say how much the problem cost the reporter.
var FeedbackSeverities = []string{"low", "medium", "high"}

// Size limits of feedback. It should be short and concrete; the caps also keep a misbehaving
// client from filling the database.
const (
	MaxFeedbackSummary = 200  // runes
	MaxFeedbackText    = 4000 // runes, for details, suggestion and example
	MaxFeedbackContext = 8192 // bytes of JSON
	MaxFeedbackField   = 100  // runes, for tool, names, project key
)

// NewFeedback is what an agent or a person reports about ptm. Category and Summary are required.
type NewFeedback struct {
	AuthorRole    string
	AuthorName    string
	ClientName    string
	ClientVersion string
	ProjectKey    string // where the reporter was working, as context only
	Category      string
	Tool          string
	Severity      string
	Summary       string
	Details       string
	Suggestion    string
	Example       string
	Context       json.RawMessage // a JSON object
}

// Feedback is a stored report. TaskKey is empty while no project receives feedback, and for a
// reporter whose project it is not.
type Feedback struct {
	ID      int64  `json:"id"`
	TaskKey string `json:"task,omitempty"`
	Count   int    `json:"count"`
}

// FeedbackReport is a stored report as the user reviews it.
type FeedbackReport struct {
	Feedback
	Reporter      string          `json:"reporter"` // handle of the user whose agent sent it
	AuthorName    string          `json:"author_name,omitempty"`
	ClientName    string          `json:"client_name,omitempty"`
	ClientVersion string          `json:"client_version,omitempty"`
	ProjectKey    string          `json:"project_key,omitempty"` // where the reporter was working
	Category      string          `json:"category"`
	Tool          string          `json:"tool,omitempty"`
	Severity      string          `json:"severity"`
	Summary       string          `json:"summary"`
	Details       string          `json:"details,omitempty"`
	Suggestion    string          `json:"suggestion,omitempty"`
	Example       string          `json:"example,omitempty"`
	Context       json.RawMessage `json:"context,omitempty"`
	CreatedAt     string          `json:"created_at"`
	UpdatedAt     string          `json:"updated_at"`
}

// HasStatus reports whether a list filtered by s keeps t. A task in review has only that status:
// the stored one is a placeholder.
func (t Task) HasStatus(s Status) bool {
	if t.Review != "" || s == StatusFilterInReview {
		return t.Review != "" && s == StatusFilterInReview
	}
	return t.Status == s
}
