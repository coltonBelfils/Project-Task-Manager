package model

import "encoding/json"

// Statuses of an expense tier change (PTM-332).
const (
	TierChangeApplied    = "applied"    // applied automatically
	TierChangePending    = "pending"    // would stop the model needing approval: waits for the user
	TierChangeApproved   = "approved"   // a pending change the user approved, now applied
	TierChangeRejected   = "rejected"   // a pending change the user turned down
	TierChangeSuperseded = "superseded" // a pending change the evidence no longer supports
)

// ExpenseTierChange is one entry in the audit trail of expense tier moves.
type ExpenseTierChange struct {
	ID         int64           `json:"id"`
	ProfileID  *int64          `json:"profile_id,omitempty"`
	ProjectKey string          `json:"project_key,omitempty"` // "" = a global profile
	Provider   string          `json:"provider"`
	ModelSlug  string          `json:"model_slug"`
	Effort     string          `json:"effort,omitempty"`
	FromTier   *int            `json:"from_tier,omitempty"` // nil = unknown
	ToTier     int             `json:"to_tier"`
	Status     string          `json:"status"`
	Evidence   json.RawMessage `json:"evidence"`
	CreatedAt  string          `json:"created_at"`
	DecidedAt  string          `json:"decided_at,omitempty"`
}

// ExpenseRecalibration reports one recalibration run.
type ExpenseRecalibration struct {
	Attempts int                 `json:"attempts"` // finished attempts considered
	Priced   int                 `json:"priced"`   // of those, with a known cost
	Changes  []ExpenseTierChange `json:"changes"`  // applied or pending in this run
}
