package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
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
		ds.MaxVerifyRetries != 2 || ds.MaxEscalations != 1 || ds.MaxFailovers != 2 || ds.PreferredAdapter != "t3" {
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
	if len(all) != len(DefaultModelProfiles) {
		t.Fatalf("seeded %d profiles, want %d", len(all), len(DefaultModelProfiles))
	}
	fast, _ := s.ListModelProfiles(ctx, ModelProfileFilter{Tier: model.TierFast, EnabledOnly: true})
	if len(fast) != 1 || fast[0].Source != "default" || fast[0].Locality != "cloud" {
		t.Fatalf("fast = %+v", fast)
	}

	// A project override sorts before the global default.
	local, err := s.SaveModelProfile(ctx, model.ModelProfile{ProjectKey: "DSP", Tier: model.TierFast, Provider: "Ollama",
		ModelSlug: "qwen3-coder", Locality: "local", Priority: 50, Enabled: true, Options: json.RawMessage(`{"num_ctx":32768}`)})
	if err != nil {
		t.Fatal(err)
	}
	if local.Provider != "ollama" || local.ProjectKey != "DSP" || local.Source != "user" {
		t.Fatalf("saved = %+v", local)
	}
	fast, _ = s.ListModelProfiles(ctx, ModelProfileFilter{ProjectKey: "DSP", Tier: model.TierFast})
	if len(fast) != 2 || fast[0].ID != local.ID {
		t.Fatalf("project order = %+v", fast)
	}
	if _, err := s.SaveModelProfile(ctx, model.ModelProfile{ProjectKey: "DSP", Tier: model.TierFast, Provider: "ollama", ModelSlug: "qwen3-coder"}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("duplicate: %v", err)
	}
	local.Priority = 5
	local.Enabled = false
	if upd, err := s.SaveModelProfile(ctx, local); err != nil || upd.Priority != 5 || upd.Enabled {
		t.Fatalf("update: %+v %v", upd, err)
	}
	for _, bad := range []model.ModelProfile{
		{Tier: "zero", Provider: "x", ModelSlug: "y"},
		{Tier: model.TierFast, ModelSlug: "y"},
		{Tier: model.TierFast, Provider: "x", ModelSlug: "y", Locality: "moon"},
		{Tier: model.TierFast, Provider: "x", ModelSlug: "y", Options: json.RawMessage(`"no"`)},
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
	if len(enabled) != len(DefaultModelProfiles)-1 {
		t.Fatalf("enabled after delete+seed = %d", len(enabled))
	}
	if err := s.DeleteModelProfile(ctx, local.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteModelProfile(ctx, local.ID); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("second delete: %v", err)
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
		Model: "claude-haiku-5-5", ModelTier: model.TierFast, ParentBranch: "main", TaskBranch: "dsp-1", Adapter: "t3"})
	if err != nil {
		t.Fatal(err)
	}
	if r.State != model.RunQueued || r.AttemptNum != 1 || r.RiskLevel != model.RiskR1 || r.ExecutionMode != model.ExecSingleAgent ||
		r.Provider != "claude" || r.TaskKey != task.Key || r.ProjectKey != "DSP" || string(r.Options) != "{}" {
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
	if r2.AttemptNum != 2 || r2.FailoverFromRunID == nil || *r2.FailoverFromRunID != r.ID || r2.ModelTier != model.TierZero {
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
		{ProjectKey: "DSP", TaskKey: task.Key, ModelTier: "huge"},
		{ProjectKey: "DSP", TaskKey: task.Key, ExecutionMode: "swarm"},
		{ProjectKey: "DSP", TaskKey: task.Key, RiskLevel: "R7"},
		{ProjectKey: "DSP", TaskKey: task.Key, State: model.RunRunning},
	} {
		if _, err := s.CreateDispatchRun(ctx, bad); appCode(err) != model.ErrCodeValidation {
			t.Fatalf("%+v: %v", bad, err)
		}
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

	// Cancelling an awaiting R3 run never needs approval.
	r3, _ := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, RiskLevel: model.RiskR3, State: model.RunAwaitingApproval})
	if _, err := s.UpdateDispatchRun(ctx, r3.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled)}); err != nil {
		t.Fatal(err)
	}
}

func TestLinkCommandQueue(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	run, _ := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key})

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
	if again, _ := s.ClaimLinkCommands(ctx, "mac", time.Minute, 0); len(again) != 0 {
		t.Fatalf("re-claimed fresh dispatched commands: %+v", again)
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
	run, err := alice.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key})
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
	if _, err := bob.SaveModelProfile(ctx, model.ModelProfile{ID: profiles[0].ID, Tier: model.TierFast, Provider: "x", ModelSlug: "y"}); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob edited alice's profile: %v", err)
	}
	if _, err := bob.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{Mode: ptr(model.DispatchAuto)}); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob changed alice's settings: %v", err)
	}
	// Bob gets his own seeded profiles.
	if mine, _ := bob.ListModelProfiles(ctx, ModelProfileFilter{}); len(mine) != len(DefaultModelProfiles) || mine[0].ID == profiles[0].ID {
		t.Fatalf("bob profiles = %+v", mine)
	}
}
