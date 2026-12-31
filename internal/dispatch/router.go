package dispatch

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"ptm/internal/model"
	"ptm/internal/risk"
)

// Router (PTM-296, spec §5.4) turns one task into an execution plan: which band it runs at and
// which (machine, adapter, provider, model, effort) candidates may run it, best first. It is
// pure: the caller loads everything it needs, so the same input always gives the same plan.
// The router never changes band to find a candidate; when none fits it defers and says why,
// and the orchestrator (PTM-297) decides what to do next.

// Deferral codes in Plan.DeferCode.
const (
	DeferNoProfiles  = "NO_BAND_CANDIDATES" // the band has no enabled, non-excluded profile
	DeferAllCooling  = "ALL_COOLING"        // every candidate's quota pool is in cooldown
	DeferNoMachine   = "NO_MACHINE"         // no machine can run any candidate
	DeferOffline     = "MACHINE_OFFLINE"    // a machine that could is not connected
	DeferFileOverlap = "FILE_OVERLAP"       // another run or agent works in the task's files
)

// RouteInput is everything Select needs. Profiles must be in ListModelProfiles order (project
// overrides before global defaults). Health is provider_health, keyed by quota pool
// (model.QuotaPool). ActiveRuns are the non-terminal dispatch runs of every project, which
// share the machines, with the files each of the project's own is working in; Agents is the project's live roster.
type RouteInput struct {
	Task        model.Task
	ProjectRoot string // the project's registered root path, to match machine checkouts
	Settings    model.DispatchSettings
	Profiles    []model.ModelProfile
	Health      []model.ProviderHealth
	Headroom    Headroom // optional; nil = no usage reports
	Machines    []model.MachineCapabilities
	ActiveRuns  []ActiveRun
	Agents      []model.Agent
	Now         time.Time

	// Script asks for a zero-token script run (band 0) instead of a model.
	Script bool
	// ReadOnly skips file-overlap deferral for verification runs that make no edits.
	ReadOnly bool
	// AgentCaller enforces the tighter agent_approve_from_expense ceiling when Approval is nil.
	AgentCaller bool
	// FreeOnly keeps to free (expense tier E0) models, for runs nobody asked for (PTM-422).
	FreeOnly bool
	// MinBand is the escalation floor or the band a consult recommended; it only raises the band.
	MinBand int
	// Band, when 1..9, is used as is, skipping difficulty, readiness and MinBand: for a consult
	// at consult_band and for lateral moves, which pick their band themselves (PTM-297).
	Band int
	// Exclude drops candidates, for failover and lateral moves (PTM-318).
	Exclude []Exclusion
	// PacketTokens estimates the worker packet's prompt tokens (EstimateTokens); 0 skips the
	// TPM pre-flight. A profile whose quota envelope's tpm is below the packet plus its
	// reserved output (ReservedOutputTokens) is skipped: not a failure, no cooldown (PTM-308).
	PacketTokens int
	// Explore lets this plan start below the starting band (PTM-407): only a task's first
	// dispatch sets it, never a retry, move or failover. ExploredToday is how many exploring
	// runs the project started this UTC day, for Settings.ExploreDailyCap.
	Explore       bool
	ExploredToday int
	// Approval reports whether a candidate needs the user's approval. nil uses
	// risk.NeedsApproval(Settings, the profile's expense tier).
	Approval func(band int, c Candidate) bool
}

// ActiveRun is a dispatch run still in progress and the files it works in (its task's
// file_refs plus anything it reported editing).
type ActiveRun struct {
	RunID   int64
	TaskKey string
	Machine string
	Files   []string
	Idle    bool // it waits without using its machine (occupiesMachine)
}

// Exclusion removes a provider/model from consideration; an empty Effort removes every effort.
type Exclusion struct {
	Provider string
	Model    string
	Effort   string
}

func (e Exclusion) matches(p model.ModelProfile) bool {
	return strings.EqualFold(e.Provider, p.Provider) && strings.EqualFold(e.Model, p.ModelSlug) &&
		(e.Effort == "" || strings.EqualFold(e.Effort, p.Effort))
}

// Candidate is one way to run the task. Profile is zero for a script run.
type Candidate struct {
	Machine       string             `json:"machine"`
	Adapter       string             `json:"adapter"`
	Profile       model.ModelProfile `json:"profile"`
	NeedsApproval bool               `json:"needs_approval,omitempty"`
}

// Plan is the router's answer. When Deferred, Candidates is empty and DeferCode/DeferReason say
// why; ResumeAt is the earliest cooldown end for DeferAllCooling.
type Plan struct {
	TaskKey       string          `json:"task_key"`
	ExecutionMode string          `json:"execution_mode"`
	Band          int             `json:"band"`
	Candidates    []Candidate     `json:"candidates,omitempty"`
	NeedsApproval bool            `json:"needs_approval,omitempty"` // the first candidate's
	Reasons       []string        `json:"reasons,omitempty"`
	Deferred      bool            `json:"deferred,omitempty"`
	DeferCode     string          `json:"defer_code,omitempty"`
	DeferReason   string          `json:"defer_reason,omitempty"`
	ResumeAt      string          `json:"resume_at,omitempty"`
	Overlaps      []model.Overlap `json:"overlaps,omitempty"`
	// ExploredFrom is the starting band this plan explores below (PTM-407); 0 = not exploring.
	ExploredFrom int `json:"explored_from,omitempty"`
}

func (p *Plan) deferWith(code, reason string) Plan {
	p.Deferred, p.DeferCode, p.DeferReason, p.Candidates, p.NeedsApproval = true, code, reason, nil, false
	return *p
}

// readinessBand is where a small-model band (1-2) task goes when it is not worker-ready.
const readinessBand = 4

// Select plans one task.
func Select(in RouteInput) Plan {
	plan := Plan{TaskKey: in.Task.Key}

	if in.Script {
		plan.ExecutionMode, plan.Band = model.ExecScript, model.BandScript
		plan.Reasons = append(plan.Reasons, "script requested: band 0, no model")
		scripts := func(m machineView) bool { return adapterOffers(m.adapters, model.AdapterScript, "", "") }
		machines, offline := in.eligibleMachines(&plan)
		for _, m := range machines {
			if scripts(m) {
				plan.Candidates = append(plan.Candidates, Candidate{Machine: m.name, Adapter: model.AdapterScript})
			}
		}
		if len(plan.Candidates) == 0 {
			if offline = slices.DeleteFunc(offline, func(m machineView) bool { return !scripts(m) }); len(offline) > 0 {
				return plan.deferOffline(offline, func(string) bool { return true })
			}
			return plan.deferWith(DeferNoMachine, "no machine with this project's checkout and free capacity can run scripts")
		}
		return in.finish(&plan)
	}

	plan.ExecutionMode = model.ExecSingleAgent
	if model.ValidBand(in.Band, false) {
		plan.Band = in.Band
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("band %d requested", in.Band))
		return in.candidates(&plan)
	}
	plan.Band = model.DifficultyBand(in.Task.Difficulty)
	diff := string(in.Task.Difficulty)
	if diff == "" {
		diff = "unset"
	}
	if learned, ok := in.Settings.StartBands[model.DifficultyOrMedium(string(in.Task.Difficulty))]; ok && model.ValidBand(learned, false) && learned != plan.Band {
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("difficulty %s: learned starting band %d (default %d)", diff, learned, plan.Band))
		plan.Band = learned
	} else {
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("difficulty %s: band %d", diff, plan.Band))
	}
	start := plan.Band
	if plan.Band <= 2 && !model.WorkerReady(in.Task) {
		why := model.ReadinessHint(model.ReadinessGaps(in.Task))
		if why == "" {
			why = "not small-model eligible"
		} else {
			why = "missing " + why
		}
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("not worker-ready (%s): raised from band %d to %d", why, plan.Band, readinessBand))
		plan.Band = readinessBand
	}
	if in.MinBand > plan.Band && model.ValidBand(in.MinBand, false) {
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("escalation floor: raised from band %d to %d", plan.Band, in.MinBand))
		plan.Band = in.MinBand
	}
	// Explore only from the difficulty's own starting band: a band raised for readiness or by
	// an escalation floor is not one the starting bands learn about.
	if plan.Band == start {
		if explored, ok := in.explore(&plan); ok {
			return explored
		}
	}
	return in.candidates(&plan)
}

// ExploreMinHeadroom is the quota headroom the best candidate in an explored band needs: with
// less, the quota is too tight to spend on an experiment and the task starts at its band.
const ExploreMinHeadroom = 0.25

// ExploreSampled reports whether a task falls in the exploring fraction rate. It hashes the
// task key, so the same task always gets the same answer and a preview matches the dispatch.
func ExploreSampled(taskKey string, rate float64) bool {
	if rate <= 0 {
		return false
	}
	h := fnv.New32a()
	h.Write([]byte(taskKey))
	return float64(h.Sum32()%10000) < rate*10000
}

// explore tries plan one band lower (PTM-407): the learned starting bands only see the bands
// tasks start at, so without this a learned band could rise but never fall. It returns false,
// leaving plan to start at its band (with a reason when it was sampled), when the task is not sampled, the day's cap is spent, the
// lower band is not fit for the task, or its candidates are cooling or short on quota.
func (in RouteInput) explore(plan *Plan) (Plan, bool) {
	s := in.Settings
	if !in.Explore || in.MinBand > 0 || s.ExploreRate <= 0 || s.ExploreDailyCap <= 0 || !ExploreSampled(in.Task.Key, s.ExploreRate) {
		return *plan, false
	}
	lower := plan.Band - 1
	if !model.ValidBand(lower, false) || (lower <= 2 && !model.WorkerReady(in.Task)) {
		return *plan, false
	}
	if in.ExploredToday >= s.ExploreDailyCap {
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("exploration sampled band %d, but the daily cap of %d exploring runs is spent", lower, s.ExploreDailyCap))
		return *plan, false
	}
	trial := *plan
	trial.Reasons = append(append([]string(nil), plan.Reasons...),
		fmt.Sprintf("exploring: started one band lower, at band %d instead of %d (explore_rate %.2f), so starting bands can learn from lower bands", lower, plan.Band, s.ExploreRate))
	trial.Band, trial.ExploredFrom = lower, plan.Band
	got := in.candidates(&trial)
	if got.Deferred {
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("exploration sampled band %d, but it has no candidate now (%s)", lower, got.DeferCode))
		return *plan, false
	}
	if h := in.Headroom.of(model.QuotaPool(got.Candidates[0].Profile.Provider, got.Candidates[0].Profile.ModelSlug)); h < ExploreMinHeadroom {
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("exploration sampled band %d, but its quota headroom is %.2f (below %.2f)", lower, h, ExploreMinHeadroom))
		return *plan, false
	}
	return got, true
}

// candidates fills in the plan's candidates in plan.Band, or defers it.
func (in RouteInput) candidates(plan *Plan) Plan {
	// Every enabled profile in the band, minus exclusions, ignoring cooldowns.
	in.noteTPMSkips(plan)
	all := in.excluded(BandCandidates(in.Profiles, plan.Band, nil, in.Headroom))
	if len(all) == 0 {
		return plan.deferWith(DeferNoProfiles, fmt.Sprintf("band %d has no enabled model profile that is not excluded (profiles that train on data need allow_training_free_tiers; a packet larger than a profile's tpm skips it)", plan.Band))
	}
	machines, offline := in.eligibleMachines(plan)
	preferred := in.Settings.PreferredAdapter
	if preferred == "" {
		preferred = model.AdapterT3
	}
	// options are the ways to run the band on ms. Only what a machine can launch counts: a free
	// provider with no key on any machine must not keep a band from pausing when everything
	// runnable is cooling.
	options := func(ms []machineView) (out []Candidate) {
		for _, p := range all {
			for _, m := range ms {
				if p.MachineFilter != "" && !machineMatches(p.MachineFilter, m.name) {
					continue
				}
				if a := pickAdapter(m.adapters, preferred, p.Provider, p.ModelSlug); a != "" {
					out = append(out, Candidate{Machine: m.name, Adapter: a, Profile: p})
				}
			}
		}
		return out
	}
	reachable := options(machines)
	if len(reachable) == 0 {
		if away := options(offline); len(away) > 0 {
			return plan.deferOffline(offline, func(m string) bool {
				return slices.ContainsFunc(away, func(c Candidate) bool { return c.Machine == m })
			})
		}
		return plan.deferWith(DeferNoMachine, fmt.Sprintf("no machine with this project's checkout and free capacity offers a band %d model", plan.Band))
	}
	var resume time.Time
	for _, c := range reachable {
		until, cooling := in.coolingUntil(model.QuotaPool(c.Profile.Provider, c.Profile.ModelSlug), c.Machine)
		if !cooling {
			plan.Candidates = append(plan.Candidates, c)
		} else if !until.IsZero() && (resume.IsZero() || until.Before(resume)) {
			resume = until
		}
	}
	if len(plan.Candidates) == 0 {
		if !resume.IsZero() {
			plan.ResumeAt = resume.UTC().Format(time.RFC3339Nano)
		}
		return plan.deferWith(DeferAllCooling, fmt.Sprintf("every band %d candidate's quota pool is cooling down", plan.Band))
	}
	return in.finish(plan)
}

// deferOffline defers to the machines that can run the task but are not connected.
func (p *Plan) deferOffline(offline []machineView, can func(machine string) bool) Plan {
	var names []string
	for _, m := range offline {
		if can(m.name) {
			names = append(names, m.name+" ("+m.offline+")")
		}
	}
	return p.deferWith(DeferOffline, "no machine that can run this is online: "+strings.Join(names, ", "))
}

// finish applies the overlap deferral and the approval check.
func (in RouteInput) finish(plan *Plan) Plan {
	if !in.ReadOnly {
		if ov := in.overlaps(); len(ov) > 0 {
			plan.Overlaps = ov
			var who []string
			for _, o := range ov {
				who = append(who, o.Agent+" ("+strings.Join(o.Files, ", ")+")")
			}
			return plan.deferWith(DeferFileOverlap, "waiting for work in the same files: "+strings.Join(who, "; "))
		}
	}
	approve := in.Approval
	if approve == nil {
		approve = func(band int, c Candidate) bool {
			if band <= model.BandScript {
				return false
			}
			if in.AgentCaller {
				return risk.AgentNeedsApproval(in.Settings, c.Profile.ExpenseTier)
			}
			return risk.NeedsApproval(in.Settings, c.Profile.ExpenseTier)
		}
	}
	for i := range plan.Candidates {
		plan.Candidates[i].NeedsApproval = approve(plan.Band, plan.Candidates[i])
	}
	plan.NeedsApproval = plan.Candidates[0].NeedsApproval
	return *plan
}

// excluded drops excluded profiles, profiles that train on the data they are sent unless the
// project opted in, and profiles whose tokens-per-minute cap the packet would overflow.
func (in RouteInput) excluded(ps []model.ModelProfile) []model.ModelProfile {
	out := ps[:0:0]
	for _, p := range ps {
		drop := !risk.TrainingAllowed(in.Settings, p.TrainsOnData) || in.overflowsTPM(p) > 0 ||
			in.FreeOnly && (p.ExpenseTier == nil || *p.ExpenseTier != model.ExpenseFree)
		for _, e := range in.Exclude {
			if e.matches(p) {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, p)
		}
	}
	return out
}

// DefaultReservedOutputTokens is the output a TPM pre-flight reserves when a profile's options
// set no max_tokens.
const DefaultReservedOutputTokens = 2048

// EstimateTokens is a cheap prompt-size estimate: about four bytes a token, rounded up.
func EstimateTokens(text string) int { return (len(text) + 3) / 4 }

// ReservedOutputTokens is the output budget a run of p asks for: its max_tokens option, or
// DefaultReservedOutputTokens.
func ReservedOutputTokens(p model.ModelProfile) int {
	var opts map[string]any
	if json.Unmarshal(p.Options, &opts) == nil {
		switch v := opts["max_tokens"].(type) {
		case float64:
			if v > 0 {
				return int(v)
			}
		case string:
			var n int
			if _, err := fmt.Sscan(v, &n); err == nil && n > 0 {
				return n
			}
		}
	}
	return DefaultReservedOutputTokens
}

// overflowsTPM returns the tokens a run of p would need when that exceeds p's tpm, else 0.
func (in RouteInput) overflowsTPM(p model.ModelProfile) int {
	if in.PacketTokens <= 0 {
		return 0
	}
	q, ok := model.QuotaOf(p.Capabilities)
	if !ok || q.TPM <= 0 {
		return 0
	}
	if need := in.PacketTokens + ReservedOutputTokens(p); need > q.TPM {
		return need
	}
	return 0
}

// noteTPMSkips records in plan.Reasons the band's profiles the TPM pre-flight skipped.
func (in RouteInput) noteTPMSkips(plan *Plan) {
	for _, p := range BandCandidates(in.Profiles, plan.Band, nil, in.Headroom) {
		if need := in.overflowsTPM(p); need > 0 {
			q, _ := model.QuotaOf(p.Capabilities)
			plan.Reasons = append(plan.Reasons, fmt.Sprintf("%s/%s skipped: needs about %d tokens, tpm is %d", p.Provider, p.ModelSlug, need, q.TPM))
		}
	}
}

// coolingUntil reports whether a pool is in an unexpired cooldown on machine, globally or for
// that machine alone, as store.ProviderAvailable does, and when the last one ends (zero: unknown).
func (in RouteInput) coolingUntil(pool, machine string) (until time.Time, cooling bool) {
	for _, h := range in.Health {
		if !strings.EqualFold(h.Provider, pool) || h.Scope != model.ProviderScopeGlobal && !strings.EqualFold(h.Scope, machine) {
			continue
		}
		if h.State == model.ProviderHealthy || h.CooldownUntil == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, h.CooldownUntil)
		if err == nil && !in.Now.Before(t) {
			continue
		}
		cooling = true
		if t.After(until) {
			until = t
		}
	}
	return until, cooling
}

type machineView struct {
	name     string
	active   int
	adapters []model.RunnerCapabilities
	offline  string // since when its ptm-link is away, "" if it is not
}

// occupiesMachine reports whether a non-terminal run uses an execution slot of its machine: its
// worker or a check of its work is running there, or may be. A run that waits for the user, a
// reviewer, a quota or the merge turn does not, nor does one whose worker has stopped and
// whose successor is not started yet.
func occupiesMachine(r model.DispatchRun) bool {
	switch r.State {
	case model.RunAwaitingApproval, model.RunPausedRateLimit, model.RunEscalating, model.RunFailingOver:
		return false
	case model.RunVerifying:
		return r.Phase != model.PhaseReviewing && r.Phase != model.PhaseAwaitingReview
	case model.RunMerging:
		return r.Phase != model.PhaseMergeQueued
	}
	return true
}

// eligibleMachines lists machines that are connected, take dispatched work, hold this project's
// checkout and have a free slot, least loaded first, and those that only lack the connection. It
// records why machines were skipped in plan.Reasons.
func (in RouteInput) eligibleMachines(plan *Plan) (out, offline []machineView) {
	load := map[string]int{}
	for _, r := range in.ActiveRuns {
		// The task's own run is the one a follow-up replaces or reviews, so its slot is free.
		if r.Idle || strings.EqualFold(r.TaskKey, in.Task.Key) {
			continue
		}
		load[strings.ToLower(r.Machine)]++
	}
	for _, m := range in.Machines {
		skip, gone := "", offlineSince(m)
		active := load[strings.ToLower(m.Machine)]
		switch {
		case !m.DispatchEnabled:
			skip = "dispatch disabled"
		case !in.hasCheckout(m):
			skip = "no checkout of this project"
		case m.MaxConcurrency > 0 && active >= m.MaxConcurrency:
			skip = fmt.Sprintf("full (%d/%d runs)", active, m.MaxConcurrency)
		}
		var caps []model.RunnerCapabilities
		_ = json.Unmarshal(m.Adapters, &caps)
		v := machineView{name: m.Machine, active: active, adapters: caps, offline: gone}
		if skip == "" && gone != "" {
			skip, offline = gone, append(offline, v)
		}
		if skip != "" {
			plan.Reasons = append(plan.Reasons, "machine "+m.Machine+": "+skip)
			continue
		}
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].active != out[j].active {
			return out[i].active < out[j].active
		}
		return out[i].name < out[j].name
	})
	return out, offline
}

// offlineSince says since when m's ptm-link is away, "" if it is connected.
func offlineSince(m model.MachineCapabilities) string {
	if m.DisconnectedAt == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, m.DisconnectedAt)
	if err != nil {
		return "offline"
	}
	return "offline since " + t.UTC().Format("2006-01-02 15:04 UTC")
}

func (in RouteInput) hasCheckout(m model.MachineCapabilities) bool {
	var repos []model.MachineRepo
	_ = json.Unmarshal(m.Repos, &repos)
	root := cleanRoot(in.ProjectRoot)
	for _, r := range repos {
		if in.Task.ProjectKey != "" && strings.EqualFold(r.ProjectKey, in.Task.ProjectKey) {
			return true
		}
		if root != "" && cleanRoot(r.RootPath) == root {
			return true
		}
	}
	return false
}

func cleanRoot(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return path.Clean(strings.ReplaceAll(p, "\\", "/"))
}

func machineMatches(filter, machine string) bool {
	if strings.EqualFold(filter, machine) {
		return true
	}
	ok, err := path.Match(strings.ToLower(filter), strings.ToLower(machine))
	return err == nil && ok
}

// pickAdapter returns the adapter that should launch provider/model on a machine: the
// preferred one when it offers the model, else the first other one (by name) that does.
func pickAdapter(caps []model.RunnerCapabilities, preferred, provider, slug string) string {
	if adapterOffers(caps, preferred, provider, slug) {
		return preferred
	}
	var names []string
	for _, c := range caps {
		if c.Adapter != preferred && c.Adapter != model.AdapterScript && adapterOffers(caps, c.Adapter, provider, slug) {
			names = append(names, c.Adapter)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	return names[0]
}

// adapterOffers reports whether the named adapter is available to launch here and offers
// provider/model. With provider "" it only checks the adapter. An offering that lists no
// models takes any model of that provider.
func adapterOffers(caps []model.RunnerCapabilities, adapter, provider, slug string) bool {
	for _, c := range caps {
		if c.Adapter != adapter || !c.Available || !c.SupportsLaunch {
			continue
		}
		if provider == "" {
			return true
		}
		for _, o := range c.Providers {
			if !strings.EqualFold(o.Provider, provider) {
				continue
			}
			if len(o.Models) == 0 {
				return true
			}
			for _, m := range o.Models {
				if strings.EqualFold(m, slug) {
					return true
				}
			}
		}
	}
	return false
}

// overlaps lists active runs (of other tasks) and live agents (not holding this task) whose
// files overlap the task's file_refs.
func (in RouteInput) overlaps() []model.Overlap {
	var refs []string
	for _, r := range in.Task.FileRefs {
		if p := model.RefPath(r); p != "" {
			refs = append(refs, p)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	hit := func(files []string) []string {
		var out []string
		for _, f := range files {
			p := model.RefPath(f)
			if p == "" {
				continue
			}
			for _, r := range refs {
				if model.PathsOverlap(r, p) {
					out = append(out, p)
					break
				}
			}
		}
		return out
	}
	var out []model.Overlap
	for _, r := range in.ActiveRuns {
		if strings.EqualFold(r.TaskKey, in.Task.Key) {
			continue
		}
		if f := hit(r.Files); len(f) > 0 {
			out = append(out, model.Overlap{Agent: fmt.Sprintf("run %d", r.RunID), State: "running", Tasks: []string{r.TaskKey}, Files: f})
		}
	}
	for _, a := range in.Agents {
		if a.Stale {
			continue
		}
		var files, tasks []string
		holdsThis := false
		for _, t := range a.Tasks {
			if strings.EqualFold(t.Key, in.Task.Key) {
				holdsThis = true
			}
			tasks = append(tasks, t.Key)
			files = append(files, t.FileRefs...)
		}
		if holdsThis {
			continue
		}
		for _, f := range a.Files {
			files = append(files, f.Path)
		}
		if f := hit(files); len(f) > 0 {
			out = append(out, model.Overlap{Agent: a.Name, State: a.State, Tasks: tasks, Files: f})
		}
	}
	return out
}
