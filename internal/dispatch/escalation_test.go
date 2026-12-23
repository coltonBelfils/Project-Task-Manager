package dispatch_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

// exhaust fails verification until the run escalates and returns what escalation started.
func (e *env) exhaust(r model.DispatchRun) model.DispatchRun {
	e.t.Helper()
	e.link.verify = append(e.link.verify, "fail", "fail", "fail")
	for i := 0; i < 3; i++ {
		r = e.finished(r, model.WorkerReport{Summary: "attempt"})
	}
	return e.latest(r.TaskKey)
}

func (e *env) latest(key string) model.DispatchRun {
	e.t.Helper()
	rs := e.runs(key)
	return rs[len(rs)-1]
}

func advice(a dispatch.Advice) string {
	raw, _ := json.Marshal(a)
	return "I looked at the failure.\n```json\n" + string(raw) + "\n```"
}

func (e *env) asks() []model.Task {
	e.t.Helper()
	var out []model.Task
	for _, t := range e.userTasks() {
		if strings.HasPrefix(t.Title, "Dispatch of ") {
			out = append(out, t)
		}
	}
	return out
}

func TestEscalationConsultPlanRetryThenJump(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Hard bit", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	if first.Band != 4 || first.Model != "claude-sonnet-5-5" {
		t.Fatalf("first run: %+v", first)
	}
	// Verify retries run out: triage sees a capability gap and consults another company at band 6.
	consult := e.exhaust(first)
	if consult.Role != model.RoleConsult || consult.Move != model.MoveConsult || consult.Band != 6 ||
		dispatch.ModelCompany(consult.Model) == dispatch.CompanyAnthropic || *consult.ParentRunID != first.ID || consult.State != model.RunRunning {
		t.Fatalf("consult: %+v", consult)
	}
	if f, _ := e.st.GetDispatchRun(e.ctx, first.ID); f.State != model.RunEscalating || !strings.Contains(f.Summary, "--- FAIL: TestThing") {
		t.Fatalf("failed run while consulting: %+v", f)
	}
	prompt := e.link.launched[len(e.link.launched)-1].Prompt
	if !strings.Contains(prompt, "read-only consult") || !strings.Contains(prompt, "--- FAIL: TestThing") || e.link.launched[len(e.link.launched)-1].Agent != consult.AgentName {
		t.Fatalf("consult prompt: %s", prompt)
	}
	if got := e.taskState(tk.Key); got.ClaimedBy != first.AgentName {
		t.Fatalf("the task stays with the failed worker while the consult runs: %+v", got.ClaimedBy)
	}
	// The consult's plan goes to a retry on the original band and model.
	retry := e.finished(consult, model.WorkerReport{Summary: advice(dispatch.Advice{Diagnosis: "wrong API", Plan: "1. use the new API", Band: 6})})
	if retry.Move != model.MovePlanRetry || retry.Band != 4 || retry.Model != first.Model || retry.Effort != first.Effort ||
		*retry.ParentRunID != first.ID || !e.continues(retry, first) {
		t.Fatalf("plan retry: %+v", retry)
	}
	prompt = e.link.launched[len(e.link.launched)-1].Prompt
	if !strings.Contains(prompt, "use the new API") || !strings.Contains(prompt, "wrong API") || !strings.HasPrefix(prompt, packetHead(tk.Key)) {
		t.Fatalf("plan retry prompt: %s", prompt)
	}
	if got := e.taskState(tk.Key); got.ClaimedBy != retry.AgentName {
		t.Fatalf("plan retry claims the task: %q", got.ClaimedBy)
	}
	if f, _ := e.st.GetDispatchRun(e.ctx, first.ID); f.State != model.RunFailed {
		t.Fatalf("failed run after the plan retry started: %+v", f)
	}
	// It fails too: one jump to the recommended band.
	jump := e.exhaust(retry)
	if jump.Move != model.MoveJump || jump.Band != 6 || *jump.ParentRunID != retry.ID || jump.State != model.RunRunning {
		t.Fatalf("jump: %+v", jump)
	}
	// The jump fails as well: max_escalations (1) is spent, so the user decides.
	last := e.exhaust(jump)
	if last.ID != jump.ID || last.State != model.RunFailed {
		t.Fatalf("after the last move: %+v", last)
	}
	asks := e.asks()
	if len(asks) != 1 || !strings.Contains(asks[0].Description, "escalation moves used: 1 of 1") || !strings.Contains(asks[0].Description, "consult") {
		t.Fatalf("asks: %+v", asks)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusTodo || got.ClaimedBy != "" {
		t.Fatalf("task after giving up: %s %q", got.Status, got.ClaimedBy)
	}
	if n := len(e.runs(tk.Key)); n != 4 {
		t.Fatalf("runs: %d, want 4 (first, consult, plan retry, jump)", n)
	}
}

func TestFlakyFailureRetriesSameBandOnceThenConsults(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Network", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	flaky := model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "go mod download: dial tcp: connection refused"}
	retry := e.finished(first, flaky)
	if retry.Move != model.MoveTriageRetry || retry.Model != first.Model || retry.Band != first.Band || retry.ID == first.ID {
		t.Fatalf("triage retry: %+v", retry)
	}
	consult := e.finished(retry, flaky)
	if consult.Role != model.RoleConsult {
		t.Fatalf("a second flaky failure must not loop: %+v", consult)
	}
}

func TestUnclearOrTooLargeGoesToTheUser(t *testing.T) {
	for reason, want := range map[string]string{
		"The spec is ambiguous about which file format to use": "unclear",
		"This is too large for one task; it should be split":   "too large",
	} {
		e := newEnv(t)
		tk := e.task("Vague", model.DifficultyMedium)
		r := e.finished(e.dispatch(tk.Key), model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: reason})
		if r.State != model.RunFailed || len(e.runs(tk.Key)) != 1 {
			t.Fatalf("%s: %+v", want, r)
		}
		if a := e.asks(); len(a) != 1 || !strings.Contains(a[0].Description, want) {
			t.Fatalf("%s: asks %+v", want, a)
		}
	}
}

// An API worker's own words are the evidence of its escalation; the reason is always the same.
func TestAPIWorkerEscalationIsTriagedByItsReport(t *testing.T) {
	for reason, c := range map[string]struct{ evidence, want string }{
		"the model stopped: " + model.WorkerEscalatedError:                {"The spec is ambiguous about the format.", dispatch.TriageUnclear},
		"the model stopped: exit status 1: " + model.WorkerEscalatedError: {"This should be split.", dispatch.TriageTooLarge},
		"the tests fail":                   {"error: ambiguous selector x.y", dispatch.TriageCapability},
		"the model stopped: exit status 2": {"file too large", dispatch.TriageCapability},
	} {
		if got := dispatch.Triage(dispatch.Failure{Trigger: dispatch.TriggerWorker, Reason: reason, Evidence: c.evidence}); got != c.want {
			t.Errorf("%s / %s: %s, want %s", reason, c.evidence, got, c.want)
		}
	}
}

func TestModelSpecificRetryGoesToAnotherCompanyNotClaudeThroughAntigravity(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Loopy", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	consult := e.exhaust(first)
	retry := e.finished(consult, model.WorkerReport{Summary: advice(dispatch.Advice{Plan: "do it differently", Band: 4, ModelSpecific: true})})
	if retry.Move != model.MovePlanRetry || retry.Band != 4 || dispatch.ModelCompany(retry.Model) != dispatch.CompanyGoogle {
		t.Fatalf("model-specific plan retry should leave Anthropic (incl. Claude via Antigravity): %+v", retry)
	}
}

func TestLateralMoveLandsOnAnotherCompany(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Stuck", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	consult := e.exhaust(first)
	retry := e.finished(consult, model.WorkerReport{Summary: advice(dispatch.Advice{Plan: "p", Band: 4, Lateral: true})})
	if retry.Move != model.MovePlanRetry || retry.Model != first.Model {
		t.Fatalf("plan retry: %+v", retry)
	}
	lateral := e.exhaust(retry)
	if lateral.Move != model.MoveLateral || dispatch.ModelCompany(lateral.Model) != dispatch.CompanyGoogle ||
		lateral.Band < 3 || lateral.Band > 5 || !e.continues(lateral, retry) {
		t.Fatalf("lateral move: %+v", lateral)
	}
}

func TestLateralFallsBackToSameCompanyWhenNoOtherIsAvailable(t *testing.T) {
	e := newEnv(t)
	// This machine runs only Claude Code: no other company's model can be launched.
	if _, err := e.st.UpsertMachineCapabilities(e.ctx, model.MachineCapabilities{Machine: "mac", MaxConcurrency: 4, DispatchEnabled: true,
		Adapters: json.RawMessage(`[{"adapter":"t3","available":true,"supports_launch":true,"cancel_mode":"soft_hook_stop","providers":[{"provider":"claude"}]}]`),
		Repos:    json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"}]`)}); err != nil {
		t.Fatal(err)
	}
	tk := e.task("Hard", model.DifficultyHard) // band 5: sonnet high, opus low
	first := e.dispatch(tk.Key)
	consult := e.exhaust(first)
	if consult.Role != model.RoleConsult || dispatch.ModelCompany(consult.Model) != dispatch.CompanyAnthropic {
		t.Fatalf("consult falls back to the same company: %+v", consult)
	}
	retry := e.finished(consult, model.WorkerReport{Summary: advice(dispatch.Advice{Plan: "p", Band: 5, Lateral: true})})
	lateral := e.exhaust(retry)
	if lateral.Move != model.MoveLateral || lateral.Band != 5 || lateral.Provider != "claude" ||
		(lateral.Model == first.Model && lateral.Effort == first.Effort) {
		t.Fatalf("fallback lateral: %+v (first %s %s)", lateral, first.Model, first.Effort)
	}
}

func TestJumpAboveTheApprovalLineWaitsForTheUser(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(4)}) // band 7 (opus/neon high) is E4-E5; bands 4-6 used here stay below
	tk := e.task("Big", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	consult := e.exhaust(first)
	retry := e.finished(consult, model.WorkerReport{Summary: advice(dispatch.Advice{Plan: "p", Band: 7})})
	jump := e.exhaust(retry)
	if jump.Move != model.MoveJump || jump.Band != 7 || jump.State != model.RunAwaitingApproval || jump.RiskLevel != model.RiskR3 || jump.ApprovalTaskKey == "" {
		t.Fatalf("jump to band 7: %+v", jump)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusTodo {
		t.Fatalf("while waiting for approval the task is free: %s", got.Status)
	}
	if _, err := e.st.CompleteTask(e.ctx, "DSP", jump.ApprovalTaskKey, "ok", true, false, false, model.OwnerUser, "user"); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	jump, _ = e.st.GetDispatchRun(e.ctx, jump.ID)
	if jump.State != model.RunRunning || e.taskState(tk.Key).ClaimedBy != jump.AgentName || jump.ParentBranch != first.ParentBranch ||
		jump.TaskBranch != fmt.Sprintf("%s-r%d", strings.ToLower(tk.Key), jump.ID) || jump.WorktreePath != "/t3wt/"+jump.TaskBranch {
		t.Fatalf("approved jump: %+v", jump)
	}
	if !strings.Contains(e.link.launched[len(e.link.launched)-1].Prompt, "Earlier attempts failed") {
		t.Fatal("the approved jump lacks its brief")
	}
}

func TestParseAdvice(t *testing.T) {
	a, ok := dispatch.ParseAdvice("text {not json} more\n{\"diagnosis\":\"d\",\"plan\":\"p {x}\",\"band\":7,\"lateral\":true}\nthanks")
	if !ok || a.Band != 7 || !a.Lateral || a.Plan != "p {x}" {
		t.Fatalf("advice: %+v %v", a, ok)
	}
	if _, ok := dispatch.ParseAdvice("no json here {\"x\":1}"); ok {
		t.Fatal("unrelated JSON parsed as advice")
	}
	// What only looks like advice does not hide the advice before it.
	if a, ok := dispatch.ParseAdvice("{\"plan\":\"good\",\"band\":5} {\"plan\":[1],\"band\":\"x\"}"); !ok || a.Plan != "good" || a.Band != 5 {
		t.Fatalf("advice before a malformed one: %+v %v", a, ok)
	}
}

func TestFailedConsultMovesWithoutAdvice(t *testing.T) {
	e := newEnv(t)
	tk := e.task("No advice", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	consult := e.exhaust(first)
	jump := e.finished(consult, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "cannot tell"})
	if jump.Move != model.MoveJump || jump.Band != 5 || *jump.ParentRunID != first.ID {
		t.Fatalf("after a failed consult: %+v", jump)
	}
	if c, _ := e.st.GetDispatchRun(e.ctx, consult.ID); c.State != model.RunFailed {
		t.Fatalf("consult: %+v", c)
	}
}

// PTM-408: a consult joins its own agent (without claiming the task) so its launched session
// binds to it and its hooks (idle, rate limit) reach the run; the agent leaves when it ends.
func TestConsultSessionBindsToItsAgentAndLeaves(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Bind the consult", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	consult := e.exhaust(first)
	if consult.Role != model.RoleConsult || consult.AgentName == "" || consult.AgentName == first.AgentName {
		t.Fatalf("consult: %+v", consult)
	}
	if _, err := e.st.BindAgentSession(e.ctx, model.BindSessionRequest{Agent: consult.AgentName, SessionKey: "t3:" + consult.ThreadID,
		Provider: consult.Provider, Machine: consult.Machine, Thread: consult.ThreadID}); err != nil {
		t.Fatalf("bind the consult's session: %v", err)
	}
	// The idle and rate-limit hooks find the run through the agent (remote.agentEvent).
	if d, err := e.st.AgentDispatch(e.ctx, consult.AgentName); err != nil || d == nil || d.RunID != consult.ID {
		t.Fatalf("agent dispatch for the consult: %+v %v", d, err)
	}
	if got := e.taskState(tk.Key); got.ClaimedBy != first.AgentName {
		t.Fatalf("the consult must not claim the task: %q", got.ClaimedBy)
	}
	retry := e.finished(consult, model.WorkerReport{Summary: advice(dispatch.Advice{Plan: "p", Band: 6})})
	if retry.Move != model.MovePlanRetry {
		t.Fatalf("after the consult: %+v", retry)
	}
	if _, err := e.st.GetAgent(e.ctx, consult.AgentName); err == nil {
		t.Fatalf("the consult's agent %s is still on the team", consult.AgentName)
	}
}

func TestFailedConsultAgentLeaves(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Consult gives up", model.DifficultyMedium)
	consult := e.exhaust(e.dispatch(tk.Key))
	e.finished(consult, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "cannot tell"})
	if _, err := e.st.GetAgent(e.ctx, consult.AgentName); err == nil {
		t.Fatalf("the failed consult's agent %s is still on the team", consult.AgentName)
	}
}

func TestRateLimitedConsultAgentLeaves(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Consult hits a quota", model.DifficultyMedium)
	consult := e.exhaust(e.dispatch(tk.Key))
	if _, err := e.o.RateLimited(e.ctx, consult.ID, "429 rate limit", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.GetAgent(e.ctx, consult.AgentName); err == nil {
		t.Fatalf("the rate-limited consult's agent %s is still on the team", consult.AgentName)
	}
}

// Cancelling a consult moves its parent on without the advice instead of leaving it escalating.
func TestCancelledConsultMovesTheParentOn(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Cancel the consult", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	consult := e.exhaust(first)
	got, err := e.o.Cancel(e.ctx, consult.ID, "too slow")
	if err != nil || got.State != model.RunCancelled {
		t.Fatalf("cancel: %+v %v", got, err)
	}
	if f, _ := e.st.GetDispatchRun(e.ctx, first.ID); f.State == model.RunEscalating {
		t.Fatalf("parent still escalating: %+v", f)
	}
	jump := e.latest(tk.Key)
	if jump.Move != model.MoveJump || jump.ParentRunID == nil || *jump.ParentRunID != first.ID || jump.State != model.RunRunning {
		t.Fatalf("after cancelling the consult: %+v", jump)
	}
	if got := e.taskState(tk.Key); got.ClaimedBy != jump.AgentName {
		t.Fatalf("task holder: %q, want %q", got.ClaimedBy, jump.AgentName)
	}
	if _, err := e.st.GetAgent(e.ctx, consult.AgentName); err == nil {
		t.Fatalf("the cancelled consult's agent %s is still on the team", consult.AgentName)
	}
}
