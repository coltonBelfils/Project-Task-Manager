package dispatch

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"ptm/internal/calibrate"
	"ptm/internal/model"
)

// sampledKey returns a task key that ExploreSampled puts in (want) or out of the fraction rate.
func sampledKey(t *testing.T, rate float64, want bool) string {
	t.Helper()
	for i := 1; i < 10000; i++ {
		k := fmt.Sprintf("PTM-%d", i)
		if ExploreSampled(k, rate) == want {
			return k
		}
	}
	t.Fatalf("no key with sampled=%v at rate %v", want, rate)
	return ""
}

func exploreInput(t *testing.T, d model.Difficulty, sampled bool) RouteInput {
	in := baseInput(readyTask(d))
	in.Settings.ExploreRate, in.Settings.ExploreDailyCap = 0.1, 3
	in.Task.Key = sampledKey(t, in.Settings.ExploreRate, sampled)
	in.Explore = true
	return in
}

func TestExploreSampled(t *testing.T) {
	if ExploreSampled("PTM-1", 0) {
		t.Fatal("rate 0 sampled a task")
	}
	n := 0
	for i := 0; i < 2000; i++ {
		k := fmt.Sprintf("X-%d", i)
		first, second := ExploreSampled(k, 0.1), ExploreSampled(k, 0.1)
		if first != second {
			t.Fatal("sampling is not deterministic")
		}
		if ExploreSampled(k, 0.1) {
			n++
		}
	}
	if n < 120 || n > 280 { // about 10% of 2000
		t.Fatalf("sampled %d of 2000 at rate 0.1", n)
	}
}

func TestSelectExploresOneBandLower(t *testing.T) {
	joined := func(p Plan) string { return strings.Join(p.Reasons, "|") }

	// A sampled first dispatch of a hard task (band 5) starts at band 4 and says so.
	in := exploreInput(t, model.DifficultyHard, true)
	p := Select(in)
	if p.Deferred || p.Band != 4 || p.ExploredFrom != 5 || !strings.Contains(joined(p), "exploring") {
		t.Fatalf("explored plan = %+v", p)
	}
	for _, c := range p.Candidates {
		if c.Profile.Band != 4 {
			t.Fatalf("candidate from band %d", c.Profile.Band)
		}
	}

	// From a learned starting band too: hard learned at 7 explores band 6.
	in.Settings.StartBands = map[string]int{"hard": 7}
	if p := Select(in); p.Band != 6 || p.ExploredFrom != 7 {
		t.Fatalf("explored from learned band = %+v", p)
	}

	// Each guard keeps the task at its starting band, with ExploredFrom unset.
	cases := []struct {
		name   string
		mut    func(*RouteInput)
		band   int
		reason string
	}{
		{"not a first dispatch", func(in *RouteInput) { in.Explore = false }, 5, ""},
		{"not sampled", func(in *RouteInput) { in.Task.Key = sampledKey(t, 0.1, false) }, 5, ""},
		{"rate 0", func(in *RouteInput) { in.Settings.ExploreRate = 0 }, 5, ""},
		{"cap 0", func(in *RouteInput) { in.Settings.ExploreDailyCap = 0 }, 5, ""},
		{"daily cap spent", func(in *RouteInput) { in.ExploredToday = 3 }, 5, "daily cap"},
		{"escalation floor", func(in *RouteInput) { in.MinBand = 5 }, 5, ""},
		{"lower band has no profile", func(in *RouteInput) {
			var ps []model.ModelProfile
			for _, p := range in.Profiles {
				if p.Band != 4 {
					ps = append(ps, p)
				}
			}
			in.Profiles = ps
		}, 5, "no candidate now (NO_BAND_CANDIDATES)"},
		{"lower band short on quota", func(in *RouteInput) {
			in.Headroom = Headroom{}
			for _, p := range in.Profiles {
				if p.Band == 4 {
					in.Headroom[model.QuotaPool(p.Provider, p.ModelSlug)] = 0.1
				}
			}
		}, 5, "quota headroom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := exploreInput(t, model.DifficultyHard, true)
			tc.mut(&in)
			p := Select(in)
			if p.Deferred || p.Band != tc.band || p.ExploredFrom != 0 {
				t.Fatalf("plan = %+v, want band %d unexplored", p, tc.band)
			}
			if tc.reason != "" && !strings.Contains(joined(p), tc.reason) {
				t.Fatalf("reasons %v lack %q", p.Reasons, tc.reason)
			}
			if tc.reason == "" && strings.Contains(joined(p), "xplor") {
				t.Fatalf("reasons mention exploration: %v", p.Reasons)
			}
		})
	}

	// Bands 1-2 need a worker-ready task: easy (band 2) explores band 1 when ready; a task that
	// is not ready was raised to band 4 for readiness, which is not a starting band to explore.
	if p := Select(exploreInput(t, model.DifficultyEasy, true)); p.Band != 1 || p.ExploredFrom != 2 {
		t.Fatalf("ready easy = %+v", p)
	}
	notReady := exploreInput(t, model.DifficultyEasy, true)
	notReady.Task.VerifyCmds, notReady.Task.AcceptanceCriteria = nil, "works"
	if p := Select(notReady); p.Band != readinessBand || p.ExploredFrom != 0 {
		t.Fatalf("not ready easy = %+v", p)
	}
	// Trivial starts at band 1: there is nothing lower.
	if p := Select(exploreInput(t, model.DifficultyTrivial, true)); p.Band != 1 || p.ExploredFrom != 0 {
		t.Fatalf("trivial = %+v", p)
	}
}

// Exploration is what lets a learned starting band fall: with only the default band's starts,
// LearnStartBands keeps hard at 5; once explored tasks that started at band 4 meet the target,
// hard's starting band drops to 4, and the router then explores band 3 from there.
func TestExplorationLowersLearnedStartBand(t *testing.T) {
	starts := func(band, n, pass int) (out []calibrate.OutcomeSample) {
		for i := range n {
			out = append(out, calibrate.OutcomeSample{Band: band, Difficulty: "hard", First: true, FirstPass: i < pass})
		}
		return out
	}
	learned := func(samples []calibrate.OutcomeSample) calibrate.StartBandEvidence {
		evs := calibrate.LearnStartBands(samples, 0)
		return evs[slices.IndexFunc(evs, func(e calibrate.StartBandEvidence) bool { return e.Difficulty == "hard" })]
	}
	samples := starts(5, 30, 27)
	if ev := learned(samples); ev.Learned != 5 {
		t.Fatalf("before exploring: %+v", ev)
	}
	samples = append(samples, starts(4, calibrate.StartBandMinSamples, 6)...)
	ev := learned(samples)
	if ev.Learned != 4 {
		t.Fatalf("after exploring: %+v", ev)
	}

	in := exploreInput(t, model.DifficultyHard, false)
	in.Settings.StartBands = map[string]int{"hard": ev.Learned}
	if p := Select(in); p.Band != 4 || p.ExploredFrom != 0 {
		t.Fatalf("unsampled task at the learned band: %+v", p)
	}
	in.Profiles = append(in.Profiles, prof(10, 3, "antigravity", "gemini-4-hydrogen", "medium", 10, 7))
	in.Task.Key = sampledKey(t, in.Settings.ExploreRate, true)
	if p := Select(in); p.Band != 3 || p.ExploredFrom != 4 {
		t.Fatalf("sampled task below the learned band: %+v", p)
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
	if plan := Select(in); plan.Band != model.DifficultyBand(model.DifficultyHard) {
		t.Fatalf("another difficulty's band applied: %d", plan.Band)
	}
	in.Task.Difficulty = "" // unset counts as medium
	if plan := Select(in); plan.Band != 3 {
		t.Fatalf("unset difficulty band = %d", plan.Band)
	}
}
