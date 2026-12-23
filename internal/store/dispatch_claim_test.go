package store

import (
	"context"
	"testing"
	"time"

	"ptm/internal/model"
)

func claimRun(task, agentName string) model.NewDispatchRun {
	return model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task, Provider: "claude", Model: "claude-haiku-5-5",
		Band: ptr(2), Effort: "low", AgentName: agentName, Machine: "pi"}
}

func onlyAttempt(t *testing.T, s *Store, project, task string) model.TaskAttempt {
	t.Helper()
	atts, err := s.ListTaskAttempts(context.Background(), project, task)
	if err != nil || len(atts) != 1 {
		t.Fatalf("attempts of %s: %+v, %v", task, atts, err)
	}
	return atts[0]
}

func count(t *testing.T, s *Store, q string, args ...any) (n int) {
	t.Helper()
	if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// PTM-864: the run, its agent, the claim and the attempt are linked by id.
func TestStartDispatchRunLinksAgentClaimAndAttempt(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	run, err := s.StartDispatchRun(ctx, claimRun(task.Key, "d-dsp-1-1"))
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM dispatch_runs r JOIN agents a ON a.id = r.agent_id JOIN task_claims c ON c.agent_id = a.id
		WHERE r.id = ? AND a.name = 'd-dsp-1-1' AND c.task_id = r.task_id AND a.left_at IS NULL`, run.ID); n != 1 {
		t.Fatal("run, agent and claim are not linked")
	}
	a := onlyAttempt(t, s, "DSP", task.Key)
	if a.DispatchRunID == nil || *a.DispatchRunID != run.ID || a.Band == nil || *a.Band != 2 || a.Effort != "low" {
		t.Fatalf("attempt: %+v", a)
	}
	// Claiming again, as after a restart, changes nothing.
	if _, err := s.ClaimDispatchRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if b := onlyAttempt(t, s, "DSP", task.Key); b.ID != a.ID {
		t.Fatalf("second claim opened another attempt: %+v", b)
	}
}

// An agent that merely has the name of a waiting run's agent does not work for that run.
func TestAttemptIsNotLinkedToARunByName(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	in := claimRun(task.Key, "heron")
	in.State = model.RunAwaitingApproval
	if _, err := s.CreateDispatchRun(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "DSP", Name: "heron"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTask(WithAgent(ctx, "heron"), "DSP", task.Key, false, model.OwnerAgent, "heron"); err != nil {
		t.Fatal(err)
	}
	if a := onlyAttempt(t, s, "DSP", task.Key); a.DispatchRunID != nil || a.Band != nil {
		t.Fatalf("hand-run attempt linked to a run: %+v", a)
	}
}

func TestStartDispatchRunLeavesNothingBehindWhenItFails(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	clean := func(why string) {
		t.Helper()
		if n := count(t, s, `SELECT (SELECT COUNT(*) FROM dispatch_runs) + (SELECT COUNT(*) FROM agents WHERE name LIKE 'd-%')
			+ (SELECT COUNT(*) FROM task_attempts WHERE agent_name LIKE 'd-%')`); n != 0 {
			t.Fatalf("%s: %d rows left", why, n)
		}
	}
	bad := claimRun(task.Key, "d-dsp-1-1")
	bad.Effort = "enormous"
	if _, err := s.StartDispatchRun(ctx, bad); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("bad run: %v", err)
	}
	clean("run refused")
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "DSP", Name: "heron"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTask(WithAgent(ctx, "heron"), "DSP", task.Key, false, model.OwnerAgent, "heron"); err != nil {
		t.Fatal(err)
	}
	if run, err := s.StartDispatchRun(ctx, claimRun(task.Key, "d-dsp-1-1")); err == nil || run.ID != 0 {
		t.Fatalf("claimed a held task: %+v", run)
	}
	clean("task held")
}

func TestClaimDispatchRunOfAConsultOnlyJoins(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	in := claimRun(task.Key, "d-dsp-1-1")
	in.Role = model.RoleConsult
	run, err := s.StartDispatchRun(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM task_claims`); n != 0 {
		t.Fatal("a consult claimed the task")
	}
	// What it spends belongs to its run, though it holds no task.
	if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "d-dsp-1-1", Quiet: true,
		Usage: []model.UsageDelta{{Model: "claude-haiku-5-5", OutputTokens: 7}}}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT COALESCE(SUM(output_tokens), 0) FROM model_usage WHERE dispatch_run_id = ?`, run.ID); n != 7 {
		t.Fatalf("consult usage on its run: %d", n)
	}
}

func TestReleaseRunAgentIsAtomic(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	if _, err := s.StartDispatchRun(ctx, claimRun(task.Key, "d-dsp-1-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER no_leave BEFORE UPDATE OF left_at ON agents BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseRunAgent(ctx, "DSP", task.Key, "d-dsp-1-1", "stop"); err == nil {
		t.Fatal("the agent could not leave, yet the release succeeded")
	}
	if d, err := s.GetTask(ctx, "DSP", task.Key); err != nil || d.Status != model.StatusInProgress || d.ClaimedBy != "d-dsp-1-1" {
		t.Fatalf("half released: %s %q %v", d.Status, d.ClaimedBy, err)
	}
	if _, err := s.db.Exec(`DROP TRIGGER no_leave`); err != nil {
		t.Fatal(err)
	}
	for range 2 { // an agent that left already is fine
		if err := s.ReleaseRunAgent(ctx, "DSP", task.Key, "d-dsp-1-1", "stop"); err != nil {
			t.Fatal(err)
		}
	}
	if d, err := s.GetTask(ctx, "DSP", task.Key); err != nil || d.Status != model.StatusTodo || d.ClaimedBy != "" {
		t.Fatalf("not released: %s %q %v", d.Status, d.ClaimedBy, err)
	}
}

func TestRunUsageIsLinkedToItsRun(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	run, err := s.StartDispatchRun(ctx, claimRun(task.Key, "d-dsp-1-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "d-dsp-1-1", Quiet: true,
		Usage: []model.UsageDelta{{Model: "claude-haiku-5-5", Effort: "low", OutputTokens: 100}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordDispatchRunUsage(ctx, run.ID, model.UsageDelta{OutputTokens: 11, Requests: 1}); err != nil {
		t.Fatal(err)
	}
	a := onlyAttempt(t, s, "DSP", task.Key)
	if n := count(t, s, `SELECT SUM(output_tokens) FROM model_usage WHERE dispatch_run_id = ? AND attempt_id = ? AND reported = 0`, run.ID, a.ID); n != 111 || a.OutputTokens != 111 {
		t.Fatalf("ledger %d, attempt %d, want 111", n, a.OutputTokens)
	}
}

// Tokens an agent states through telemetry are in the ledger, so the day's spend counts them.
// Stating a new total replaces the last one, and what was measured is never counted twice nor lowered.
func TestReportedTelemetryIsInTheUsageLedger(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	task := add(t, s, ctx, CreateTaskInput{Title: "Stated"})
	hctx := WithAgent(ctx, "heron")
	if _, err := s.StartTask(hctx, "RV", task.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	state := func(out int64) {
		t.Helper()
		if _, err := s.RecordTaskTelemetry(hctx, "RV", task.Key, model.TelemetryInput{Provider: "claude", Model: "claude-haiku-5-5", OutputTokens: &out}); err != nil {
			t.Fatal(err)
		}
	}
	measure := func(out int64) {
		t.Helper()
		if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "heron", Quiet: true, Usage: []model.UsageDelta{{Model: "claude-haiku-5-5", OutputTokens: out}}}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(step string, out int64) {
		t.Helper()
		if n := count(t, s, `SELECT COALESCE(SUM(output_tokens), 0) FROM model_usage`); int64(n) != out {
			t.Fatalf("%s: ledger has %d, want %d", step, n, out)
		}
		a := onlyAttempt(t, s, "RV", task.Key)
		if a.OutputTokens != out {
			t.Fatalf("%s: attempt has %d, want %d", step, a.OutputTokens, out)
		}
		usd := float64(out) * 0.5 / 1e6
		wantCost(t, step, a.CostUSD, a.CostBasis, model.CostEstimate, usd)
		spend, err := s.SpendOn(ctx, time.Now().UTC().Format("2006-01-02"))
		if err != nil {
			t.Fatal(err)
		}
		wantCost(t, step+" spend", &spend.USD, model.CostEstimate, model.CostEstimate, usd)
	}
	state(3_000_000)
	want("stated", 3_000_000)
	state(2_000_000)
	want("corrected", 2_000_000)
	measure(500_000)
	want("then measured", 2_500_000)
	state(4_000_000)
	want("total stated again", 4_000_000)
	state(100_000)
	want("less than was measured", 500_000)
}

// Token counts in a hook payload count only while the agent's own records gave none.
func TestHookPayloadTokensGiveWayToMeasuredUsage(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "heron", Provider: "claude", Model: "claude-haiku-5-5"}); err != nil {
		t.Fatal(err)
	}
	report := func(ev model.TeamEvent) {
		t.Helper()
		ev.Agent, ev.Quiet = "heron", true
		if _, err := s.ReportAgent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	payload := model.TeamEvent{Telemetry: &model.TelemetryDelta{OutputTokens: 100, DurationMs: 5}}
	for _, tc := range []struct {
		title    string
		measured bool
		want     int64
	}{{"payload only", false, 200}, {"measured", true, 40}} {
		task := add(t, s, ctx, CreateTaskInput{Title: tc.title})
		if _, err := s.StartTask(WithAgent(ctx, "heron"), "RV", task.Key, false, agent, "heron"); err != nil {
			t.Fatal(err)
		}
		if tc.measured {
			report(model.TeamEvent{Usage: []model.UsageDelta{{Model: "claude-haiku-5-5", OutputTokens: 40}}})
		}
		report(payload)
		report(payload)
		a := onlyAttempt(t, s, "RV", task.Key)
		n := count(t, s, `SELECT COALESCE(SUM(output_tokens), 0) FROM model_usage WHERE attempt_id = ?`, a.ID)
		if a.OutputTokens != tc.want || int64(n) != tc.want || a.DurationMs < 10 {
			t.Fatalf("%s: attempt %d (%d ms), ledger %d, want %d", tc.title, a.OutputTokens, a.DurationMs, n, tc.want)
		}
		if _, err := s.CompleteTask(WithAgent(ctx, "heron"), "RV", task.Key, "done", false, false, false, agent, "heron"); err != nil {
			t.Fatal(err)
		}
	}
}
