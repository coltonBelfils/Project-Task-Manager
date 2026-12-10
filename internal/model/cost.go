package model

// Cost basis: how a cost_usd was arrived at.
const (
	CostReported = "reported"            // what the provider charged (paid APIs)
	CostEstimate = "list_price_estimate" // tokens at list price; not money paid on a subscription
	CostUnpriced = "unpriced"            // no price for the model, so no cost
)

// ModelPrice is a list price in US dollars per million tokens. Model "*" prices every model
// of Provider; an empty Provider matches any provider.
type ModelPrice struct {
	Provider   string  `json:"provider,omitempty"`
	Model      string  `json:"model"`
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheWrite float64 `json:"cache_write"`
	CacheRead  float64 `json:"cache_read"`
	Source     string  `json:"source,omitempty"` // "default" or "user"
	UpdatedAt  string  `json:"updated_at,omitempty"`
}
