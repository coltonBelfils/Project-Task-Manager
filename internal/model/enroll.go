package model

// Status values for device-code ptm-link enrollment requests.
const (
	EnrollPending  = "pending"
	EnrollApproved = "approved"
	EnrollDenied   = "denied"
	EnrollClaimed  = "claimed"
	EnrollExpired  = "expired"
)

// LinkEnrollment is a pending or decided device-code enrollment request. It never carries the
// poll token, its hash, or any minted API token.
type LinkEnrollment struct {
	ID            int64  `json:"id"`
	UserCode      string `json:"user_code"`
	Machine       string `json:"machine"`
	OS            string `json:"os,omitempty"`
	Arch          string `json:"arch,omitempty"`
	ClientAddr    string `json:"client_addr,omitempty"`
	Status        string `json:"status"`
	TokenName     string `json:"token_name,omitempty"`
	ApprovedBy    string `json:"approved_by,omitempty"`
	IssuedTokenID *int64 `json:"issued_token_id,omitempty"`
	CreatedAt     string `json:"created_at"`
	ExpiresAt     string `json:"expires_at"`
	DecidedAt     string `json:"decided_at,omitempty"`
	ClaimedAt     string `json:"claimed_at,omitempty"`
}

// StartEnrollmentResult is returned once by POST /v1/link/enroll. PollToken is shown only here.
type StartEnrollmentResult struct {
	ID              int64  `json:"id"`
	UserCode        string `json:"user_code"`
	PollToken       string `json:"poll_token"`
	Machine         string `json:"machine"`
	ExpiresAt       string `json:"expires_at"`
	PollIntervalSec int    `json:"poll_interval_sec"`
	ApproveURL      string `json:"approve_url,omitempty"`
}

// PollEnrollmentResult is returned by POST /v1/link/enroll/poll. Token is minted and returned
// exactly once when status transitions from approved to claimed.
type PollEnrollmentResult struct {
	Status    string `json:"status"`
	Token     string `json:"token,omitempty"`
	Prefix    string `json:"prefix,omitempty"`
	Handle    string `json:"handle,omitempty"`
	TokenName string `json:"token_name,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
}
