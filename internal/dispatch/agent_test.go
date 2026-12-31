package dispatch_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

func joinCaller(e *env, name string) model.Agent {
	e.t.Helper()
	a, err := e.st.JoinTeam(e.ctx, model.JoinRequest{Project: "DSP", Name: name})
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func appCode(err error) string {
	var ae *model.AppError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

func TestInfoModelsLimitsAndCallerStatus(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{AllowTrainingFreeTiers: ptr(false), ExploreRate: ptr(0.0)})
	joinCaller(e, "ivory")

	// Cool antigravity:gemini globally.
	if _, err := e.st.ReportProviderRateLimited(e.ctx, "antigravity:gemini", model.ProviderScopeGlobal, "quota", e.now.Add(time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	// Disable one model profile via project override.
	if _, err := e.st.SaveModelProfile(e.ctx, model.ModelProfile{
		ProjectKey: "DSP", Band: 1, Provider: "claude", ModelSlug: "claude-haiku-5-5",
		Effort: "low", Locality: "cloud", Priority: 10, CostWeight: 0.25, Enabled: false,
	}); err != nil {
		t.Fatal(err)
	}

	info, err := e.o.Info(e.ctx, "DSP", "ivory", model.DispatchInfoFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if !info.Caller.CanSpawn || info.Caller.Agent != "ivory" {
		t.Fatalf("caller = %+v", info.Caller)
	}
	if info.Limits.EffectiveApproveFromExpense != 4 || info.Limits.AgentMaxActiveRuns != 3 || info.Limits.AgentMaxSpawnsPerHour != 10 || info.Limits.AgentMaxPendingApprovals != 3 {
		t.Fatalf("limits = %+v", info.Limits)
	}
	if info.Limits.ScriptsAllowedForAgents || info.Limits.RecursionDepthMax != 1 {
		t.Fatalf("unexpected policy flags: %+v", info.Limits)
	}
	if len(info.Machines) != 1 || !info.Machines[0].Online || info.Machines[0].FreeSlots != 4 {
		t.Fatalf("machines = %+v", info.Machines)
	}

	find := func(provider, slug, effort string) *model.DispatchModelInfo {
		for i := range info.Models {
			m := &info.Models[i]
			if m.Provider == provider && m.Model == slug && m.Effort == effort {
				return m
			}
		}
		return nil
	}
	if m := find("claude", "claude-haiku-5-5", "low"); m == nil || m.Status != model.ModelStatusUnavailable || m.UnavailableReason != "disabled" {
		t.Fatalf("disabled haiku = %+v", m)
	}
	if m := find("claude", "claude-sonnet-5-5", "medium"); m == nil || m.Status != model.ModelStatusAutonomous {
		t.Fatalf("E3 sonnet med = %+v", m)
	}
	if m := find("claude", "claude-opus-5-5", "medium"); m == nil || m.Status != model.ModelStatusNeedsApproval {
		t.Fatalf("E4 opus med = %+v", m)
	}
	if m := find("antigravity", "gemini-4-hydrogen", "low"); m == nil || m.Status != model.ModelStatusUnavailable || !strings.Contains(m.UnavailableReason, "rate limited") {
		t.Fatalf("cooled gemini = %+v", m)
	}
	if m := find("gemini", "gemini-3.5-flash-lite", ""); m == nil || m.Status != model.ModelStatusUnavailable || !strings.Contains(m.UnavailableReason, "trains on data") {
		t.Fatalf("training model = %+v", m)
	}

	// RunnableOnly filter drops unavailable models.
	filtered, err := e.o.Info(e.ctx, "DSP", "ivory", model.DispatchInfoFilter{RunnableOnly: true, MaxExpenseTier: ptr(3)})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.Models) == 0 {
		t.Fatal("expected runnable autonomous models")
	}
	for _, m := range filtered.Models {
		if m.Status == model.ModelStatusUnavailable || m.ExpenseTier == nil || *m.ExpenseTier > 3 {
			t.Fatalf("unexpected model in filtered list: %+v", m)
		}
	}
}

func TestDispatchForAgentGatingAndCaps(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{ExploreRate: ptr(0.0)})
	joinCaller(e, "ivory")

	// E3 launches autonomously (and async leaves it queued until LaunchQueued runs).
	t1 := e.task("E3 leaf", model.DifficultyMedium)
	r1, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{
		Project: "DSP", Task: t1.Key, Target: dispatch.Target{Provider: "claude", Model: "claude-sonnet-5-5", Effort: "medium"}, AsyncLaunch: true,
	})
	if err != nil {
		t.Fatalf("E3 dispatch failed: %v", err)
	}
	if r1.State != model.RunQueued || r1.RequestedByAgent != "ivory" {
		t.Fatalf("r1 = %+v", r1)
	}
	r1, err = e.o.LaunchQueued(e.ctx, r1.ID)
	if err != nil || r1.State != model.RunRunning {
		t.Fatalf("LaunchQueued = %+v, %v", r1, err)
	}
	// Calling LaunchQueued again is a safe no-op.
	if again, err := e.o.LaunchQueued(e.ctx, r1.ID); err != nil || again.State != model.RunRunning {
		t.Fatalf("second LaunchQueued = %+v, %v", again, err)
	}

	// Dispatched worker cannot spawn (recursion depth max 1).
	tRec := e.task("Recursion", model.DifficultyEasy)
	if _, err := e.o.DispatchForAgent(e.ctx, r1.AgentName, dispatch.Request{Project: "DSP", Task: tRec.Key}); appCode(err) != model.ErrCodeForbidden {
		t.Fatalf("recursion: want FORBIDDEN, got %v", err)
	}
	// Unknown agent cannot spawn.
	if _, err := e.o.DispatchForAgent(e.ctx, "ghost", dispatch.Request{Project: "DSP", Task: tRec.Key}); appCode(err) != model.ErrCodeForbidden {
		t.Fatalf("ghost: want FORBIDDEN, got %v", err)
	}
	// Scripts are forbidden.
	if _, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{Project: "DSP", Task: tRec.Key, Script: []string{"echo", "hi"}}); appCode(err) != model.ErrCodeForbidden {
		t.Fatalf("script: want FORBIDDEN, got %v", err)
	}
	// for:user task is refused.
	userTask, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "User decision", Kind: model.KindDecision, OwnerRole: model.OwnerUser})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{Project: "DSP", Task: userTask.Key}); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("user task: want GUARDRAIL_USER_TASK, got %v", err)
	}
	// Composite task is refused.
	parent := e.task("Parent", model.DifficultyEasy)
	if _, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Child", ParentRef: parent.Key}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{Project: "DSP", Task: parent.Key}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("composite task: want VALIDATION_ERROR, got %v", err)
	}
	// Blocked task is refused.
	blocked := e.task("Blocked", model.DifficultyEasy)
	if _, _, err := e.st.AddDependency(e.ctx, "DSP", blocked.Key, t1.Key, model.OwnerAgent, "ivory"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{Project: "DSP", Task: blocked.Key}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("blocked task: want CONFLICT, got %v", err)
	}
	// Preview reflects agent approval ceiling (distinct file_refs so t1 doesn't overlap).
	t4, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "E4 leaf", Difficulty: model.DifficultyHard,
		AcceptanceCriteria: "go test ./... passes", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{"e4.go"}})
	if err != nil {
		t.Fatal(err)
	}
	pv, err := e.o.PreviewForAgent(e.ctx, "ivory", "DSP", t4.Key, dispatch.Target{Provider: "claude", Model: "claude-opus-5-5", Effort: "medium"}, false)
	if err != nil || !pv.NeedsApproval {
		t.Fatalf("PreviewForAgent E4 = %+v, %v", pv, err)
	}
	// E4 parks awaiting_approval behind a for:user task.
	r4, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{
		Project: "DSP", Task: t4.Key, Target: dispatch.Target{Provider: "claude", Model: "claude-opus-5-5", Effort: "medium"},
	})
	if err != nil || r4.State != model.RunAwaitingApproval || r4.ApprovalTaskKey == "" {
		t.Fatalf("E4 run = %+v, %v", r4, err)
	}

	// Pending approvals cap blocks another gated run.
	e.settings(model.DispatchSettingsPatch{AgentMaxPendingApprovals: ptr(1)})
	t5, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "E4 second", Difficulty: model.DifficultyHard,
		AcceptanceCriteria: "go test ./... passes", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{"e5.go"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{
		Project: "DSP", Task: t5.Key, Target: dispatch.Target{Provider: "claude", Model: "claude-opus-5-5", Effort: "medium"},
	}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("pending approval cap: want CONFLICT, got %v", err)
	}

	// Active runs cap blocks before routing/gating.
	e.settings(model.DispatchSettingsPatch{AgentMaxActiveRuns: ptr(2)})
	if _, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{
		Project: "DSP", Task: t5.Key, Target: dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"},
	}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("active cap: want CONFLICT, got %v", err)
	}

	// Spawns/hour cap blocks even after active slots free up.
	e.settings(model.DispatchSettingsPatch{AgentMaxActiveRuns: ptr(5), AgentMaxSpawnsPerHour: ptr(2)})
	if _, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{
		Project: "DSP", Task: t5.Key, Target: dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"},
	}); appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), "next slot at") {
		t.Fatalf("hourly cap: want CONFLICT with next slot, got %v", err)
	}

	// Disabled (0) and paused refuse cleanly.
	e.settings(model.DispatchSettingsPatch{AgentMaxSpawnsPerHour: ptr(0)})
	if _, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{Project: "DSP", Task: t5.Key}); appCode(err) != model.ErrCodeForbidden {
		t.Fatalf("disabled spawning: want FORBIDDEN, got %v", err)
	}
	e.settings(model.DispatchSettingsPatch{AgentMaxSpawnsPerHour: ptr(10), DispatchPaused: ptr(true)})
	if _, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{Project: "DSP", Task: t5.Key}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("paused: want CONFLICT, got %v", err)
	}
}

func TestAgentControlsOwnershipAndNotifications(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{ExploreRate: ptr(0.0)})
	joinCaller(e, "ivory")
	joinCaller(e, "cobalt")

	tk := e.task("Owned leaf", model.DifficultyEasy)
	r, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{
		Project: "DSP", Task: tk.Key, Target: dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Another agent cannot cancel, retry, or redirect ivory's run.
	if _, err := e.o.CancelForAgent(e.ctx, "cobalt", r.ID, "nope"); appCode(err) != model.ErrCodeForbidden {
		t.Fatalf("other cancel: want FORBIDDEN, got %v", err)
	}
	if _, err := e.o.RedirectForAgent(e.ctx, "cobalt", r.ID, dispatch.Target{Band: 3}, "nope", false); appCode(err) != model.ErrCodeForbidden {
		t.Fatalf("other redirect: want FORBIDDEN, got %v", err)
	}

	// Redirect by owner preserves ownership and runs on the new model.
	r2, err := e.o.RedirectForAgent(e.ctx, "ivory", r.ID, dispatch.Target{Provider: "claude", Model: "claude-sonnet-5-5", Effort: "medium"}, "need stronger", false)
	if err != nil {
		t.Fatalf("owner redirect failed: %v", err)
	}
	if r2.RequestedByAgent != "ivory" || r2.Model != "claude-sonnet-5-5" || r2.State != model.RunRunning {
		t.Fatalf("redirected run = %+v", r2)
	}

	// CancelForAgent does NOT self-notify.
	if _, err := e.o.CancelForAgent(e.ctx, "ivory", r2.ID, "changed plan"); err != nil {
		t.Fatalf("owner cancel failed: %v", err)
	}
	if msgs, _ := e.st.TakeUnread(e.ctx, "ivory", 10); len(msgs) != 0 {
		t.Fatalf("CancelForAgent should not self-notify: %+v", msgs)
	}

	// RetryForAgent works after cancel when no for:user dep blocks it.
	r3, err := e.o.RetryForAgent(e.ctx, "ivory", r2.ID, dispatch.Target{}, false)
	if err != nil || r3.RequestedByAgent != "ivory" || r3.Model != "claude-sonnet-5-5" {
		t.Fatalf("RetryForAgent = %+v, %v", r3, err)
	}

	// User Cancel DOES notify the requester.
	if _, err := e.o.Cancel(e.ctx, r3.ID, "stop please"); err != nil {
		t.Fatal(err)
	}
	msgs, _ := e.st.TakeUnread(e.ctx, "ivory", 10)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "cancelled by the user") {
		t.Fatalf("user cancel notification = %+v", msgs)
	}

	// RetryForAgent refuses if a for:user decision blocks the task.
	dec, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Approve?", Kind: model.KindDecision, OwnerRole: model.OwnerUser})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.AddDependency(e.ctx, "DSP", tk.Key, dec.Key, model.OwnerAgent, "ivory"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.RetryForAgent(e.ctx, "ivory", r3.ID, dispatch.Target{}, false); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("retry with user dep: want GUARDRAIL_USER_TASK, got %v", err)
	}
}

func TestAgentFailureNotifiesLiveCallerWithoutGiveUpDecision(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{ExploreRate: ptr(0.0)})
	joinCaller(e, "ivory")
	tk := e.task("Launch fail", model.DifficultyEasy)
	e.link.launchErr["claude-haiku-5-5"] = "boom"

	r, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{
		Project: "DSP", Task: tk.Key, Target: dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"},
	})
	if err != nil {
		t.Fatalf("expected run to fail gracefully rather than error: %v", err)
	}
	if r.State != model.RunFailed || r.GiveUpTaskKey != "" {
		t.Fatalf("live caller should suppress GiveUpTaskKey: %+v", r)
	}
	msgs, _ := e.st.TakeUnread(e.ctx, "ivory", 10)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "failed (launch_failed)") || !msgs[0].Wakes() {
		t.Fatalf("failure notification = %+v", msgs)
	}

	// If the caller leaves before failure, giveUp falls back to creating GiveUpTaskKey.
	if err := e.st.LeaveTeam(e.ctx, "ivory"); err != nil {
		t.Fatal(err)
	}
	joinCaller(e, "amber")
	e.link.launchErr = map[string]string{}
	tk3 := e.task("Departed caller", model.DifficultyEasy)
	r3, err := e.o.DispatchForAgent(e.ctx, "amber", dispatch.Request{
		Project: "DSP", Task: tk3.Key, Target: dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate caller vanishing right before failure.
	if _, derr := e.st.DB().Exec(`UPDATE agents SET left_at = ? WHERE LOWER(name) = 'amber'`, e.now.Format(time.RFC3339Nano)); derr != nil {
		t.Fatal(derr)
	}
	// TriggerMerge fails straight into giveUp without launching a consult.
	e.link.verify = []string{"pass"}
	e.link.merge = []string{"in_progress"}
	r3, err = e.o.WorkerFinished(e.ctx, r3.ID, model.WorkerReport{Outcome: model.OutcomeDone, Summary: "done"})
	if err != nil {
		t.Fatal(err)
	}
	if r3.State != model.RunFailed || r3.GiveUpTaskKey == "" {
		t.Fatalf("departed caller should create GiveUpTaskKey: %+v", r3)
	}
}

func TestReadOnlyVerificationLifecycle(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{ExploreRate: ptr(0.0)})
	joinCaller(e, "ivory")

	// Ivory already holds a task touching a.go: read_only verification MUST skip FILE_OVERLAP.
	held := e.task("Editing a.go", model.DifficultyEasy)
	if _, err := e.st.StartTask(store.WithAgent(e.ctx, "ivory"), "DSP", held.Key, false, model.OwnerAgent, "ivory"); err != nil {
		t.Fatal(err)
	}
	verifyTask, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{
		ProjectKey: "DSP", Title: "Verify a.go", Difficulty: model.DifficultyEasy,
		AcceptanceCriteria: "Review a.go without modifying files", FileRefs: []string{"a.go"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pv, err := e.o.PreviewForAgent(e.ctx, "ivory", "DSP", verifyTask.Key, dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"}, true)
	if err != nil || pv.Deferred || !pv.ReadOnly {
		t.Fatalf("read_only preview should skip overlap: %+v, %v", pv, err)
	}
	r, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{
		Project: "DSP", Task: verifyTask.Key, ReadOnly: true,
		Target: dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"},
	})
	if err != nil || !r.Meta.ReadOnly {
		t.Fatalf("read_only dispatch = %+v, %v", r, err)
	}
	// Launch prompt instructs read-only.
	if len(e.link.launched) == 0 || !strings.Contains(e.link.launched[0].Prompt, "Do not edit, create, delete, commit, or merge") {
		t.Fatalf("missing read-only instructions in prompt: %+v", e.link.launched)
	}

	// Dirty worktree triggers retry (never commits or merges).
	e.link.statusClean = false
	rDirty, err := e.o.WorkerFinished(e.ctx, r.ID, model.WorkerReport{Outcome: model.OutcomeDone, Summary: "oops edited"})
	if err != nil || rDirty.State != model.RunRunning || rDirty.VerifyAttempts != 1 {
		t.Fatalf("dirty read-only should retry: %+v, %v", rDirty, err)
	}
	for _, k := range e.link.kinds() {
		if k == model.LinkCmdGitCommit || k == model.LinkCmdGitMerge {
			t.Fatalf("read-only run must never commit or merge, saw %s", k)
		}
	}

	// Clean worktree tears down and succeeds without merging or triggering review.
	e.link.statusClean = true
	rDone, err := e.o.WorkerFinished(e.ctx, r.ID, model.WorkerReport{Outcome: model.OutcomeDone, Summary: "All checks look good."})
	if err != nil || rDone.State != model.RunSucceeded {
		t.Fatalf("clean read-only should succeed: %+v, %v", rDone, err)
	}
	if len(e.link.tornDown) != 1 {
		t.Fatalf("expected worktree teardown, got %v", e.link.tornDown)
	}
	d, err := e.st.GetTask(e.ctx, "DSP", verifyTask.Key)
	if err != nil || d.Status != model.StatusDone || !strings.Contains(d.Resolution, "All checks look good.") || !strings.Contains(d.Resolution, "read-only verification completed") {
		t.Fatalf("task resolution = %+v, %v", d.Task, err)
	}
	msgs, _ := e.st.TakeUnread(e.ctx, "ivory", 10)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "All checks look good.") {
		t.Fatalf("completion notification = %+v", msgs)
	}

	// Unmerged commit detected by teardown refuses with TriggerScope and never merges.
	tk2, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{
		ProjectKey: "DSP", Title: "Secret commit verify", Difficulty: model.DifficultyEasy, FileRefs: []string{"b.go"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := e.o.DispatchForAgent(e.ctx, "ivory", dispatch.Request{
		Project: "DSP", Task: tk2.Key, ReadOnly: true,
		Target: dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.link.teardownErrCode = "UNMERGED_BRANCH"
	e.link.teardownErr = "branch is not fully merged"
	r2Done, err := e.o.WorkerFinished(e.ctx, r2.ID, model.WorkerReport{Outcome: model.OutcomeDone, Summary: "committed anyway"})
	if err != nil || r2Done.State != model.RunFailed || r2Done.ErrorCode != strings.ToUpper(dispatch.TriggerScope) {
		t.Fatalf("unmerged read-only should fail with SCOPE_REJECTED: %+v, %v", r2Done, err)
	}
}
