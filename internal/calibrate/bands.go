// Package calibrate learns model placement from finished attempts: which band a profile belongs
// in, which band a difficulty should start at, and which expense tier a model really costs. It
// is pure logic, shared by the store that applies it and the dispatch code that reads it.
package calibrate

import (
	"sort"
	"time"

	"ptm/internal/model"
)

// Band recalibration (PTM-320, spec §5.4 "Recalibration"). Two outputs come from the outcomes
// of dispatched attempts (task_attempts with a band, PTM-329):
//
//  1. Placement: a profile that keeps failing at its band moves down one band (easier work);
//     one that passes nearly everything first time moves up one band (harder work). The user
//     chose this direction in PTM-403. Only attempts made at the profile's current band since
//     its last move count, so a move needs fresh evidence and a profile does not flap.
//  2. Starting bands: for each difficulty, the lowest band whose first-pass rate on the tasks
//     that started there meets the project's target. Not a +1 step from the default: a band
//     below the default qualifies when it meets the target, and one above when the bands below
//     it miss it (PTM-317). The default target is 0.5, because a failed first run gets a
//     consult and a retry on the same band before anything climbs, so a band that passes half
//     its tasks first time can still be cheaper than starting higher.
//
// Bands no longer gate approval (PTM-327), so both kinds of change apply automatically and are
// logged with their evidence.

const (
	// BandMinSamples is how many attempts a profile needs at its current band before it moves.
	BandMinSamples = 10
	// BandFailHigh: a failure rate (escalated, or done after a failed verification or an
	// escalation) at or above this moves the profile down a band.
	BandFailHigh = 0.4
	// BandPassHigh: a first-pass rate at or above this moves the profile up a band.
	BandPassHigh = 0.9
	// FreeBandCeiling is the highest band a free profile (expense tier 0) may reach: free
	// tiers have rate limits and terms that make them unfit for the strong bands (PTM-308).
	FreeBandCeiling = 3
	// StartBandMinSamples is how many tasks must have started at a band, for one difficulty,
	// before that band's first-pass rate counts.
	StartBandMinSamples = 10
	// DefaultStartBandTarget is the first-pass rate a starting band must reach.
	DefaultStartBandTarget = model.DefaultStartBandTarget
)

// Placement move reasons.
const (
	BandReasonFailing  = "failing"   // failure rate at or above BandFailHigh: down a band
	BandReasonEasyPass = "easy_pass" // first-pass rate at or above BandPassHigh: up a band
)

// OutcomeSample is one finished dispatched attempt.
type OutcomeSample struct {
	Slot       model.SlotKey
	Band       int    // the band the attempt ran at, 1..9
	Difficulty string // "" counts as medium
	StartedAt  string // RFC 3339, to drop evidence older than a profile's last move
	// First marks the task's first dispatched attempt: its band is where the task started.
	First bool
	// FirstPass: done first time, without escalation or a failed verification.
	FirstPass bool
	// Failed: escalated, or failed a verification.
	Failed bool
}

// AttemptOutcome classifies a finished attempt for OutcomeSample. counted is false for an
// attempt that says nothing about the model's capability.
func AttemptOutcome(a model.TaskAttempt) (firstPass, failed, counted bool) {
	verifyFailed := a.VerifyPassed != nil && !*a.VerifyPassed
	switch a.Outcome {
	case model.AttemptDone:
		failed = a.Escalated || verifyFailed
		firstPass = !failed && a.VerifyAttempts <= 1
		return firstPass, failed, true
	case model.AttemptEscalated:
		return false, true, true
	}
	// Released, blocked and taken-over attempts are left out: a rate-limit failover releases,
	// and a worker that asks the user blocks, neither of which says the model was too weak.
	return false, false, false
}

// PlacementSlot is one profile's current placement.
type PlacementSlot struct {
	ID    int64
	Slot  model.SlotKey
	Band  int
	Free  bool   // expense tier 0: kept at or below FreeBandCeiling
	Since string // the profile's last band move (RFC 3339); older attempts do not count
}

// BandEvidence is what a placement move rests on, kept in the audit trail.
type BandEvidence struct {
	Samples       int            `json:"samples"`
	FirstPass     int            `json:"first_pass"`
	Failed        int            `json:"failed"`
	FirstPassRate float64        `json:"first_pass_rate"`
	FailRate      float64        `json:"fail_rate"`
	ByDifficulty  map[string]int `json:"by_difficulty"`
	Band          int            `json:"band"`
	Since         string         `json:"since,omitempty"`
	MinSamples    int            `json:"min_samples"`
	FailHigh      float64        `json:"fail_high"`
	PassHigh      float64        `json:"pass_high"`
}

// BandMove is a profile whose outcomes put it on another band.
type BandMove struct {
	ID       int64
	Slot     model.SlotKey
	From     int
	To       int
	Reason   string
	Evidence BandEvidence
}

// PlacementEvidence returns a profile's evidence at its current band since its last move.
func PlacementEvidence(s PlacementSlot, samples []OutcomeSample) BandEvidence {
	ev := BandEvidence{ByDifficulty: map[string]int{}, Band: s.Band, Since: s.Since,
		MinSamples: BandMinSamples, FailHigh: BandFailHigh, PassHigh: BandPassHigh}
	for _, o := range samples {
		if o.Slot != s.Slot || o.Band != s.Band || startedBefore(o.StartedAt, s.Since) {
			continue
		}
		ev.Samples++
		ev.ByDifficulty[model.DifficultyOrMedium(o.Difficulty)]++
		if o.FirstPass {
			ev.FirstPass++
		}
		if o.Failed {
			ev.Failed++
		}
	}
	if ev.Samples > 0 {
		ev.FirstPassRate = float64(ev.FirstPass) / float64(ev.Samples)
		ev.FailRate = float64(ev.Failed) / float64(ev.Samples)
	}
	return ev
}

// ProposeBandMoves returns the profiles to move one band: down when they keep failing, up when
// they pass nearly everything first time. A profile needs BandMinSamples attempts at its current
// band since its last move. A free profile never moves above FreeBandCeiling. Moves come out in
// profile id order.
func ProposeBandMoves(slots []PlacementSlot, samples []OutcomeSample) []BandMove {
	var out []BandMove
	for _, s := range slots {
		ev := PlacementEvidence(s, samples)
		if ev.Samples < BandMinSamples {
			continue
		}
		to, reason := s.Band, ""
		switch {
		case ev.FailRate >= BandFailHigh:
			to, reason = s.Band-1, BandReasonFailing
		case ev.FirstPassRate >= BandPassHigh:
			to, reason = s.Band+1, BandReasonEasyPass
		}
		if reason == "" || !model.ValidBand(to, false) || (s.Free && to > FreeBandCeiling) {
			continue
		}
		out = append(out, BandMove{ID: s.ID, Slot: s.Slot, From: s.Band, To: to, Reason: reason, Evidence: ev})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// BandRate is one starting band's record for a difficulty.
type BandRate struct {
	Band          int     `json:"band"`
	Started       int     `json:"started"`
	FirstPass     int     `json:"first_pass"`
	FirstPassRate float64 `json:"first_pass_rate"`
}

// StartBandEvidence is what a difficulty's learned starting band rests on.
type StartBandEvidence struct {
	Difficulty  string     `json:"difficulty"`
	Default     int        `json:"default_band"`
	Learned     int        `json:"learned_band"`
	Target      float64    `json:"target"`
	MinSamples  int        `json:"min_samples"`
	Bands       []BandRate `json:"bands"` // bands tasks of this difficulty started at, lowest first
	Explanation string     `json:"explanation"`
}

// Difficulties are the task difficulties starting bands are learned for, easiest first.
var Difficulties = []model.Difficulty{model.DifficultyTrivial, model.DifficultyEasy, model.DifficultyMedium,
	model.DifficultyHard, model.DifficultyExpert}

// LearnStartBands returns, for every difficulty, the lowest band whose first-pass rate on
// tasks that started there meets target, counting only bands with StartBandMinSamples starts.
// When no band qualifies the starting band stays at the default (DifficultyBand). target <= 0
// uses DefaultStartBandTarget.
func LearnStartBands(samples []OutcomeSample, target float64) []StartBandEvidence {
	if target <= 0 {
		target = DefaultStartBandTarget
	}
	type acc struct{ n, pass int }
	cells := map[string]map[int]*acc{}
	for _, o := range samples {
		if !o.First || !model.ValidBand(o.Band, false) {
			continue
		}
		d := model.DifficultyOrMedium(o.Difficulty)
		if cells[d] == nil {
			cells[d] = map[int]*acc{}
		}
		a := cells[d][o.Band]
		if a == nil {
			a = &acc{}
			cells[d][o.Band] = a
		}
		a.n++
		if o.FirstPass {
			a.pass++
		}
	}
	out := make([]StartBandEvidence, 0, len(Difficulties))
	for _, diff := range Difficulties {
		d := string(diff)
		ev := StartBandEvidence{Difficulty: d, Default: model.DifficultyBand(diff), Target: target,
			MinSamples: StartBandMinSamples, Bands: []BandRate{}}
		ev.Learned = ev.Default
		for b := model.BandMin; b <= model.BandMax; b++ {
			a := cells[d][b]
			if a == nil {
				continue
			}
			ev.Bands = append(ev.Bands, BandRate{Band: b, Started: a.n, FirstPass: a.pass,
				FirstPassRate: float64(a.pass) / float64(a.n)})
		}
		ev.Explanation = "no band has enough tasks meeting the target: the default holds"
		for _, r := range ev.Bands {
			if r.Started >= StartBandMinSamples && r.FirstPassRate >= target {
				ev.Learned = r.Band
				ev.Explanation = "lowest band with enough tasks whose first-pass rate meets the target"
				break
			}
		}
		out = append(out, ev)
	}
	return out
}

// startedBefore reports whether an attempt started before since; an empty since or an
// unreadable time keeps the attempt.
func startedBefore(started, since string) bool {
	if since == "" {
		return false
	}
	a, err1 := time.Parse(time.RFC3339Nano, started)
	b, err2 := time.Parse(time.RFC3339Nano, since)
	return err1 == nil && err2 == nil && a.Before(b)
}
