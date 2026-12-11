package model

import "encoding/json"

// Band change kinds and statuses (PTM-320).
const (
	BandChangePlacement = "placement"  // a model profile moved one band
	BandChangeStartBand = "start_band" // a project's learned starting band for a difficulty
	BandChangeApplied   = "applied"    // applied automatically
	BandChangeSuggested = "suggested"  // a user-made profile: shown, not applied
)

// BandChange is one entry in the audit trail of band changes.
type BandChange struct {
	ID         int64           `json:"id"`
	Kind       string          `json:"kind"`
	ProfileID  *int64          `json:"profile_id,omitempty"`
	ProjectKey string          `json:"project_key,omitempty"` // "" = a global profile
	Provider   string          `json:"provider,omitempty"`
	ModelSlug  string          `json:"model_slug,omitempty"`
	Effort     string          `json:"effort,omitempty"`
	Difficulty string          `json:"difficulty,omitempty"` // start_band only
	FromBand   int             `json:"from_band"`
	ToBand     int             `json:"to_band"`
	Reason     string          `json:"reason,omitempty"`
	Status     string          `json:"status"`
	Evidence   json.RawMessage `json:"evidence"`
	CreatedAt  string          `json:"created_at"`
}

// ProjectStartBands is one project's starting band per difficulty with the evidence for it.
type ProjectStartBands struct {
	ProjectKey string          `json:"project_key"`
	Target     float64         `json:"target"`
	Evidence   json.RawMessage `json:"evidence"` // []dispatch.StartBandEvidence, easiest first
}

// BandRecalibration reports one band recalibration run.
type BandRecalibration struct {
	Attempts   int                 `json:"attempts"` // finished dispatched attempts considered
	Counted    int                 `json:"counted"`  // of those, with an outcome that says something about the model
	Changes    []BandChange        `json:"changes"`  // made in this run
	StartBands []ProjectStartBands `json:"start_bands"`
}
