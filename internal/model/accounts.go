package model

// User is an account that owns projects. Every project belongs to exactly one user, and a
// user can see and change only their own projects. The built-in "local" user (ID 1) is the
// identity of the local CLI, the stdio MCP server and the web UI.
type User struct {
	ID          int64  `json:"id"`
	Handle      string `json:"handle"`
	DisplayName string `json:"display_name"`
	IsAdmin     bool   `json:"is_admin"`
	Disabled    bool   `json:"disabled"`
	DisabledAt  string `json:"disabled_at,omitempty"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// APIToken describes a bearer token without its secret. Only a SHA-256 digest of the token
// is stored; the plaintext is returned once, when the token is created.
type APIToken struct {
	ID         int64  `json:"id"`
	UserID     int64  `json:"user_id"`
	UserHandle string `json:"user"`
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	CreatedAt  string `json:"created_at"`
	LastUsedAt string `json:"last_used_at,omitempty"`
	ExpiresAt  string `json:"expires_at,omitempty"`
	RevokedAt  string `json:"revoked_at,omitempty"`
	Active     bool   `json:"active"`
	// WorkerTask and WorkerAgent are set on a worker token (PTM-335): it opens only that
	// task's worker profile, as that agent.
	WorkerTask  string `json:"worker_task,omitempty"`
	WorkerAgent string `json:"worker_agent,omitempty"`
}

// NewAPIToken is the result of creating a token: its metadata plus the plaintext secret,
// which cannot be retrieved again.
type NewAPIToken struct {
	APIToken
	Token string `json:"token"`
}
