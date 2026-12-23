package model

import "strings"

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

// CostReport totals task attempts per provider, model and effort level (PTM-333): tokens by
// class, cost split by basis, cost per finished task, and the model's current expense tier,
// with the history of tier moves.
type CostReport struct {
	CostRowStats
	Rows []CostRow `json:"rows"`
	// UnpricedModels are the models with tokens but no price, most tokens first. They cover all
	// usage here, also outside any attempt.
	UnpricedModels []UnpricedModel `json:"unpriced_models,omitempty"`
	// TierChanges are the latest expense tier moves that apply here, newest first.
	TierChanges []ExpenseTierChange `json:"tier_changes"`
	// Note says how to read the dollar figures.
	Note string `json:"note"`
}

// UnpricedModel is a model's usage that has no price, so its cost is unknown.
type UnpricedModel struct {
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model,omitempty"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CachedTokens     int64  `json:"cached_tokens"` // cache reads
	CacheWriteTokens int64  `json:"cache_write_tokens"`
}

// Tokens is every token of the usage, of any class.
func (u UnpricedModel) Tokens() int64 {
	return u.InputTokens + u.OutputTokens + u.CachedTokens + u.CacheWriteTokens
}

// Name is the usage's "provider/model".
func (u UnpricedModel) Name() string {
	if name := strings.Trim(u.Provider+"/"+u.Model, "/"); name != "" {
		return name
	}
	return "unknown"
}

// DaySpend is what the user's models cost on one day, and the usage that sum leaves out because
// it has no price.
type DaySpend struct {
	USD      float64
	Unpriced []UnpricedModel
}

// CostRow is one provider/model/effort group of attempts.
type CostRow struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	CostRowStats
	// ExpenseTier is the matching model profile's current tier (nil: no profile or unknown);
	// PendingTier is a move waiting for the user.
	ExpenseTier *int `json:"expense_tier,omitempty"`
	PendingTier *int `json:"pending_tier,omitempty"`
}

// CostRowStats are the measures of a group of attempts. ReportedUSD sums attempts priced from
// provider charges; EstimatedUSD sums those with any part at list price, which on a
// subscription is a quota-use proxy, not money paid. Unpriced attempts add to neither.
type CostRowStats struct {
	Attempts         int      `json:"attempts"`
	Done             int      `json:"done"` // attempts that finished their task
	InputTokens      int64    `json:"input_tokens"`
	OutputTokens     int64    `json:"output_tokens"`
	CachedTokens     int64    `json:"cached_tokens"` // cache reads
	CacheWriteTokens int64    `json:"cache_write_tokens"`
	ReportedUSD      *float64 `json:"reported_usd,omitempty"`
	EstimatedUSD     *float64 `json:"estimated_usd,omitempty"`
	Unpriced         int      `json:"unpriced,omitempty"` // attempts with tokens but no price
	// CostPerDone is (reported + estimated) / Done: what each finished task took, failed
	// attempts included. A lower bound when Unpriced > 0.
	CostPerDone *float64 `json:"cost_per_done,omitempty"`
}

// CostReportNote explains the dollar figures in a CostReport.
const CostReportNote = "reported_usd is what paid APIs charged. estimated_usd is tokens at list price: on a subscription it shows how heavily a model draws on quota, not money spent. Unpriced attempts have no cost, so cost_per_done is then a lower bound."
