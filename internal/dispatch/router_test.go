package dispatch

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

var routeNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// readyTask is a worker-ready leaf of the given difficulty.
func readyTask(d model.Difficulty) model.Task {
	return model.Task{Key: "PTM-1", ProjectKey: "PTM", Kind: model.KindTask, Status: model.StatusTodo,
		OwnerRole: model.OwnerAgent, IsLeaf: true, Difficulty: d, Description: "do the thing",
		FileRefs: []string{"internal/x/x.go"}, VerifyCmds: []string{"go test ./internal/x/..."}}
}

func machine(name string, maxConc int, adapters ...model.RunnerCapabilities) model.MachineCapabilities {
	a, _ := json.Marshal(adapters)
	r, _ := json.Marshal([]model.MachineRepo{{RootPath: "/home/u/ptm", ProjectKey: "PTM"}})
	return model.MachineCapabilities{Machine: name, Adapters: a, Repos: r, MaxConcurrency: maxConc, DispatchEnabled: true}
}

func adapter(name string, offers ...model.ProviderOffering) model.RunnerCapabilities {
	return model.RunnerCapabilities{Adapter: name, Available: true, SupportsLaunch: true, Providers: offers}
}

func offer(provider string, models ...string) model.ProviderOffering {
	return model.ProviderOffering{Provider: provider, Models: models}
}

// t3All offers every provider/model through T3, plus the script runner.
func t3All() []model.RunnerCapabilities {
	return []model.RunnerCapabilities{adapter(model.AdapterScript),
		adapter(model.AdapterT3, offer("claude"), offer("antigravity"))}
}

func baseInput(task model.Task) RouteInput {
	return RouteInput{
		Task:     task,
		Settings: model.DefaultDispatchSettings("PTM"),
		Profiles: []model.ModelProfile{
			prof(1, 1, "claude", "claude-haiku-5-5", "low", 10, 0.25),
			prof(2, 2, "claude", "claude-haiku-5-5", "high", 10, 0.75),
			prof(3, 2, "antigravity", "gemini-4-hydrogen", "low", 10, 3.75),
			prof(4, 4, "claude", "claude-sonnet-5-5", "medium", 10, 10),
			prof(5, 4, "antigravity", "claude-sonnet-5-5", "medium", 10, 10),
			prof(6, 4, "antigravity", "gemini-4-hydrogen", "high", 10, 11.25),
			prof(7, 5, "claude", "claude-opus-5-5", "low", 10, 10),
			prof(8, 6, "claude", "claude-opus-5-5", "medium", 10, 20),
			prof(9, 7, "claude", "claude-opus-5-5", "high", 10, 30),
		},
		Machines: []model.MachineCapabilities{machine("mac", 4, t3All()...)},
		Now:      routeNow,
	}
}

func profileIDs(p Plan) []int64 {
	var out []int64
	seen := map[int64]bool{}
	for _, c := range p.Candidates {
		if !seen[c.Profile.ID] {
			seen[c.Profile.ID] = true
			out = append(out, c.Profile.ID)
		}
	}
	return out
}

func TestSelectBandFromDifficultyReadinessAndFloor(t *testing.T) {
	notReady := readyTask(model.DifficultyEasy)
	notReady.VerifyCmds, notReady.AcceptanceCriteria = nil, "works"
	versionOnly := readyTask(model.DifficultyTrivial)
	versionOnly.FileRefs = []string{"VERSION"}
	cases := []struct {
		name     string
		task     model.Task
		minBand  int
		wantBand int
		reason   string
	}{
		{"trivial", readyTask(model.DifficultyTrivial), 0, 1, "difficulty trivial"},
		{"easy", readyTask(model.DifficultyEasy), 0, 2, "difficulty easy"},
		{"medium", readyTask(model.DifficultyMedium), 0, 4, "difficulty medium"},
		{"unset", readyTask(model.DifficultyNone), 0, 4, "difficulty unset"},
		{"hard", readyTask(model.DifficultyHard), 0, 5, "difficulty hard"},
		{"expert", readyTask(model.DifficultyExpert), 0, 6, "difficulty expert"},
		{"not worker-ready goes to band 4", notReady, 0, 4, "not worker-ready"},
		{"VERSION-only file_ref stays at its band", versionOnly, 0, 1, "difficulty trivial"},
		{"escalation floor raises", readyTask(model.DifficultyEasy), 5, 5, "escalation floor"},
		{"floor never lowers", readyTask(model.DifficultyHard), 2, 5, "difficulty hard"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := baseInput(tc.task)
			in.MinBand = tc.minBand
			p := Select(in)
			if p.Deferred || p.Band != tc.wantBand || p.ExecutionMode != model.ExecSingleAgent {
				t.Fatalf("plan = %+v, want band %d", p, tc.wantBand)
			}
			if !strings.Contains(strings.Join(p.Reasons, "|"), tc.reason) {
				t.Fatalf("reasons %v lack %q", p.Reasons, tc.reason)
			}
			for _, c := range p.Candidates {
				if c.Profile.Band != tc.wantBand {
					t.Fatalf("candidate from band %d: %+v", c.Profile.Band, c)
				}
			}
		})
	}
}

func TestSelectScriptMode(t *testing.T) {
	in := baseInput(readyTask(model.DifficultyHard))
	in.Script = true
	p := Select(in)
	if p.Deferred || p.ExecutionMode != model.ExecScript || p.Band != model.BandScript || p.NeedsApproval {
		t.Fatalf("plan = %+v", p)
	}
	if len(p.Candidates) != 1 || p.Candidates[0].Adapter != model.AdapterScript || p.Candidates[0].Profile.ModelSlug != "" {
		t.Fatalf("candidates = %+v", p.Candidates)
	}
	// A machine without a script runner cannot take it.
	in.Machines = []model.MachineCapabilities{machine("mac", 4, adapter(model.AdapterT3, offer("claude")))}
	if p := Select(in); !p.Deferred || p.DeferCode != DeferNoMachine {
		t.Fatalf("no script runner: %+v", p)
	}
}

func TestSelectCooldowns(t *testing.T) {
	in := baseInput(readyTask(model.DifficultyMedium))
	soon := routeNow.Add(10 * time.Minute).Format(time.RFC3339Nano)
	later := routeNow.Add(time.Hour).Format(time.RFC3339Nano)
	past := routeNow.Add(-time.Minute).Format(time.RFC3339Nano)

	// A Gemini cooldown leaves Claude and Claude-through-Antigravity (partner pool) usable.
	in.Health = []model.ProviderHealth{{Provider: "antigravity:gemini", Scope: model.ProviderScopeGlobal, State: model.ProviderRateLimited, CooldownUntil: later}}
	if got := profileIDs(Select(in)); !eq(got, []int64{4, 5}) {
		t.Fatalf("gemini cooling: %v", got)
	}
	// An expired cooldown counts as healthy.
	in.Health[0].CooldownUntil = past
	if got := profileIDs(Select(in)); !eq(got, []int64{4, 5, 6}) {
		t.Fatalf("expired cooldown: %v", got)
	}
	// A machine-scoped cooldown only affects that machine.
	in.Machines = append(in.Machines, machine("pi", 4, t3All()...))
	in.Health = []model.ProviderHealth{{Provider: "claude", Scope: "mac", State: model.ProviderRateLimited, CooldownUntil: later}}
	for _, c := range Select(in).Candidates {
		if c.Profile.Provider == "claude" && c.Machine == "mac" {
			t.Fatalf("claude on mac should be cooling: %+v", c)
		}
	}
	// Every pool cooling: defer with the earliest resume time.
	in.Health = []model.ProviderHealth{
		{Provider: "claude", Scope: model.ProviderScopeGlobal, State: model.ProviderRateLimited, CooldownUntil: later},
		{Provider: "antigravity:partner", Scope: model.ProviderScopeGlobal, State: model.ProviderRateLimited, CooldownUntil: soon},
		{Provider: "antigravity:gemini", Scope: model.ProviderScopeGlobal, State: model.ProviderRateLimited, CooldownUntil: later},
	}
	p := Select(in)
	if !p.Deferred || p.DeferCode != DeferAllCooling || p.ResumeAt != soon || p.Band != 4 {
		t.Fatalf("all cooling: %+v", p)
	}
}

func TestSelectMachineFiltering(t *testing.T) {
	task := readyTask(model.DifficultyMedium)
	disabled := machine("off", 4, t3All()...)
	disabled.DispatchEnabled = false
	wrongRepo := machine("other", 4, t3All()...)
	wrongRepo.Repos, _ = json.Marshal([]model.MachineRepo{{RootPath: "/elsewhere", ProjectKey: "LOW"}})
	cases := []struct {
		name     string
		machines []model.MachineCapabilities
		active   []ActiveRun
		reason   string
	}{
		{"dispatch disabled", []model.MachineCapabilities{disabled}, nil, "dispatch disabled"},
		{"wrong repo", []model.MachineCapabilities{wrongRepo}, nil, "no checkout"},
		{"full", []model.MachineCapabilities{machine("mac", 1, t3All()...)}, []ActiveRun{{RunID: 9, TaskKey: "PTM-9", Machine: "mac"}}, "full (1/1"},
		{"model not offered", []model.MachineCapabilities{machine("mac", 4, adapter(model.AdapterT3, offer("claude", "claude-haiku-5-5")))}, nil, ""},
		{"adapter unavailable", []model.MachineCapabilities{machine("mac", 4, model.RunnerCapabilities{Adapter: model.AdapterT3, Providers: []model.ProviderOffering{offer("claude")}})}, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := baseInput(task)
			in.Machines, in.ActiveRuns = tc.machines, tc.active
			p := Select(in)
			if !p.Deferred || p.DeferCode != DeferNoMachine {
				t.Fatalf("plan = %+v", p)
			}
			if tc.reason != "" && !strings.Contains(strings.Join(p.Reasons, "|"), tc.reason) {
				t.Fatalf("reasons %v lack %q", p.Reasons, tc.reason)
			}
		})
	}

	// Matching by root path works when the machine's repo has no project key.
	in := baseInput(task)
	byRoot := machine("mac", 4, t3All()...)
	byRoot.Repos, _ = json.Marshal([]model.MachineRepo{{RootPath: "/home/u/ptm/"}})
	in.Machines, in.ProjectRoot = []model.MachineCapabilities{byRoot}, "/home/u/ptm"
	if p := Select(in); p.Deferred {
		t.Fatalf("root match: %+v", p)
	}

	// The least-loaded machine comes first for the same profile; machine_filter pins a profile.
	in = baseInput(task)
	in.Machines = []model.MachineCapabilities{machine("busy", 4, t3All()...), machine("idle", 4, t3All()...)}
	in.ActiveRuns = []ActiveRun{{RunID: 1, TaskKey: "PTM-8", Machine: "busy"}}
	in.Profiles[3].MachineFilter = "bus*"
	p := Select(in)
	if c := p.Candidates; c[0].Profile.ID != 4 || c[0].Machine != "busy" || len(c) != 5 || c[1].Machine != "idle" {
		t.Fatalf("load/filter order: %+v", c)
	}
}

func TestSelectPicksAdapterPerCandidate(t *testing.T) {
	in := baseInput(readyTask(model.DifficultyMedium))
	in.Profiles = append(in.Profiles, prof(20, 4, "groq", "llama-4-scout", "", 10, 0))
	in.Machines = []model.MachineCapabilities{machine("mac", 4,
		adapter(model.AdapterT3, offer("claude"), offer("antigravity")),
		adapter("openai_compat", offer("groq", "llama-4-scout"), offer("claude")))}
	got := map[int64]string{}
	for _, c := range Select(in).Candidates {
		got[c.Profile.ID] = c.Adapter
	}
	if got[4] != model.AdapterT3 || got[20] != "openai_compat" {
		t.Fatalf("adapters = %v", got)
	}
	// With another preferred adapter that offers the model, it wins.
	in.Settings.PreferredAdapter = "openai_compat"
	for _, c := range Select(in).Candidates {
		if c.Profile.ID == 4 && c.Adapter != "openai_compat" {
			t.Fatalf("preferred adapter ignored: %+v", c)
		}
	}
}

func TestSelectExclusions(t *testing.T) {
	in := baseInput(readyTask(model.DifficultyMedium))
	// Lateral move: drop Sonnet at every effort on every provider.
	in.Exclude = []Exclusion{{Provider: "claude", Model: "claude-sonnet-5-5"}, {Provider: "antigravity", Model: "claude-sonnet-5-5", Effort: "medium"}}
	if got := profileIDs(Select(in)); !eq(got, []int64{6}) {
		t.Fatalf("excluded: %v", got)
	}
	in.Exclude = append(in.Exclude, Exclusion{Provider: "antigravity", Model: "gemini-4-hydrogen"})
	if p := Select(in); !p.Deferred || p.DeferCode != DeferNoProfiles || p.Band != 4 {
		t.Fatalf("all excluded: %+v", p)
	}
	// An empty band defers the same way rather than switching bands.
	in = baseInput(readyTask(model.DifficultyMedium))
	in.MinBand = 9
	if p := Select(in); !p.Deferred || p.DeferCode != DeferNoProfiles || p.Band != 9 {
		t.Fatalf("empty band: %+v", p)
	}
}

func TestSelectFileOverlap(t *testing.T) {
	task := readyTask(model.DifficultyMedium)
	task.FileRefs = []string{"internal/x/x.go:Func", "docs/"}
	in := baseInput(task)

	in.ActiveRuns = []ActiveRun{{RunID: 3, TaskKey: "PTM-2", Machine: "mac", Files: []string{"internal/x/x.go"}}}
	p := Select(in)
	if !p.Deferred || p.DeferCode != DeferFileOverlap || len(p.Overlaps) != 1 || p.Overlaps[0].Tasks[0] != "PTM-2" {
		t.Fatalf("run overlap: %+v", p)
	}
	// A run of the same task (a retry) is not an overlap.
	in.ActiveRuns[0].TaskKey = "PTM-1"
	if p := Select(in); p.Deferred {
		t.Fatalf("own run: %+v", p)
	}
	// A live agent editing under docs/ overlaps; a stale one or the task's own holder does not.
	in.ActiveRuns = nil
	in.Agents = []model.Agent{{Name: "copper", State: "busy", Files: []model.AgentFile{{Path: "docs/spec.md"}}}}
	if p := Select(in); !p.Deferred || p.Overlaps[0].Agent != "copper" || p.Overlaps[0].Files[0] != "docs/spec.md" {
		t.Fatalf("agent overlap: %+v", p)
	}
	in.Agents[0].Stale = true
	if p := Select(in); p.Deferred {
		t.Fatalf("stale agent: %+v", p)
	}
	in.Agents = []model.Agent{{Name: "teal", State: "busy", Tasks: []model.AgentTask{{Key: "PTM-1", FileRefs: task.FileRefs}}}}
	if p := Select(in); p.Deferred {
		t.Fatalf("holder: %+v", p)
	}
}

func TestSelectApproval(t *testing.T) {
	in := baseInput(readyTask(model.DifficultyExpert))
	tier := func(n int) *int { return &n }
	in.Profiles = []model.ModelProfile{
		prof(1, 6, "claude", "claude-opus-5-5", "medium", 10, 20),
		prof(2, 6, "antigravity", "gemini-4-neon", "xhigh", 11, 37),
		prof(3, 6, "claude", "claude-sonnet-5-5", "xhigh", 12, 25),
	}
	in.Profiles[0].ExpenseTier, in.Profiles[1].ExpenseTier = tier(4), tier(5)
	flags := func(p Plan) []bool {
		var out []bool
		for _, c := range p.Candidates {
			out = append(out, c.NeedsApproval)
		}
		return out
	}
	// Each candidate is flagged by its own tier (no tier asks); the band does not matter.
	if p := Select(in); p.NeedsApproval || !slices.Equal(flags(p), []bool{false, true, true}) {
		t.Fatalf("default line: %v %+v", flags(p), p)
	}
	in.Settings.ApproveFromExpense = 4
	if p := Select(in); !p.NeedsApproval {
		t.Fatalf("tier 4 line: %+v", p)
	}
	in.Settings.ApproveFromExpense = 6
	if p := Select(in); !slices.Equal(flags(p), []bool{false, false, false}) {
		t.Fatalf("6 = never: %v", flags(p))
	}
	// A custom check replaces the expense rule.
	in.Approval = func(band int, c Candidate) bool { return c.Profile.CostWeight >= 20 }
	if p := Select(in); !p.NeedsApproval {
		t.Fatalf("custom approval: %+v", p)
	}
}

func TestSelectSkipsTrainingProfilesUnlessOptedIn(t *testing.T) {
	in := baseInput(readyTask(model.DifficultyEasy))
	in.Profiles = []model.ModelProfile{
		prof(1, 2, "antigravity", "gemini-4-hydrogen", "low", 5, 1),
		prof(2, 2, "claude", "claude-haiku-5-5", "high", 10, 0.75),
	}
	in.Profiles[0].TrainsOnData = true
	in.Settings.AllowTrainingFreeTiers = false
	if p := Select(in); p.Deferred || !slices.Equal(profileIDs(p), []int64{2}) {
		t.Fatalf("training profile not skipped: %v %+v", profileIDs(p), p)
	}
	in.Settings.AllowTrainingFreeTiers = true
	if p := Select(in); !slices.Equal(profileIDs(p), []int64{1, 2}) {
		t.Fatalf("opted in: %v", profileIDs(p))
	}
	in.Settings.AllowTrainingFreeTiers = false
	in.Profiles = in.Profiles[:1]
	if p := Select(in); !p.Deferred || p.DeferCode != DeferNoProfiles {
		t.Fatalf("only training profile: %+v", p)
	}
}

// Cooldowns that hold on each machine alone still leave nothing to run now, only later (PTM-842).
func TestSelectMachineCooldownsPauseTheBand(t *testing.T) {
	in := baseInput(readyTask(model.DifficultyMedium))
	in.Machines = append(in.Machines, machine("pi", 4, t3All()...))
	// "...00.5Z" sorts before "...00Z" as text, but is later.
	early, late := routeNow.Add(time.Hour).Format(time.RFC3339), routeNow.Add(time.Hour+500*time.Millisecond).Format(time.RFC3339Nano)
	for _, m := range []string{"mac", "pi"} {
		for _, pool := range []string{"claude", "antigravity:partner", "antigravity:gemini"} {
			until := late
			if m == "pi" && pool == "claude" {
				until = early
			}
			in.Health = append(in.Health, model.ProviderHealth{Provider: pool, Scope: m, State: model.ProviderRateLimited, CooldownUntil: until})
		}
	}
	sameTime := func(got, want string) bool {
		a, err := time.Parse(time.RFC3339Nano, got)
		b, _ := time.Parse(time.RFC3339Nano, want)
		return err == nil && a.Equal(b)
	}
	if p := Select(in); p.DeferCode != DeferAllCooling || !sameTime(p.ResumeAt, early) {
		t.Fatalf("want a pause until %s: %+v", early, p)
	}
	// A pool is back when the last of its cooldowns ends.
	in.Machines = in.Machines[:1]
	in.Health = append(in.Health, model.ProviderHealth{Provider: "claude", Scope: model.ProviderScopeGlobal, State: model.ProviderRateLimited, CooldownUntil: early})
	if p := Select(in); p.DeferCode != DeferAllCooling || !sameTime(p.ResumeAt, late) {
		t.Fatalf("want a pause until %s: %+v", late, p)
	}
}

// A machine whose ptm-link is not connected runs nothing now; the plan says when it left (PTM-912).
func TestSelectSkipsOfflineMachines(t *testing.T) {
	in := baseInput(readyTask(model.DifficultyMedium))
	away := machine("pi", 4, t3All()...)
	away.DisconnectedAt = "2026-12-08T09:30:00.123Z"
	in.Machines = append(in.Machines, away)
	p := Select(in)
	if p.Deferred || slices.ContainsFunc(p.Candidates, func(c Candidate) bool { return c.Machine == "pi" }) {
		t.Fatalf("one machine is online: %+v", p)
	}
	in.Machines[0].DisconnectedAt = "2026-12-09T10:00:00Z"
	for _, script := range []bool{false, true} {
		in.Script = script
		p = Select(in)
		if p.DeferCode != DeferOffline || !strings.Contains(p.DeferReason, "mac (offline since 2026-12-09 10:00 UTC)") || !strings.Contains(p.DeferReason, "pi (offline since 2026-12-08 09:30 UTC)") {
			t.Fatalf("script %v: %+v", script, p)
		}
	}
	// One that could not run it anyway is not what it waits for.
	in.Script = false
	in.Machines = []model.MachineCapabilities{machine("mac", 4, adapter(model.AdapterT3, offer("groq"))), machine("pi", 4, adapter(model.AdapterT3, offer("groq")))}
	in.Machines[1].DisconnectedAt = away.DisconnectedAt
	if p = Select(in); p.DeferCode != DeferNoMachine {
		t.Fatalf("no machine has the model: %+v", p)
	}
	// Nor is it named beside one that could, whether the model, the script runner or the
	// checkout is what it lacks.
	noCheckout := machine("old", 4, t3All()...)
	noCheckout.Repos = nil
	for _, script := range []bool{false, true} {
		in.Script = script
		in.Machines = []model.MachineCapabilities{machine("mac", 4, t3All()...), machine("pi", 4, adapter(model.AdapterT3, offer("groq"))), noCheckout}
		for i := range in.Machines {
			in.Machines[i].DisconnectedAt = away.DisconnectedAt
		}
		if p = Select(in); p.DeferCode != DeferOffline || !strings.Contains(p.DeferReason, "mac (") || strings.Contains(p.DeferReason, "pi (") || strings.Contains(p.DeferReason, "old (") {
			t.Errorf("script %v: %+v", script, p)
		}
		in.Machines = in.Machines[1:]
		if p = Select(in); p.DeferCode != DeferNoMachine {
			t.Errorf("script %v, nothing could run it: %+v", script, p)
		}
	}
}
