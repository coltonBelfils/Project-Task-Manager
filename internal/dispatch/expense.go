package dispatch

import (
	"math"
	"sort"

	"ptm/internal/model"
)

// Expense recalibration (PTM-332, spec §5.4 "Expense ladder"). A profile's expense tier is
// seeded from its cost_weight: list output price × effort scale. Once enough attempts have
// been priced, the tier follows what the model actually cost per attempt instead. Attempts
// are compared only with attempts on tasks of the same difficulty, so a model handed harder
// work does not look expensive for it.
//
// Within one difficulty, each slot's mean cost per attempt is divided by its cost_weight.
// The median of those ratios converts dollars per attempt back to the cost_weight scale.
// A slot's observed weight is then its cost divided by that scale, averaged over its
// difficulties and weighted by attempts. A slot that costs what its list price predicts
// keeps its weight, and so keeps its tier.

// ExpenseBounds are the cost_weight boundaries between tiers: a weight below ExpenseBounds[0]
// is E1, below [1] E2, and so on; at or above the last it is E5. They reproduce the seeded
// tiers of every default profile from its cost_weight.
var ExpenseBounds = [model.ExpenseMax - 1]float64{2, 9, 17.5, 27.5}

const (
	// ExpenseMinSamples is how many priced attempts a slot needs before its tier moves.
	ExpenseMinSamples = 8
	// ExpenseMinPeers is how many slots a difficulty needs, with priced attempts, before its
	// attempts count: a difficulty that only one model was given has nothing to compare.
	ExpenseMinPeers = 2
	// ExpenseHysteresis is how far past a tier boundary, as a factor, an observed weight must
	// be before the tier moves, so a slot near a boundary does not flap between two tiers.
	ExpenseHysteresis = 1.25
)

// TierFor returns the expense tier of a cost_weight. Zero is free.
func TierFor(weight float64) int {
	if weight <= 0 {
		return model.ExpenseFree
	}
	for i, b := range ExpenseBounds {
		if weight < b {
			return i + 1
		}
	}
	return model.ExpenseMax
}

// tierRange returns the cost_weight range [lo, hi) of a paid tier; hi is +Inf for the top one.
func tierRange(tier int) (lo, hi float64) {
	lo, hi = 0, math.Inf(1)
	if tier > 1 {
		lo = ExpenseBounds[tier-2]
	}
	if tier < model.ExpenseMax {
		hi = ExpenseBounds[tier-1]
	}
	return lo, hi
}

// SlotKey names one provider/model/effort candidate.
type SlotKey struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
}

// CostSample is one finished attempt's cost.
type CostSample struct {
	Slot       SlotKey
	Difficulty string // "" counts as medium, as the router treats it
	CostUSD    float64
}

// TierSlot is a slot's current placement in one profile. Several profiles (a global one and
// a project's override) may share a slot; they share its observed cost.
type TierSlot struct {
	ID         int64 // the profile's id, carried into its TierMove
	Slot       SlotKey
	Tier       *int    // nil: unknown
	CostWeight float64 // list-price estimate; 0 when unknown
}

// TierEvidence is what a proposed move rests on, kept in the audit trail.
type TierEvidence struct {
	Samples        int            `json:"samples"`
	ByDifficulty   map[string]int `json:"by_difficulty"`
	MeanCostUSD    float64        `json:"mean_cost_usd"`
	ObservedWeight float64        `json:"observed_weight"`
	ListWeight     float64        `json:"list_weight"`
	Hysteresis     float64        `json:"hysteresis"`
}

// TierMove is a slot whose observed cost puts it in another tier.
type TierMove struct {
	ID       int64
	Slot     SlotKey
	From     *int
	To       int
	Evidence TierEvidence
}

// ObservedWeights returns each slot's observed cost_weight and the evidence for it, from
// samples in difficulties that at least ExpenseMinPeers slots with a list weight were given.
// Slots without a list weight (CostWeight 0) still get an observed one; they do not set the scale.
func ObservedWeights(slots []TierSlot, samples []CostSample) map[SlotKey]TierEvidence {
	listWeight := map[SlotKey]float64{}
	for _, s := range slots {
		listWeight[s.Slot] = math.Max(listWeight[s.Slot], s.CostWeight)
	}
	type acc struct {
		n   int
		sum float64
	}
	cells := map[string]map[SlotKey]*acc{} // difficulty → slot → costs
	for _, s := range samples {
		if s.CostUSD < 0 || math.IsNaN(s.CostUSD) || math.IsInf(s.CostUSD, 0) {
			continue
		}
		d := s.Difficulty
		if d == "" {
			d = string(model.DifficultyMedium)
		}
		if cells[d] == nil {
			cells[d] = map[SlotKey]*acc{}
		}
		a := cells[d][s.Slot]
		if a == nil {
			a = &acc{}
			cells[d][s.Slot] = a
		}
		a.n++
		a.sum += s.CostUSD
	}
	type total struct {
		ev       TierEvidence
		weighted float64 // Σ n × observed weight
		cost     float64
	}
	totals := map[SlotKey]*total{}
	for d, bySlot := range cells {
		var ratios []float64
		for k, a := range bySlot {
			if w := listWeight[k]; w > 0 {
				ratios = append(ratios, a.sum/float64(a.n)/w)
			}
		}
		if len(ratios) < ExpenseMinPeers {
			continue
		}
		scale := median(ratios)
		if scale <= 0 {
			continue // every peer was free: there is nothing to scale by
		}
		for k, a := range bySlot {
			t := totals[k]
			if t == nil {
				t = &total{ev: TierEvidence{ByDifficulty: map[string]int{}}}
				totals[k] = t
			}
			t.ev.Samples += a.n
			t.ev.ByDifficulty[d] += a.n
			t.cost += a.sum
			t.weighted += a.sum / scale // n × (mean / scale)
		}
	}
	out := map[SlotKey]TierEvidence{}
	for k, t := range totals {
		ev := t.ev
		ev.MeanCostUSD = t.cost / float64(ev.Samples)
		ev.ObservedWeight = t.weighted / float64(ev.Samples)
		ev.ListWeight = listWeight[k]
		ev.Hysteresis = ExpenseHysteresis
		out[k] = ev
	}
	return out
}

func median(xs []float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// ProposeTierMoves returns the slots whose tier should change: those with at least
// ExpenseMinSamples comparable attempts whose observed weight lies outside their current
// tier's range by more than ExpenseHysteresis. A slot with an unknown tier moves as soon as
// it has enough samples. Moves come out in slot order, then profile id.
func ProposeTierMoves(slots []TierSlot, samples []CostSample) []TierMove {
	obs := ObservedWeights(slots, samples)
	var out []TierMove
	for _, s := range slots {
		ev, ok := obs[s.Slot]
		if !ok || ev.Samples < ExpenseMinSamples {
			continue
		}
		to := TierFor(ev.ObservedWeight)
		if s.Tier != nil {
			if to == *s.Tier || !pastHysteresis(*s.Tier, ev.ObservedWeight) {
				continue
			}
		}
		out = append(out, TierMove{ID: s.ID, Slot: s.Slot, From: s.Tier, To: to, Evidence: ev})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].Slot, out[j].Slot
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		if a.Effort != b.Effort {
			return a.Effort < b.Effort
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// pastHysteresis reports whether weight is far enough outside tier's range to leave it.
func pastHysteresis(tier int, weight float64) bool {
	if tier <= model.ExpenseFree {
		return weight > 0 // a free slot that turned out to cost something
	}
	lo, hi := tierRange(tier)
	return weight >= hi*ExpenseHysteresis || weight < lo/ExpenseHysteresis
}

// RemovesApproval reports whether moving a tier from → to stops a model needing approval
// under any of the given approval lines (dispatch_settings.approve_from_expense; above
// ExpenseMax means never). An unknown tier always needs approval.
func RemovesApproval(from *int, to int, lines []int) bool {
	for _, line := range lines {
		if line > model.ExpenseMax {
			continue
		}
		if (from == nil || *from >= line) && to < line {
			return true
		}
	}
	return false
}
