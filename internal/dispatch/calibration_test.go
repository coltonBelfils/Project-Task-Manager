package dispatch

import (
	"testing"

	"ptm/internal/model"
)

var (
	slotA = SlotKey{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"}
	slotB = SlotKey{Provider: "antigravity", Model: "gemini-4-hydrogen", Effort: "low"}
)

// outcomes returns n samples of slot at band: pass first-pass ones, fail failed ones, the rest
// done after a verify retry.
func outcomes(slot SlotKey, band int, diff string, n, pass, fail int, first bool) []OutcomeSample {
	var out []OutcomeSample
	for i := 0; i < n; i++ {
		out = append(out, OutcomeSample{Slot: slot, Band: band, Difficulty: diff, StartedAt: "2026-12-11T10:00:00Z",
			First: first, FirstPass: i < pass, Failed: i >= pass && i < pass+fail})
	}
	return out
}

func TestAttemptOutcome(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		a                         model.TaskAttempt
		firstPass, failed, counts bool
	}{
		{model.TaskAttempt{Outcome: model.AttemptDone, VerifyAttempts: 1, VerifyPassed: &yes}, true, false, true},
		{model.TaskAttempt{Outcome: model.AttemptDone}, true, false, true},
		{model.TaskAttempt{Outcome: model.AttemptDone, VerifyAttempts: 2, VerifyPassed: &yes}, false, false, true},
		{model.TaskAttempt{Outcome: model.AttemptDone, VerifyPassed: &no}, false, true, true},
		{model.TaskAttempt{Outcome: model.AttemptDone, Escalated: true}, false, true, true},
		{model.TaskAttempt{Outcome: model.AttemptEscalated}, false, true, true},
		{model.TaskAttempt{Outcome: model.AttemptReleased}, false, false, false},
		{model.TaskAttempt{Outcome: model.AttemptBlocked}, false, false, false},
		{model.TaskAttempt{Outcome: model.AttemptCancelled}, false, false, false},
	} {
		fp, f, ok := AttemptOutcome(c.a)
		if fp != c.firstPass || f != c.failed || ok != c.counts {
			t.Errorf("%+v: got %v %v %v", c.a, fp, f, ok)
		}
	}
}

func TestProposeBandMoves(t *testing.T) {
	slots := []PlacementSlot{{ID: 1, Slot: slotA, Band: 3}, {ID: 2, Slot: slotB, Band: 3}}

	// Below the sample minimum nothing moves, however bad the record.
	if mv := ProposeBandMoves(slots, outcomes(slotA, 3, "easy", BandMinSamples-1, 0, BandMinSamples-1, true)); len(mv) != 0 {
		t.Fatalf("moved below the minimum: %+v", mv)
	}

	// A sustained failure rate moves the profile down; near-perfect first passes move it up.
	samples := append(outcomes(slotA, 3, "easy", 10, 4, 5, true), outcomes(slotB, 3, "medium", 10, 9, 0, true)...)
	mv := ProposeBandMoves(slots, samples)
	if len(mv) != 2 || mv[0].ID != 1 || mv[0].To != 2 || mv[0].Reason != BandReasonFailing ||
		mv[1].ID != 2 || mv[1].To != 4 || mv[1].Reason != BandReasonEasyPass {
		t.Fatalf("moves = %+v", mv)
	}
	if ev := mv[0].Evidence; ev.Samples != 10 || ev.Failed != 5 || ev.FailRate != 0.5 || ev.ByDifficulty["easy"] != 10 {
		t.Fatalf("evidence = %+v", ev)
	}

	// A middling record holds.
	if mv := ProposeBandMoves(slots[:1], outcomes(slotA, 3, "easy", 10, 6, 2, true)); len(mv) != 0 {
		t.Fatalf("middling record moved: %+v", mv)
	}

	// Only attempts at the profile's current band, since its last move, count.
	moved := []PlacementSlot{{ID: 1, Slot: slotA, Band: 2, Since: "2026-12-11T11:00:00Z"}}
	old := outcomes(slotA, 2, "easy", 10, 10, 0, true) // before the move
	if mv := ProposeBandMoves(moved, append(old, outcomes(slotA, 3, "easy", 10, 10, 0, true)...)); len(mv) != 0 {
		t.Fatalf("stale or other-band evidence moved it: %+v", mv)
	}

	// A free profile is never moved above FreeBandCeiling; band 1 cannot go lower.
	free := []PlacementSlot{{ID: 3, Slot: slotA, Band: FreeBandCeiling, Free: true}, {ID: 4, Slot: slotB, Band: 1}}
	samples = append(outcomes(slotA, FreeBandCeiling, "easy", 10, 10, 0, true), outcomes(slotB, 1, "trivial", 10, 0, 10, true)...)
	if mv := ProposeBandMoves(free, samples); len(mv) != 0 {
		t.Fatalf("moved past a limit: %+v", mv)
	}
}

func learned(evs []StartBandEvidence, d model.Difficulty) StartBandEvidence {
	for _, ev := range evs {
		if ev.Difficulty == string(d) {
			return ev
		}
	}
	return StartBandEvidence{}
}

func TestLearnStartBands(t *testing.T) {
	// No data: every difficulty keeps its default.
	for _, ev := range LearnStartBands(nil, 0) {
		if ev.Learned != ev.Default || ev.Target != DefaultStartBandTarget {
			t.Fatalf("no data: %+v", ev)
		}
	}

	// Medium (default 4): band 2 passes 50% first time over enough tasks, band 3 passes 80%.
	// The lowest band meeting the target wins, not the default or a one-band step.
	var s []OutcomeSample
	s = append(s, outcomes(slotA, 2, "medium", 10, 5, 3, true)...)
	s = append(s, outcomes(slotA, 3, "medium", 10, 8, 0, true)...)
	s = append(s, outcomes(slotB, 4, "", 10, 9, 0, true)...) // unset difficulty counts as medium
	if ev := learned(LearnStartBands(s, 0.5), model.DifficultyMedium); ev.Learned != 2 || len(ev.Bands) != 3 {
		t.Fatalf("medium = %+v", ev)
	}
	// A stricter target skips band 2.
	if ev := learned(LearnStartBands(s, 0.75), model.DifficultyMedium); ev.Learned != 3 {
		t.Fatalf("medium at 0.75 = %+v", ev)
	}

	// Hard (default 5): bands 5 and 6 fail, band 8 passes: the learned band jumps to 8.
	s = append(outcomes(slotA, 5, "hard", 12, 3, 9, true), outcomes(slotA, 6, "hard", 10, 2, 8, true)...)
	s = append(s, outcomes(slotB, 8, "hard", 10, 7, 1, true)...)
	if ev := learned(LearnStartBands(s, 0), model.DifficultyHard); ev.Learned != 8 {
		t.Fatalf("hard = %+v", ev)
	}

	// Below the sample minimum a band does not count, so the default holds; retries (not First)
	// never count toward a starting band.
	s = append(outcomes(slotA, 1, "easy", StartBandMinSamples-1, StartBandMinSamples-1, 0, true),
		outcomes(slotA, 1, "easy", 20, 20, 0, false)...)
	if ev := learned(LearnStartBands(s, 0), model.DifficultyEasy); ev.Learned != 2 || ev.Default != 2 {
		t.Fatalf("easy = %+v", ev)
	}
}

// The router starts a task at its difficulty's learned band when the settings carry one.
func TestRouterUsesLearnedStartBand(t *testing.T) {
	in := RouteInput{Task: model.Task{Key: "X-1", Difficulty: model.DifficultyHard},
		Settings: model.DispatchSettings{StartBands: map[string]int{"hard": 8}}}
	if plan := Select(in); plan.Band != 8 {
		t.Fatalf("band = %d, reasons %v", plan.Band, plan.Reasons)
	}
	in.Settings.StartBands = map[string]int{"medium": 3}
	if plan := Select(in); plan.Band != DifficultyBand(model.DifficultyHard) {
		t.Fatalf("another difficulty's band applied: %d", plan.Band)
	}
	in.Task.Difficulty = "" // unset counts as medium
	if plan := Select(in); plan.Band != 3 {
		t.Fatalf("unset difficulty band = %d", plan.Band)
	}
}
