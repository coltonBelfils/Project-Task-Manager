package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/risk"
)

func dispatchFixture(t *testing.T, s *Store) (model.Project, model.Task) {
	t.Helper()
	ctx := context.Background()
	p, err := s.CreateProject(ctx, CreateProjectInput{Key: "DSP", Name: "Dispatch"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DSP", Title: "Leaf", Difficulty: "easy"})
	if err != nil {
		t.Fatal(err)
	}
	return p, task
}

func ptr[T any](v T) *T { return &v }

func TestDispatchSettingsDefaultsAndPatch(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	dispatchFixture(t, s)

	ds, err := s.GetDispatchSettings(ctx, "DSP")
	if err != nil {
		t.Fatal(err)
	}
	if !ds.Default || ds.Mode != model.DispatchManual || ds.MaxParallelRuns != 5 || ds.SoftParallelRuns != 3 ||
		ds.MaxVerifyRetries != 2 || ds.MaxEscalations != 1 || ds.MaxFailovers != 5 || ds.PreferredAdapter != "t3" {
		t.Fatalf("defaults = %+v", ds)
	}

	ds, err = s.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{
		Mode: ptr(model.DispatchSupervised), DispatchPaused: ptr(true), SoftParallelRuns: ptr(2),
		AutonomyPolicy: ptr(json.RawMessage(`{"merge":"R2"}`)), DailyBudgetUSD: ptr(4.5),
	})
	if err != nil {
		t.Fatal(err)
	}
	if ds.Default || ds.Mode != model.DispatchSupervised || !ds.DispatchPaused || ds.SoftParallelRuns != 2 ||
		ds.MaxParallelRuns != 5 || ds.DailyBudgetUSD != 4.5 || string(ds.AutonomyPolicy) != `{"merge":"R2"}` {
		t.Fatalf("patched = %+v", ds)
	}
	again, _ := s.GetDispatchSettings(ctx, "DSP")
	if again.Mode != model.DispatchSupervised || again.UpdatedAt == "" {
		t.Fatalf("not persisted: %+v", again)
	}

	for name, patch := range map[string]model.DispatchSettingsPatch{
		"mode":        {Mode: ptr("yolo")},
		"soft>max":    {SoftParallelRuns: ptr(9)},
		"negative":    {MaxFailovers: ptr(-1)},
		"policy":      {AutonomyPolicy: ptr(json.RawMessage(`{"merge":"R9"}`))},
		"policy-type": {AutonomyPolicy: ptr(json.RawMessage(`[1]`))},
		"budget":      {DailyBudgetUSD: ptr(-1.0)},
	} {
		if _, err := s.UpdateDispatchSettings(ctx, "DSP", patch); appCode(err) != model.ErrCodeValidation {
			t.Fatalf("%s: want validation error, got %v", name, err)
		}
	}
}

func TestModelProfilesSeedListAndEdit(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	dispatchFixture(t, s)

	all, err := s.ListModelProfiles(ctx, ModelProfileFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != len(seedProfiles()) {
		t.Fatalf("seeded %d profiles, want %d", len(all), len(seedProfiles()))
	}
	fast, _ := s.ListModelProfiles(ctx, ModelProfileFilter{Band: 1, EnabledOnly: true})
	if len(fast) != 2+freeInBand(1) || fast[len(fast)-1].Source != "default" || fast[len(fast)-1].Locality != "cloud" || fast[len(fast)-1].Effort == "" {
		t.Fatalf("band 1 = %+v", fast)
	}
	// The ladder lists bands in order, and every band 1..9 has a candidate.
	bands := map[int]bool{}
	for i, p := range all {
		if i > 0 && p.Band < all[i-1].Band {
			t.Fatalf("not in band order at %d: %+v", i, p)
		}
		bands[p.Band] = true
	}
	for b := model.BandMin; b <= model.BandMax; b++ {
		if !bands[b] {
			t.Fatalf("band %d has no default profile", b)
		}
	}

	// A project override sorts before the global default.
	local, err := s.SaveModelProfile(ctx, model.ModelProfile{ProjectKey: "DSP", Band: 1, Provider: "Ollama",
		ModelSlug: "qwen3-coder", Locality: "local", Priority: 50, Enabled: true, Options: json.RawMessage(`{"num_ctx":32768}`)})
	if err != nil {
		t.Fatal(err)
	}
	if local.Provider != "ollama" || local.ProjectKey != "DSP" || local.Source != "user" {
		t.Fatalf("saved = %+v", local)
	}
	fast, _ = s.ListModelProfiles(ctx, ModelProfileFilter{ProjectKey: "DSP", Band: 1})
	if len(fast) != 3+freeInBand(1) || fast[0].ID != local.ID {
		t.Fatalf("project order = %+v", fast)
	}
	if _, err := s.SaveModelProfile(ctx, model.ModelProfile{ProjectKey: "DSP", Band: 2, Provider: "ollama", ModelSlug: "qwen3-coder"}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("duplicate: %v", err)
	}
	local.Priority = 5
	local.Enabled = false
	if upd, err := s.SaveModelProfile(ctx, local); err != nil || upd.Priority != 5 || upd.Enabled {
		t.Fatalf("update: %+v %v", upd, err)
	}
	taken := local
	taken.Provider, taken.ModelSlug, taken.Effort, taken.ProjectKey = fast[1].Provider, fast[1].ModelSlug, fast[1].Effort, fast[1].ProjectKey
	if _, err := s.SaveModelProfile(ctx, taken); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("update into another profile's place: %v", err)
	}
	for _, bad := range []model.ModelProfile{
		{Band: 0, Provider: "x", ModelSlug: "y"},
		{Band: 10, Provider: "x", ModelSlug: "y"},
		{Band: 1, ModelSlug: "y"},
		{Band: 1, Provider: "x", ModelSlug: "y", Effort: "turbo"},
		{Band: 1, Provider: "x", ModelSlug: "y", Locality: "moon"},
		{Band: 1, Provider: "x", ModelSlug: "y", Options: json.RawMessage(`"no"`)},
	} {
		if _, err := s.SaveModelProfile(ctx, bad); appCode(err) != model.ErrCodeValidation {
			t.Fatalf("%+v: %v", bad, err)
		}
	}

	// Deleting a seeded default disables it; seeding does not resurrect it.
	if err := s.DeleteModelProfile(ctx, all[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureDefaultModelProfiles(ctx); err != nil {
		t.Fatal(err)
	}
	enabled, _ := s.ListModelProfiles(ctx, ModelProfileFilter{EnabledOnly: true})
	if len(enabled) != enabledSeeds()-1 {
		t.Fatalf("enabled after delete+seed = %d", len(enabled))
	}
	if err := s.DeleteModelProfile(ctx, local.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteModelProfile(ctx, local.ID); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("second delete: %v", err)
	}
}

// The later of two cooldowns counts, also when only one of them has a fraction of a second.
func TestProviderCooldownsCompareAsTimes(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC()
	at := now.Add(time.Hour).Truncate(time.Second)
	early, late := at.Format(time.RFC3339Nano), at.Add(time.Second/2).Format(time.RFC3339Nano)
	for provider, resume := range map[string][2]string{"claude": {early, late}, "codex": {late, early}} {
		for i, machine := range []string{"", "mac"} {
			if _, err := s.ReportProviderRateLimited(ctx, provider, machine, "429", resume[i]); err != nil {
				t.Fatal(err)
			}
		}
		if ok, until, err := s.ProviderAvailable(ctx, provider, "mac", now); err != nil || ok || until != late {
			t.Errorf("%s: %v %q %v", provider, ok, until, err)
		}
	}
}

func TestProviderHealthCooldowns(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now()

	if ok, _, err := s.ProviderAvailable(ctx, "claude", "mac", now); err != nil || !ok {
		t.Fatalf("unknown provider should be available: %v %v", ok, err)
	}
	resume := now.Add(30 * time.Minute).UTC().Format(time.RFC3339)
	h, err := s.ReportProviderRateLimited(ctx, "Claude", "", "429 token sk-abcdefghijklmnop", resume)
	if err != nil {
		t.Fatal(err)
	}
	if h.State != model.ProviderRateLimited || h.Scope != model.ProviderScopeGlobal || strings.Contains(h.StatusNote, "sk-abc") {
		t.Fatalf("health = %+v", h)
	}
	ok, until, _ := s.ProviderAvailable(ctx, "claude", "mac", now)
	if ok || until == "" {
		t.Fatalf("cooled provider available: %v %q", ok, until)
	}
	if ok, _, _ := s.ProviderAvailable(ctx, "claude", "mac", now.Add(31*time.Minute)); !ok {
		t.Fatal("expired cooldown should count as healthy")
	}
	if ok, _, _ := s.ProviderAvailable(ctx, "codex", "mac", now); !ok {
		t.Fatal("other provider affected")
	}

	// No reset time: conservative default cooldown, machine-scoped only.
	if _, err := s.ReportProviderRateLimited(ctx, "codex", "mac", "quota", "garbage"); err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := s.ProviderAvailable(ctx, "codex", "mac", now); ok {
		t.Fatal("machine cooldown ignored")
	}
	if ok, _, _ := s.ProviderAvailable(ctx, "codex", "pi", now); !ok {
		t.Fatal("machine cooldown leaked to another machine")
	}
	if ok, _, _ := s.ProviderAvailable(ctx, "codex", "mac", now.Add(DefaultProviderCooldown+time.Minute)); !ok {
		t.Fatal("default cooldown did not expire")
	}

	for i := 0; i < degradedAfter; i++ {
		h, _ = s.ReportProviderFailure(ctx, "agy", "", "exit 1")
	}
	if h.State != model.ProviderDegraded || h.ConsecutiveFailures != degradedAfter {
		t.Fatalf("degraded = %+v", h)
	}
	h, _ = s.ReportProviderSuccess(ctx, "agy", "")
	if h.State != model.ProviderHealthy || h.ConsecutiveFailures != 0 || h.CooldownUntil != "" {
		t.Fatalf("recovered = %+v", h)
	}
	list, _ := s.ListProviderHealth(ctx)
	if len(list) != 3 {
		t.Fatalf("list = %+v", list)
	}
}

func TestMachineCapabilities(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	m, err := s.UpsertMachineCapabilities(ctx, model.MachineCapabilities{Machine: "mac", OS: "darwin", Arch: "arm64",
		Adapters: json.RawMessage(`[{"adapter":"script","available":true}]`), MaxConcurrency: 2, DispatchEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if string(m.Repos) != "[]" {
		t.Fatalf("repos default = %s", m.Repos)
	}
	if _, err := s.UpsertMachineCapabilities(ctx, model.MachineCapabilities{Machine: "mac", DispatchEnabled: false}); err != nil {
		t.Fatal(err)
	}
	list, _ := s.ListMachineCapabilities(ctx)
	if len(list) != 1 || list[0].DispatchEnabled || list[0].OS != "" {
		t.Fatalf("list = %+v", list)
	}
	if _, err := s.UpsertMachineCapabilities(ctx, model.MachineCapabilities{Machine: " "}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("empty machine: %v", err)
	}
	if _, err := s.UpsertMachineCapabilities(ctx, model.MachineCapabilities{Machine: "x", Adapters: json.RawMessage(`{}`)}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("adapters object: %v", err)
	}
}

func TestDispatchRunLifecycle(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)

	r, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "Claude",
		Model: "claude-haiku-5-5", Band: ptr(1), Effort: "Low", ParentBranch: "main", TaskBranch: "dsp-1", Adapter: "t3"})
	if err != nil {
		t.Fatal(err)
	}
	if r.State != model.RunQueued || r.AttemptNum != 1 || r.RiskLevel != model.RiskR1 || r.ExecutionMode != model.ExecSingleAgent ||
		r.Provider != "claude" || r.Band != 1 || r.Effort != "low" || r.TaskKey != task.Key || r.ProjectKey != "DSP" || string(r.Options) != "{}" {
		t.Fatalf("run = %+v", r)
	}

	r, err = s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunRunning), ThreadID: ptr("th-1"),
		StatusNote: ptr("working\nBearer abcdefghijkl"), ExpectState: model.RunQueued})
	if err != nil {
		t.Fatal(err)
	}
	if r.State != model.RunRunning || r.StartedAt == "" || r.ThreadID != "th-1" || strings.Contains(r.StatusNote, "abcdefghijkl") {
		t.Fatalf("running = %+v", r)
	}
	if _, err := s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunMerging), ExpectState: model.RunQueued}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("expect_state: %v", err)
	}
	if _, err := s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr("bogus")}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("bogus state: %v", err)
	}
	r, err = s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunSucceeded), VerifyAttempts: ptr(1), Summary: ptr("ok\nkey ptm_0123456789abcdef01")})
	if err != nil {
		t.Fatal(err)
	}
	if r.FinishedAt == "" || r.VerifyAttempts != 1 || strings.Contains(r.Summary, "0123456789abcdef01") || !strings.Contains(r.Summary, "ok\n") {
		t.Fatalf("succeeded = %+v", r)
	}
	if _, err := s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunRunning)}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("terminal re-open: %v", err)
	}

	// Failover successor gets the next attempt number and links its predecessor.
	r2, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, FailoverFromRunID: &r.ID, ExecutionMode: model.ExecScript})
	if err != nil {
		t.Fatal(err)
	}
	if r2.AttemptNum != 2 || r2.FailoverFromRunID == nil || *r2.FailoverFromRunID != r.ID || r2.Band != model.BandScript {
		t.Fatalf("successor = %+v", r2)
	}
	active, _ := s.ListDispatchRuns(ctx, DispatchRunFilter{ProjectKey: "DSP", ActiveOnly: true})
	if len(active) != 1 || active[0].ID != r2.ID {
		t.Fatalf("active = %+v", active)
	}
	all, _ := s.ListDispatchRuns(ctx, DispatchRunFilter{TaskKey: task.Key})
	if len(all) != 2 || all[0].ID != r2.ID {
		t.Fatalf("all = %+v", all)
	}
	for _, bad := range []model.NewDispatchRun{
		{ProjectKey: "DSP", TaskKey: task.Key, Band: ptr(12)},
		{ProjectKey: "DSP", TaskKey: task.Key, Band: ptr(0)},
		{ProjectKey: "DSP", TaskKey: task.Key, ExecutionMode: model.ExecScript, Band: ptr(3)},
		{ProjectKey: "DSP", TaskKey: task.Key, Effort: "turbo"},
		{ProjectKey: "DSP", TaskKey: task.Key, ExecutionMode: "swarm"},
		{ProjectKey: "DSP", TaskKey: task.Key, ExecutionMode: "multi_agent"}, // reserved, not implemented
		{ProjectKey: "DSP", TaskKey: task.Key, RiskLevel: "R7"},
		{ProjectKey: "DSP", TaskKey: task.Key, State: model.RunRunning},
	} {
		if _, err := s.CreateDispatchRun(ctx, bad); appCode(err) != model.ErrCodeValidation {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
}

// A phase says what a run waits for within one state (PTM-865), so it ends with that state.
func TestDispatchRunPhaseBelongsToItsState(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	r, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude", Model: "claude-haiku-5-5", Band: ptr(1), Effort: "low", Meta: model.RunMeta{ReviewRound: 2}})
	if err != nil || r.Phase != "" || r.Meta != (model.RunMeta{ReviewRound: 2}) {
		t.Fatalf("created = %+v, %v", r, err)
	}
	for _, bad := range []model.DispatchRunPatch{
		{Phase: ptr(model.PhaseReviewing)},
		{Phase: ptr(model.RunPhase("bogus"))},
		{State: ptr(model.RunVerifying), Phase: ptr(model.PhaseMergeQueued)},
	} {
		if _, err := s.UpdateDispatchRun(ctx, r.ID, bad); appCode(err) != model.ErrCodeValidation {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	r, err = s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunVerifying), Phase: ptr(model.PhaseReviewing)})
	if err != nil || r.Phase != model.PhaseReviewing {
		t.Fatalf("reviewing = %+v, %v", r, err)
	}
	if _, err := s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunMerging), ExpectState: model.RunVerifying,
		ExpectPhase: ptr(model.RunPhase(""))}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("expected no phase, but the run is in one: %v", err)
	}
	r, err = s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{StatusNote: ptr("a note"), Meta: &model.RunMeta{MergePaused: true}})
	if err != nil || r.Phase != model.PhaseReviewing || r.Meta != (model.RunMeta{MergePaused: true}) {
		t.Fatalf("noted = %+v, %v", r, err)
	}
	r, err = s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunMerging), ExpectPhase: ptr(model.PhaseReviewing)})
	if err != nil || r.Phase != "" || !r.Meta.MergePaused {
		t.Fatalf("merging = %+v, %v", r, err)
	}
}

// Each decision raised for a run has its own link, and only the user's tasks can be one (PTM-865).
func TestDispatchRunDecisionLinks(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	r, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude", Model: "claude-haiku-5-5", Band: ptr(1), Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(title string) string {
		d, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DSP", Title: title, Kind: model.KindDecision, OwnerRole: model.OwnerUser})
		if err != nil {
			t.Fatal(err)
		}
		return d.Key
	}
	for _, bad := range []model.DispatchRunPatch{{ReviewTaskKey: ptr(task.Key)}, {GiveUpTaskKey: ptr(task.Key)}} {
		if _, err := s.UpdateDispatchRun(ctx, r.ID, bad); appCode(err) != model.ErrCodeValidation {
			t.Errorf("an agent's task as the decision: %v", err)
		}
	}
	launch, review, giveUp := ask("Launch?"), ask("Merge?"), ask("Continue?")
	if _, err := s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{ApprovalTaskKey: &launch, ReviewTaskKey: &review, GiveUpTaskKey: &giveUp}); err != nil {
		t.Fatal(err)
	}
	r, err = s.GetDispatchRun(ctx, r.ID)
	if err != nil || r.ApprovalTaskKey != launch || r.ReviewTaskKey != review || r.GiveUpTaskKey != giveUp {
		t.Fatalf("run = %+v, %v", r, err)
	}
	r, err = s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{ReviewTaskKey: ptr("")})
	if err != nil || r.ApprovalTaskKey != launch || r.ReviewTaskKey != "" || r.GiveUpTaskKey != giveUp {
		t.Fatalf("review unlinked: %+v, %v", r, err)
	}
}

func TestDispatchRunR3NeedsUserApproval(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)

	if _, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, RiskLevel: model.RiskR3}); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("R3 must start awaiting approval: %v", err)
	}
	r, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, RiskLevel: model.RiskR3, State: model.RunAwaitingApproval})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunLaunching)}); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("no approval task: %v", err)
	}
	// An agent-owned task cannot be the approval.
	if _, err := s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{ApprovalTaskKey: ptr(task.Key)}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("agent approval task: %v", err)
	}
	ask, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DSP", Title: "Approve deploy?", Kind: model.KindDecision, OwnerRole: model.OwnerUser})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{ApprovalTaskKey: ptr(ask.Key)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunLaunching)}); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("unresolved approval: %v", err)
	}
	// An agent cannot resolve the approval.
	if _, err := s.CompleteTask(ctx, "DSP", ask.Key, "approved", false, false, false, model.OwnerAgent, "rogue"); err == nil {
		t.Fatal("agent completed a for:user approval")
	}
	if _, err := s.CompleteTask(ctx, "DSP", ask.Key, "approved", true, false, false, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	r, err = s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunLaunching)})
	if err != nil || r.State != model.RunLaunching || r.ApprovalTaskKey != ask.Key {
		t.Fatalf("approved launch: %+v %v", r, err)
	}

	// Cancelling an awaiting R3 run never needs approval. (End the first: one active worker per task.)
	if _, err := s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled)}); err != nil {
		t.Fatal(err)
	}
	r3, _ := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, RiskLevel: model.RiskR3, State: model.RunAwaitingApproval})
	if _, err := s.UpdateDispatchRun(ctx, r3.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled)}); err != nil {
		t.Fatal(err)
	}
}

func TestLinkCommandQueue(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	run, _ := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})

	c1, err := s.EnqueueLinkCommand(ctx, model.LinkCommand{Machine: "mac", Kind: "script.run", RunID: run.ID, TimeoutSec: 60,
		Payload: json.RawMessage(`{"command":["make","test"]}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c1.ID, "cmd_") || c1.Status != model.CommandQueued || c1.TaskKey != task.Key || c1.ProjectKey != "DSP" {
		t.Fatalf("c1 = %+v", c1)
	}
	c2, _ := s.EnqueueLinkCommand(ctx, model.LinkCommand{Machine: "mac", Kind: "runner.probe"})
	if _, err := s.EnqueueLinkCommand(ctx, model.LinkCommand{Machine: "pi", Kind: "runner.probe"}); err != nil {
		t.Fatal(err)
	}

	got, err := s.ClaimLinkCommands(ctx, "mac", time.Minute, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != c1.ID || got[1].ID != c2.ID || got[0].Status != model.CommandDispatched || string(got[0].Payload) != `{"command":["make","test"]}` {
		t.Fatalf("claimed = %+v", got)
	}
	// The stream of every machine asks this 2.5 times a second: with nothing to send it only reads.
	v := s.WriteVersion()
	if again, err := s.ClaimLinkCommands(ctx, "mac", time.Minute, 0); err != nil || len(again) != 0 {
		t.Fatalf("re-claimed fresh dispatched commands: %+v %v", again, err)
	}
	if s.WriteVersion() != v {
		t.Fatal("a poll with nothing to send opened a write transaction")
	}
	// Dispatched commands older than redeliverAfter are re-sent (at-least-once).
	if again, _ := s.ClaimLinkCommands(ctx, "mac", -time.Second, 0); len(again) != 2 {
		t.Fatalf("stale redelivery = %d", len(again))
	}

	done, err := s.CompleteLinkCommand(ctx, c1.ID, model.CommandFailed, json.RawMessage(`{"excerpt":"FAIL Bearer abcdefghijklmn"}`), "exit 1 sk-abcdefghijklmnop", 1200)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != model.CommandFailed || done.DurationMS != 1200 || done.FinishedAt == "" ||
		strings.Contains(string(done.Result), "abcdefghijklmn") || strings.Contains(done.Error, "sk-abc") {
		t.Fatalf("done = %+v", done)
	}
	// Idempotent re-post keeps the first result.
	again, err := s.CompleteLinkCommand(ctx, c1.ID, model.CommandSucceeded, nil, "", 1)
	if err != nil || again.Status != model.CommandFailed {
		t.Fatalf("re-post = %+v %v", again, err)
	}
	if _, err := s.CompleteLinkCommand(ctx, c2.ID, "queued", nil, "", 0); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("bad status: %v", err)
	}
	if _, err := s.CompleteLinkCommand(ctx, c2.ID, model.CommandSucceeded, json.RawMessage(`{bad`), "", 0); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("bad json: %v", err)
	}
	if left, _ := s.ClaimLinkCommands(ctx, "mac", -time.Second, 0); len(left) != 1 || left[0].ID != c2.ID {
		t.Fatalf("left = %+v", left)
	}
	if _, err := s.EnqueueLinkCommand(ctx, model.LinkCommand{Machine: "mac", Kind: ""}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("no kind: %v", err)
	}
}

func TestDispatchOwnerIsolation(t *testing.T) {
	_, alice, bob := twoOwners(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, alice)
	run, err := alice.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	cmd, _ := alice.EnqueueLinkCommand(ctx, model.LinkCommand{Machine: "mac", Kind: "runner.probe"})
	alice.ReportProviderRateLimited(ctx, "claude", "", "", "")
	alice.UpsertMachineCapabilities(ctx, model.MachineCapabilities{Machine: "mac", DispatchEnabled: true})
	profiles, _ := alice.ListModelProfiles(ctx, ModelProfileFilter{})

	if _, err := bob.GetDispatchRun(ctx, run.ID); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob read alice's run: %v", err)
	}
	if _, err := bob.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled)}); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob cancelled alice's run: %v", err)
	}
	if runs, _ := bob.ListDispatchRuns(ctx, DispatchRunFilter{}); len(runs) != 0 {
		t.Fatalf("bob listed %d runs", len(runs))
	}
	if _, err := bob.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key}); err == nil {
		t.Fatal("bob dispatched alice's task")
	}
	if got, _ := bob.ClaimLinkCommands(ctx, "mac", -time.Second, 0); len(got) != 0 {
		t.Fatalf("bob claimed alice's commands: %+v", got)
	}
	if _, err := bob.CompleteLinkCommand(ctx, cmd.ID, model.CommandSucceeded, nil, "", 0); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob completed alice's command: %v", err)
	}
	if _, err := bob.EnqueueLinkCommand(ctx, model.LinkCommand{Machine: "mac", Kind: "x", RunID: run.ID}); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob attached a command to alice's run: %v", err)
	}
	if ok, _, _ := bob.ProviderAvailable(ctx, "claude", "mac", time.Now()); !ok {
		t.Fatal("alice's cooldown affected bob")
	}
	if m, _ := bob.ListMachineCapabilities(ctx); len(m) != 0 {
		t.Fatal("bob saw alice's machines")
	}
	if err := bob.DeleteModelProfile(ctx, profiles[0].ID); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob deleted alice's profile: %v", err)
	}
	if _, err := bob.SaveModelProfile(ctx, model.ModelProfile{ID: profiles[0].ID, Band: 1, Provider: "x", ModelSlug: "y"}); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob edited alice's profile: %v", err)
	}
	if _, err := bob.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{Mode: ptr(model.DispatchAuto)}); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob changed alice's settings: %v", err)
	}
	// Bob gets his own seeded profiles.
	if mine, _ := bob.ListModelProfiles(ctx, ModelProfileFilter{}); len(mine) != len(seedProfiles()) || mine[0].ID == profiles[0].ID {
		t.Fatalf("bob profiles = %+v", mine)
	}
}

func TestExpensiveRunsNeedApproval(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)

	ds, err := s.GetDispatchSettings(ctx, "DSP")
	if err != nil {
		t.Fatal(err)
	}
	if ds.ApproveFromExpense != 5 || ds.ConsultBand != 6 {
		t.Fatalf("defaults = %+v", ds)
	}
	// Each run is cancelled once created, since a task has one active worker run at a time.
	run := func(provider, slug, effort, state string, band int) (model.DispatchRun, error) {
		r, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Band: ptr(band),
			Provider: provider, Model: slug, Effort: effort, State: state, RiskLevel: model.RiskR1})
		if err == nil {
			_, err = s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled)})
		}
		return r, err
	}
	// Below E5 runs without approval, whatever its band. These are also the first runs, so
	// the default profiles are seeded on demand.
	for _, c := range []struct {
		provider, slug, effort string
		band                   int
	}{
		{"antigravity", "gemini-4-carbon", "low", 8},
		{"antigravity", "gemini-4-carbon", "medium", 8},
		{"antigravity", "gemini-4-neon", "high", 7},
	} {
		if r, err := run(c.provider, c.slug, c.effort, "", c.band); err != nil || r.RiskLevel != model.RiskR1 {
			t.Fatalf("%s %s: %+v %v", c.slug, c.effort, r, err)
		}
	}
	// E5 and anything without a known tier is forced to R3 and waits for the user.
	for _, c := range []struct{ provider, slug, effort string }{
		{"claude", "claude-opus-5-5", "high"},
		{"claude", "claude-opus-5-5", "xhigh"},
		{"antigravity", "gemini-4-neon", "xhigh"},
		{"antigravity", "gemini-4-carbon", "high"},
		{"claude", "claude-fable-5-2", "low"}, // no profile
		{"claude", "claude-sonnet-5-5", ""},   // no profile at this effort
		{"", "", ""},
	} {
		if _, err := run(c.provider, c.slug, c.effort, "", 4); appCode(err) != model.ErrCodeGuardrailUserTask {
			t.Fatalf("%q %q queued: %v", c.slug, c.effort, err)
		}
		r, err := run(c.provider, c.slug, c.effort, model.RunAwaitingApproval, 4)
		if err != nil || r.RiskLevel != model.RiskR3 {
			t.Fatalf("%q %q awaiting: %+v %v", c.slug, c.effort, r, err)
		}
	}
	// A script run uses no model, so it has no expense.
	if sr, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, ExecutionMode: model.ExecScript}); err != nil {
		t.Fatalf("script: %v", err)
	} else if _, err := s.UpdateDispatchRun(ctx, sr.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled)}); err != nil {
		t.Fatal(err)
	}

	// A custom profile with no tier asks; once it has one, it follows the line. A project
	// profile overrides the global one for the same slot.
	custom, err := s.SaveModelProfile(ctx, model.ModelProfile{Band: 2, Provider: "codex", ModelSlug: "gpt-6-luna", Enabled: true})
	if err != nil || custom.ExpenseTier != nil {
		t.Fatalf("custom: %+v %v", custom, err)
	}
	if _, err := run("codex", "gpt-6-luna", "", "", 2); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("untiered: %v", err)
	}
	custom.ExpenseTier = ptr(model.ExpenseFree)
	if custom, err = s.SaveModelProfile(ctx, custom); err != nil || custom.ExpenseTier == nil || *custom.ExpenseTier != 0 {
		t.Fatalf("free: %+v %v", custom, err)
	}
	if _, err := run("codex", "gpt-6-luna", "", "", 2); err != nil {
		t.Fatalf("free tier: %v", err)
	}
	if _, err := s.SaveModelProfile(ctx, model.ModelProfile{ProjectKey: "DSP", Band: 2, Provider: "codex", ModelSlug: "gpt-6-luna",
		ExpenseTier: ptr(5), Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := run("codex", "gpt-6-luna", "", "", 2); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("project override: %v", err)
	}
	for _, bad := range []int{-1, 6} {
		custom.ExpenseTier = ptr(bad)
		if _, err := s.SaveModelProfile(ctx, custom); appCode(err) != model.ErrCodeValidation {
			t.Fatalf("tier %d: %v", bad, err)
		}
	}

	// The user can move the line, up to 6 = never; out-of-range values are refused.
	if ds, err = s.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{ApproveFromExpense: ptr(3), ConsultBand: ptr(4)}); err != nil ||
		ds.ApproveFromExpense != 3 || ds.ConsultBand != 4 {
		t.Fatalf("patch: %+v %v", ds, err)
	}
	if _, err := run("antigravity", "gemini-4-carbon", "low", "", 8); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("E3 after lowering: %v", err)
	}
	if _, err := s.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{ApproveFromExpense: ptr(6)}); err != nil {
		t.Fatal(err)
	}
	if _, err := run("claude", "claude-fable-5-2", "low", "", 9); err != nil {
		t.Fatalf("never ask: %v", err)
	}
	for _, bad := range []model.DispatchSettingsPatch{{ApproveFromExpense: ptr(0)}, {ApproveFromExpense: ptr(7)}, {ConsultBand: ptr(10)}} {
		if _, err := s.UpdateDispatchSettings(ctx, "DSP", bad); appCode(err) != model.ErrCodeValidation {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
}

func TestDefaultLadderExpenseTiers(t *testing.T) {
	// Spec §5.4 "Expense ladder".
	want := map[string]int{
		"haiku/low": 1, "haiku/medium": 1, "haiku/high": 1, "haiku/xhigh": 1,
		"hydrogen/low": 2, "hydrogen/medium": 2, "sonnet/low": 2, "neon/low": 2,
		"hydrogen/high": 3, "sonnet/medium": 3, "sonnet/high": 3, "opus/low": 3, "neon/medium": 3, "carbon/low": 3,
		"hydrogen/xhigh": 4, "sonnet/xhigh": 4, "opus/medium": 4, "neon/high": 4, "carbon/medium": 4,
		"opus/high": 5, "opus/xhigh": 5, "neon/xhigh": 5, "carbon/high": 5,
	}
	for _, p := range DefaultModelProfiles {
		name := ""
		for _, n := range []string{"haiku", "sonnet", "opus", "hydrogen", "neon", "carbon"} {
			if strings.Contains(p.ModelSlug, n) {
				name = n
			}
		}
		key := name + "/" + p.Effort
		if p.ExpenseTier == nil || *p.ExpenseTier != want[key] {
			t.Errorf("%s %s: tier %v, want %d", p.Provider, key, p.ExpenseTier, want[key])
		}
	}
}

func TestDefaultLadderMatchesApprovedBands(t *testing.T) {
	// PTM-319: Claude and Gemini share a priority; Fable is excluded; Carbon has no xhigh.
	want := map[string]int{
		"claude/claude-haiku-5-5/low": 1, "claude/claude-haiku-5-5/xhigh": 2, "antigravity/gemini-4-hydrogen/low": 2,
		"claude/claude-sonnet-5-5/medium": 4, "antigravity/gemini-4-neon/medium": 6, "claude/claude-opus-5-5/medium": 6,
		"claude/claude-opus-5-5/high": 7, "antigravity/gemini-4-neon/xhigh": 8, "antigravity/gemini-4-carbon/high": 9,
	}
	got := map[string]int{}
	for _, p := range DefaultModelProfiles {
		if p.Priority != 10 || p.CostWeight <= 0 || !model.ValidEffort(p.Effort) || p.Effort == "" {
			t.Fatalf("profile %+v", p)
		}
		if strings.Contains(p.ModelSlug, "fable") || (strings.Contains(p.ModelSlug, "carbon") && p.Effort == model.EffortXHigh) {
			t.Fatalf("unexpected profile %+v", p)
		}
		k := p.Provider + "/" + p.ModelSlug + "/" + p.Effort
		if _, dup := got[k]; dup {
			t.Fatalf("duplicate %s", k)
		}
		got[k] = p.Band
	}
	for k, b := range want {
		if got[k] != b {
			t.Fatalf("%s in band %d, want %d", k, got[k], b)
		}
	}
}

func TestDispatchRunRoleAndMove(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	first, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	if first.Role != model.RoleWorker || first.Move != model.MoveNone {
		t.Fatalf("defaults: role=%q move=%q", first.Role, first.Move)
	}
	consult, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, ParentRunID: &first.ID,
		Role: model.RoleConsult, Move: model.MoveConsult, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetDispatchRun(ctx, consult.ID)
	if err != nil || got.Role != model.RoleConsult || got.Move != model.MoveConsult || *got.ParentRunID != first.ID {
		t.Fatalf("consult run: %+v %v", got, err)
	}
	failed := model.RunFailed
	if _, err := s.UpdateDispatchRun(ctx, first.ID, model.DispatchRunPatch{State: &failed}); err != nil {
		t.Fatal(err)
	}
	for _, mv := range []string{model.MoveTriageRetry, model.MovePlanRetry, model.MoveJump, model.MoveLateral, model.MoveFailover, model.MoveResume} {
		r, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, ParentRunID: &first.ID, Move: mv,
			Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
		if err != nil || r.Move != mv {
			t.Fatalf("move %s: %+v %v", mv, r, err)
		}
		if _, err := s.UpdateDispatchRun(ctx, r.ID, model.DispatchRunPatch{State: &failed}); err != nil { // one active worker per task (PTM-447)
			t.Fatal(err)
		}
	}
	for _, bad := range []model.NewDispatchRun{
		{ProjectKey: "DSP", TaskKey: task.Key, Role: "boss"},
		{ProjectKey: "DSP", TaskKey: task.Key, Move: "teleport"},
	} {
		if _, err := s.CreateDispatchRun(ctx, bad); appCode(err) != model.ErrCodeValidation {
			t.Fatalf("%+v: want validation error, got %v", bad, err)
		}
	}
}

func freeInBand(band int) int {
	n := 0
	for _, p := range DefaultFreeProfiles {
		if p.Band == band && p.Enabled {
			n++
		}
	}
	return n
}

func enabledSeeds() int {
	n := 0
	for _, p := range seedProfiles() {
		if p.Enabled {
			n++
		}
	}
	return n
}

// PTM-308: free presets rank first in their band, sit in bands 1-3, never need approval,
// carry a quota envelope and their provider's data terms, and avoid denied endpoints.
func TestDefaultFreeProfiles(t *testing.T) {
	settings := model.DefaultDispatchSettings("X")
	settings.ApproveFromExpense = 1 // even the strictest paid line leaves free alone
	seen := map[string]bool{}
	for _, p := range DefaultFreeProfiles {
		k := p.Provider + "/" + p.ModelSlug
		if seen[k] {
			t.Fatalf("duplicate %s", k)
		}
		seen[k] = true
		if p.Band < 1 || p.Band > 3 || p.Priority != 5 || p.CostWeight != 0 || p.Effort != "" || p.Locality != "cloud" {
			t.Errorf("%s: %+v", k, p)
		}
		if p.ExpenseTier == nil || *p.ExpenseTier != model.ExpenseFree || risk.NeedsApproval(settings, p.ExpenseTier) {
			t.Errorf("%s needs approval or is not tier free", k)
		}
		pre, ok := model.ProviderPresets[p.Provider]
		if !ok || pre.TrainsOnData != p.TrainsOnData || pre.NonCommercialOnly != p.NonCommercialOnly || pre.ZeroDataRetention != p.ZeroDataRetention {
			t.Errorf("%s terms differ from its preset %+v", k, pre)
		}
		for _, bad := range DeniedFreeEndpoints {
			if strings.Contains(pre.BaseURL, bad) {
				t.Errorf("%s uses denied endpoint %s", k, bad)
			}
		}
		q, ok := model.QuotaOf(p.Capabilities)
		if !ok || (q.Reset != model.QuotaResetUTC && q.Reset != model.QuotaResetPacific) {
			t.Errorf("%s envelope %+v", k, q)
		}
		wantScope := model.CooldownPerOrg
		if model.PerModelQuotaProviders[p.Provider] {
			wantScope = model.CooldownPerModel
		}
		if q.CooldownScope != wantScope {
			t.Errorf("%s cooldown_scope %q, QuotaPool says %q", k, q.CooldownScope, wantScope)
		}
		if p.Provider == "cerebras" || p.Provider == "ovh" || strings.Contains(p.ModelSlug, "pollinations") { // ovh: PTM-394
			t.Errorf("trial or non-OpenAI-compatible provider seeded: %s", k)
		}
		if p.Provider == "openai" && p.Enabled {
			t.Error("OpenAI's data-sharing tier must be seeded disabled")
		}
	}
	if q, _ := model.QuotaOf(findFree(t, "groq").Capabilities); q.TPM != 8000 {
		t.Fatalf("groq tpm = %d", q.TPM)
	}
	if q, _ := model.QuotaOf(findFree(t, "openrouter").Capabilities); q.RPD != 50 {
		t.Fatalf("openrouter rpd = %d", q.RPD)
	}

	// Seeded rows keep the envelope, terms and enabled flag, and rank before paid ones.
	s := newTestStore(t)
	dispatchFixture(t, s)
	band2, err := s.ListModelProfiles(context.Background(), ModelProfileFilter{Band: 2, EnabledOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	ranked := dispatch.BandCandidates(band2, 2, nil, nil)
	if len(ranked) == 0 || ranked[0].Priority != 5 || ranked[len(ranked)-1].Priority != 10 {
		t.Fatalf("band 2 order: %+v", ranked)
	}
	for _, p := range band2 {
		if p.Provider == "gemini" {
			if q, ok := model.QuotaOf(p.Capabilities); !ok || q.Reset != model.QuotaResetPacific || !p.TrainsOnData {
				t.Fatalf("stored gemini profile: %+v", p)
			}
		}
	}
	all, _ := s.ListModelProfiles(context.Background(), ModelProfileFilter{})
	for _, p := range all {
		if p.Provider == "openai" && p.Enabled {
			t.Fatal("openai stored enabled")
		}
	}
}

func findFree(t *testing.T, provider string) model.ModelProfile {
	t.Helper()
	for _, p := range DefaultFreeProfiles {
		if p.Provider == provider {
			return p
		}
	}
	t.Fatalf("no free %s profile", provider)
	return model.ModelProfile{}
}

// PTM-407: exploration settings round-trip and are validated; a run records the band it
// explored from, which must be above its own band.
func TestDispatchExplorationSettingsAndRuns(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)

	ds, err := s.GetDispatchSettings(ctx, "DSP")
	if err != nil || ds.ExploreRate != model.DefaultExploreRate || ds.ExploreDailyCap != model.DefaultExploreDailyCap {
		t.Fatalf("defaults: %+v, %v", ds, err)
	}
	if ds, err = s.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{ExploreRate: ptr(0.25), ExploreDailyCap: ptr(0)}); err != nil {
		t.Fatal(err)
	}
	if ds, err = s.GetDispatchSettings(ctx, "DSP"); err != nil || ds.ExploreRate != 0.25 || ds.ExploreDailyCap != 0 {
		t.Fatalf("after update: %+v, %v", ds, err)
	}
	for _, p := range []model.DispatchSettingsPatch{{ExploreRate: ptr(0.6)}, {ExploreRate: ptr(-0.1)}, {ExploreDailyCap: ptr(-1)}, {ExploreDailyCap: ptr(101)}} {
		if _, err := s.UpdateDispatchSettings(ctx, "DSP", p); appCode(err) != model.ErrCodeValidation {
			t.Fatalf("patch %+v accepted: %v", p, err)
		}
	}

	if _, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude",
		Model: "claude-haiku-5-5", Effort: "low", Band: ptr(2), ExploreFromBand: 2}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("explore_from_band at the run's band accepted: %v", err)
	}
	r, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude",
		Model: "claude-haiku-5-5", Effort: "low", Band: ptr(1), ExploreFromBand: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetDispatchRun(ctx, r.ID); err != nil || got.ExploreFromBand != 2 {
		t.Fatalf("run = %+v, %v", got, err)
	}
}

// PTM-431: the seeded Groq free profile carries Groq's 2026-12-14 limits.
func TestSeededGroqQuota(t *testing.T) {
	for _, p := range DefaultFreeProfiles {
		if p.Provider != "groq" {
			continue
		}
		q, ok := model.QuotaOf(p.Capabilities)
		if !ok || q.RPM != 10 || q.RPD != 100 || q.TPM != 8000 || q.TPD != 200000 || q.CooldownScope != model.CooldownPerModel {
			t.Fatalf("groq %s quota = %+v (ok %v)", p.ModelSlug, q, ok)
		}
		return
	}
	t.Fatal("no seeded groq profile")
}

// PTM-447: a task has at most one active worker run. A second one is a CONFLICT naming the
// first; consult runs (failure diagnosis, reviews) may run beside it; once the worker ends, a
// new worker may start.
func TestOneActiveWorkerRunPerTask(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	newRun := func(role string) model.NewDispatchRun {
		in := model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Role: role, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"}
		if role == model.RoleConsult {
			in.Move = model.MoveConsult
		}
		return in
	}
	first, err := s.CreateDispatchRun(ctx, newRun(model.RoleWorker))
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateDispatchRun(ctx, newRun(model.RoleWorker))
	if appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), fmt.Sprintf("already has dispatch run %d (queued)", first.ID)) {
		t.Fatalf("second active worker: want CONFLICT naming run %d, got %v", first.ID, err)
	}
	if _, err := s.CreateDispatchRun(ctx, newRun(model.RoleConsult)); err != nil {
		t.Fatalf("consult beside the worker: %v", err)
	}
	review := newRun(model.RoleConsult)
	review.Purpose = model.PurposeReview
	if _, err := s.CreateDispatchRun(ctx, review); err != nil {
		t.Fatalf("review beside the worker: %v", err)
	}
	cancelled := model.RunCancelled
	if _, err := s.UpdateDispatchRun(ctx, first.ID, model.DispatchRunPatch{State: &cancelled}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDispatchRun(ctx, newRun(model.RoleWorker)); err != nil {
		t.Fatalf("worker after the first ended: %v", err)
	}
}

// PTM-447: concurrent inserts of a worker run for one task create exactly one, whatever the
// caller checked beforehand; the rest fail with CONFLICT.
func TestConcurrentWorkerRunsCreateOne(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	const n = 8
	errs := make(chan error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	ok := 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case appCode(err) != model.ErrCodeConflict:
			t.Errorf("want CONFLICT, got %v", err)
		}
	}
	runs, err := s.ListDispatchRuns(ctx, DispatchRunFilter{TaskKey: task.Key, ActiveOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if ok != 1 || len(runs) != 1 {
		t.Fatalf("created %d runs (%d active), want exactly 1", ok, len(runs))
	}
}

func TestAgentDispatchStoreSupport(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	task2, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DSP", Title: "Leaf 2", Difficulty: "easy"})
	if err != nil {
		t.Fatal(err)
	}
	task3, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DSP", Title: "Leaf 3", Difficulty: "easy"})
	if err != nil {
		t.Fatal(err)
	}

	// Default agent limits and patch validation.
	ds, err := s.GetDispatchSettings(ctx, "DSP")
	if err != nil {
		t.Fatal(err)
	}
	if ds.AgentApproveFromExpense != 4 || ds.AgentMaxActiveRuns != 3 || ds.AgentMaxSpawnsPerHour != 10 || ds.AgentMaxPendingApprovals != 3 {
		t.Fatalf("agent defaults = %+v", ds)
	}
	for name, patch := range map[string]model.DispatchSettingsPatch{
		"agent_approve_neg":  {AgentApproveFromExpense: ptr(-1)},
		"agent_approve_high": {AgentApproveFromExpense: ptr(7)},
		"agent_active_neg":   {AgentMaxActiveRuns: ptr(-1)},
		"agent_active_high":  {AgentMaxActiveRuns: ptr(101)},
		"agent_spawns_neg":   {AgentMaxSpawnsPerHour: ptr(-1)},
		"agent_spawns_high":  {AgentMaxSpawnsPerHour: ptr(1001)},
		"agent_pending_neg":  {AgentMaxPendingApprovals: ptr(-1)},
		"agent_pending_high": {AgentMaxPendingApprovals: ptr(51)},
	} {
		if _, err := s.UpdateDispatchSettings(ctx, "DSP", patch); appCode(err) != model.ErrCodeValidation {
			t.Fatalf("%s: want validation error, got %v", name, err)
		}
	}

	// read_only + script is rejected.
	if _, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{
		ProjectKey: "DSP", TaskKey: task.Key, Action: model.RequestDispatch,
		Payload: model.DispatchRequestPayload{Script: []string{"echo", "hi"}, ReadOnly: true},
	}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("read_only script: want validation error, got %v", err)
	}

	// Store defense-in-depth: E3 (sonnet medium) is allowed queued for an agent; E4 (opus medium)
	// requires awaiting_approval even though project approve_from_expense is 5.
	e3, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{
		ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude", Model: "claude-sonnet-5-5",
		Effort: "medium", AgentName: "d-worker-1", RequestedByAgent: "caller",
	})
	if err != nil {
		t.Fatalf("E3 queued for agent failed: %v", err)
	}
	if e3.RequestedByAgent != "caller" {
		t.Fatalf("requested_by_agent = %q", e3.RequestedByAgent)
	}
	if _, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{
		ProjectKey: "DSP", TaskKey: task2.Key, Provider: "claude", Model: "claude-opus-5-5",
		Effort: "medium", AgentName: "d-worker-2", RequestedByAgent: "caller",
	}); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("E4 queued for agent: want guardrail error, got %v", err)
	}

	// Filtering by RequestedByAgent and counting top-level spawns (excluding failovers/consults).
	byCaller, err := s.ListDispatchRuns(ctx, DispatchRunFilter{ProjectKey: "DSP", RequestedByAgent: "CALLER"})
	if err != nil || len(byCaller) != 1 || byCaller[0].ID != e3.ID {
		t.Fatalf("filter by caller = %+v, err=%v", byCaller, err)
	}
	since := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	cnt, oldest, err := s.CountAgentSpawnsSince(ctx, "DSP", since)
	if err != nil || cnt != 1 || oldest != e3.CreatedAt {
		t.Fatalf("spawns since = %d %q %v", cnt, oldest, err)
	}
	if _, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{
		ProjectKey: "DSP", TaskKey: task.Key, Role: model.RoleConsult, Move: model.MoveConsult,
		Provider: "claude", Model: "claude-haiku-5-5", Effort: "low", RequestedByAgent: "caller",
	}); err != nil {
		t.Fatal(err)
	}
	cancelled := model.RunCancelled
	if _, err := s.UpdateDispatchRun(ctx, e3.ID, model.DispatchRunPatch{State: &cancelled}); err != nil {
		t.Fatal(err)
	}
	failover, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{
		ProjectKey: "DSP", TaskKey: task.Key, FailoverFromRunID: &e3.ID, Move: model.MoveFailover,
		Provider: "claude", Model: "claude-haiku-5-5", Effort: "low", RequestedByAgent: "caller",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cnt2, _, err := s.CountAgentSpawnsSince(ctx, "DSP", since); err != nil || cnt2 != 1 {
		t.Fatalf("failover/consult should not count toward spawns: %d %v", cnt2, err)
	}
	_ = failover

	// AgentIsDispatchedWorker matches both active and historical runs (and not callers).
	if ok, err := s.AgentIsDispatchedWorker(ctx, "d-worker-1"); err != nil || !ok {
		t.Fatalf("historical worker: got %v, %v", ok, err)
	}
	if ok, err := s.AgentIsDispatchedWorker(ctx, "caller"); err != nil || ok {
		t.Fatalf("caller flagged as worker: got %v, %v", ok, err)
	}

	// Setting agent_approve_from_expense=0 refuses even free E0 models queued by an agent.
	if _, err := s.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{AgentApproveFromExpense: ptr(0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{
		ProjectKey: "DSP", TaskKey: task3.Key, Provider: "groq", Model: "openai/gpt-oss-20b",
		AgentName: "d-worker-3", RequestedByAgent: "caller",
	}); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("E0 with line 0: want guardrail error, got %v", err)
	}
}
