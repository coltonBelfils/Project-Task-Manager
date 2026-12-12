package model

// Note is a durable, task-independent piece of project memory: a convention, gotcha,
// architecture fact or decision context that agents should know when working on the project.
type Note struct {
	ID         int64    `json:"id"`
	ProjectKey string   `json:"project_key"`
	Title      string   `json:"title"`
	Summary    string   `json:"summary,omitempty"`
	Body       string   `json:"body,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	FileRefs   []string `json:"file_refs,omitempty"`
	Pinned     bool     `json:"pinned,omitempty"`
	Archived   bool     `json:"archived,omitempty"`
	AuthorRole string   `json:"author_role,omitempty"`
	CreatedAt  string   `json:"created_at"`
	UpdatedAt  string   `json:"updated_at"`
}
