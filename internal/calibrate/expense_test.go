package calibrate

import (
	"math"
	"testing"

	"ptm/internal/model"
)

func ip(i int) *int { return &i }

var (
	cheap = model.SlotKey{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"}     // weight 0.25, E1
	mid   = model.SlotKey{Provider: "claude", Model: "claude-sonnet-5-5", Effort: "medium"} // weight 10, E3
	dear  = model.SlotKey{Provider: "claude", Model: "claude-opus-5-5", Effort: "high"}     // weight 30, E5
)

func ladderSlots() []TierSlot {
	return []TierSlot{
		{Slot: cheap, Tier: ip(1), CostWeight: 0.25},
		{Slot: mid, Tier: ip(3), CostWeight: 10},
		{Slot: dear, Tier: ip(5), CostWeight: 30},
	}
}

func samples(slot model.SlotKey, diff string, n int, cost float64) []CostSample {
	out := make([]CostSample, n)
	for i := range out {
		out[i] = CostSample{Slot: slot, Difficulty: diff, CostUSD: cost}
	}
	return out
}

// Costs that match list price keep every tier.
func TestProposeHoldsWhenCostMatchesList(t *testing.T) {
	var s []CostSample
	s = append(s, samples(cheap, "easy", 20, 0.025)...)
	s = append(s, samples(mid, "easy", 20, 1.0)...)
	s = append(s, samples(dear, "easy", 20, 3.0)...)
	if moves := ProposeTierMoves(ladderSlots(), s); len(moves) != 0 {
		t.Fatalf("moves %+v", moves)
	}
}

// Below the sample minimum a slot holds, however far off its cost is; at the minimum it moves.
func TestProposeHoldsBelowSampleMinimum(t *testing.T) {
	base := append(samples(cheap, "easy", 20, 0.025), samples(dear, "easy", 20, 3.0)...)
	// Sonnet costs as much per attempt as Opus: weight 30, E5.
	few := append(base, samples(mid, "easy", ExpenseMinSamples-1, 3.0)...)
	if moves := ProposeTierMoves(ladderSlots(), few); len(moves) != 0 {
		t.Fatalf("moved below the sample minimum: %+v", moves)
	}
	enough := append(base, samples(mid, "easy", ExpenseMinSamples, 3.0)...)
	moves := ProposeTierMoves(ladderSlots(), enough)
	if len(moves) != 1 || moves[0].Slot != mid || *moves[0].From != 3 || moves[0].To != 5 {
		t.Fatalf("moves %+v", moves)
	}
	ev := moves[0].Evidence
	if ev.Samples != ExpenseMinSamples || ev.ByDifficulty["easy"] != ExpenseMinSamples ||
		math.Abs(ev.ObservedWeight-30) > 1e-9 || ev.ListWeight != 10 || math.Abs(ev.MeanCostUSD-3) > 1e-9 {
		t.Fatalf("evidence %+v", ev)
	}
}

// A weight just past a boundary does not move the tier; one past it by the hysteresis does.
// Moving back needs the same margin on the other side, so a slot does not flap.
func TestProposeHysteresisAtBoundary(t *testing.T) {
	// Scale: cheap and dear cost exactly list, so $0.1 per attempt = weight 1.
	base := append(samples(cheap, "easy", 20, 0.025), samples(dear, "easy", 20, 3.0)...)
	at := func(weight float64, tier int) []TierMove {
		slots := ladderSlots()
		slots[1].Tier = ip(tier)
		return ProposeTierMoves(slots, append(base, samples(mid, "easy", 10, weight/10)...))
	}
	// E3's upper boundary is 17.5.
	if m := at(18, 3); len(m) != 0 {
		t.Fatalf("moved just past the boundary: %+v", m)
	}
	if m := at(17.5*ExpenseHysteresis+0.1, 3); len(m) != 1 || m[0].To != 4 {
		t.Fatalf("did not move past the hysteresis: %+v", m)
	}
	// Now in E4: 17 is below E4's lower boundary but inside the margin, so it stays.
	if m := at(17, 4); len(m) != 0 {
		t.Fatalf("flapped back: %+v", m)
	}
	if m := at(17.5/ExpenseHysteresis-0.1, 4); len(m) != 1 || m[0].To != 3 {
		t.Fatalf("did not move back down: %+v", m)
	}
}

// Attempts are compared within difficulty: a model given only expert work costs more per
// attempt than one given easy work, but that is the work, not the model.
func TestProposeComparesWithinDifficulty(t *testing.T) {
	var s []CostSample
	// On easy work sonnet costs its list price relative to haiku.
	s = append(s, samples(cheap, "easy", 20, 0.025)...)
	s = append(s, samples(mid, "easy", 20, 1.0)...)
	// On expert work everything costs 10× more, and opus mostly gets expert work.
	s = append(s, samples(mid, "expert", 20, 10)...)
	s = append(s, samples(dear, "expert", 20, 30)...)
	if moves := ProposeTierMoves(ladderSlots(), s); len(moves) != 0 {
		t.Fatalf("penalised harder work: %+v", moves)
	}
	// A difficulty only one model was given has nothing to compare and is ignored.
	lone := samples(dear, "hard", 50, 100)
	if moves := ProposeTierMoves(ladderSlots(), append(s, lone...)); len(moves) != 0 {
		t.Fatalf("used an uncompared difficulty: %+v", moves)
	}
}

// A slot with an unknown tier, or no list price, gets one once it has enough samples.
func TestProposeUnknownTier(t *testing.T) {
	custom := model.SlotKey{Provider: "openai_compat", Model: "local-thing", Effort: ""}
	slots := append(ladderSlots(), TierSlot{Slot: custom})
	s := append(samples(cheap, "medium", 20, 0.025), samples(dear, "", 20, 3.0)...)
	s = append(s, samples(custom, "medium", ExpenseMinSamples, 0.5)...) // weight 5: E2
	moves := ProposeTierMoves(slots, s)
	if len(moves) != 1 || moves[0].From != nil || moves[0].To != 2 {
		t.Fatalf("moves %+v", moves)
	}
}

func TestRemovesApproval(t *testing.T) {
	for _, c := range []struct {
		from  *int
		to    int
		lines []int
		want  bool
	}{
		{ip(5), 4, []int{5}, true},
		{ip(4), 5, []int{5}, false},   // adds approval
		{ip(5), 4, []int{6}, false},   // the line is "never"
		{ip(4), 3, []int{5, 4}, true}, // a project with a lower line
		{nil, 4, []int{5}, true},      // unknown always asks
		{nil, model.ExpenseMax, []int{5}, false},
		{ip(3), 2, []int{5}, false},
	} {
		if got := RemovesApproval(c.from, c.to, c.lines); got != c.want {
			t.Errorf("RemovesApproval(%v, %d, %v) = %v", c.from, c.to, c.lines, got)
		}
	}
}
