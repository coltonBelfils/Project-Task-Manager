package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestTelemetryLifecycleAndSummary(t *testing.T) {
	s, ctx := setupProject(t)
	ag, err := s.JoinTeam(ctx, model.JoinRequest{
		Project:  "RV",
		Name:     "heron",
		Provider: "Claude",
		Model:    "claude-sonnet-4-6",
	})
	if err != nil {
		t.Fatal(err)
	}
	if ag.Model != "claude-sonnet-4-6" {
		t.Fatalf("expected agent model on JoinTeam, got %q", ag.Model)
	}

	tk := add(t, s, ctx, CreateTaskInput{
		Title:      "Implement telemetry",
		Difficulty: model.DifficultyMedium,
	})
	agentCtx := WithAgent(ctx, "heron")

	// Start creates attempt 1; duplicate idempotent Start by same agent reuses it.
	if _, err := s.StartTask(agentCtx, "RV", tk.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTask(agentCtx, "RV", tk.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	attempts, err := s.ListTaskAttempts(ctx, "RV", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 1 || attempts[0].AttemptNum != 1 || attempts[0].Outcome != model.AttemptInProgress ||
		attempts[0].Provider != "claude" || attempts[0].Model != "claude-sonnet-4-6" || attempts[0].TaskDifficulty != model.DifficultyMedium {
		t.Fatalf("unexpected attempt 1 after start: %+v", attempts)
	}

	// Release closes attempt 1 as released.
	if _, err := s.ReleaseTask(agentCtx, "RV", tk.Key, "need redesign", agent, "heron"); err != nil {
		t.Fatal(err)
	}

	// Retry creates attempt 2 and CompleteTask closes it as done.
	if _, err := s.StartTask(agentCtx, "RV", tk.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(agentCtx, "RV", tk.Key, "Implemented and tested", false, false, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}

	attempts, err = s.ListTaskAttempts(ctx, "RV", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 {
		t.Fatalf("expected 2 attempts, got %d: %+v", len(attempts), attempts)
	}
	if attempts[0].Outcome != model.AttemptReleased || attempts[0].EndedAt == "" {
		t.Fatalf("attempt 1 = %+v, want released", attempts[0])
	}
	if attempts[1].AttemptNum != 2 || attempts[1].Outcome != model.AttemptDone || attempts[1].EndedAt == "" || attempts[1].DurationMs < 0 {
		t.Fatalf("attempt 2 = %+v, want done with ended_at", attempts[1])
	}

	sum, err := s.GetTaskTelemetrySummary(ctx, "RV", tk.Key)
	if err != nil || sum == nil {
		t.Fatalf("GetTaskTelemetrySummary err=%v sum=%+v", err, sum)
	}
	if sum.AttemptCount != 2 || sum.RetryCount != 1 || sum.ReleaseCount != 1 || sum.EscalationCount != 0 ||
		sum.LatestProvider != "claude" || sum.LatestModel != "claude-sonnet-4-6" || sum.LatestOutcome != model.AttemptDone {
		t.Fatalf("unexpected telemetry summary: %+v", sum)
	}

	detail, err := s.GetTask(ctx, "RV", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Telemetry == nil || detail.Telemetry.AttemptCount != 2 || detail.Telemetry.LatestOutcome != model.AttemptDone {
		t.Fatalf("GetTask missing telemetry summary: %+v", detail.Telemetry)
	}

	dossier, err := s.GetContext(ctx, "RV", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	if dossier.Telemetry == nil || dossier.Telemetry.AttemptCount != 2 || dossier.Telemetry.LatestOutcome != model.AttemptDone {
		t.Fatalf("GetContext missing telemetry summary: %+v", dossier.Telemetry)
	}
}

func TestTelemetryTakeOverBlockCancelReleaseClaimAndUserTasks(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "alpha", Provider: "claude", Model: "sonnet"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "beta", Provider: "codex", Model: "gpt-5"}); err != nil {
		t.Fatal(err)
	}

	// TakeOver closes previous attempt as taken_over and opens a new attempt.
	tk1 := add(t, s, ctx, CreateTaskInput{Title: "Takeover task"})
	if _, err := s.StartTask(WithAgent(ctx, "alpha"), "RV", tk1.Key, false, agent, "alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTask(WithTakeOver(WithAgent(ctx, "beta")), "RV", tk1.Key, false, agent, "beta"); err != nil {
		t.Fatal(err)
	}
	att1, err := s.ListTaskAttempts(ctx, "RV", tk1.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(att1) != 2 || att1[0].Outcome != model.AttemptTakenOver || att1[0].AgentName != "alpha" ||
		att1[1].Outcome != model.AttemptInProgress || att1[1].AgentName != "beta" || att1[1].Provider != "codex" {
		t.Fatalf("unexpected takeover attempts: %+v", att1)
	}

	// Block closes attempt as blocked; Unblock restores in_progress and opens a new attempt.
	if _, err := s.BlockTaskWithOptions(WithAgent(ctx, "beta"), "RV", tk1.Key, BlockOptions{Reason: "waiting on API"}, agent, "beta"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UnblockTask(WithAgent(ctx, "beta"), "RV", tk1.Key, agent, "beta"); err != nil {
		t.Fatal(err)
	}
	att1, err = s.ListTaskAttempts(ctx, "RV", tk1.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(att1) != 3 || att1[1].Outcome != model.AttemptBlocked || att1[2].Outcome != model.AttemptInProgress {
		t.Fatalf("unexpected block/unblock attempts: %+v", att1)
	}

	// Cancel closes open attempt as cancelled.
	if _, _, err := s.CancelTask(WithAgent(ctx, "beta"), "RV", tk1.Key, "no longer needed", false, agent, "beta"); err != nil {
		t.Fatal(err)
	}
	att1, err = s.ListTaskAttempts(ctx, "RV", tk1.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(att1) != 3 || att1[2].Outcome != model.AttemptCancelled || att1[2].EndedAt == "" {
		t.Fatalf("expected attempt 3 cancelled, got %+v", att1)
	}

	// ReleaseClaim closes open attempt as released, and falls back for pre-v15 claims lacking attempts.
	tk2 := add(t, s, ctx, CreateTaskInput{Title: "Release claim task"})
	if _, err := s.StartTask(WithAgent(ctx, "alpha"), "RV", tk2.Key, false, agent, "alpha"); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseClaim(ctx, "RV", tk2.Key); err != nil {
		t.Fatal(err)
	}
	att2, err := s.ListTaskAttempts(ctx, "RV", tk2.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(att2) != 1 || att2[0].Outcome != model.AttemptReleased {
		t.Fatalf("expected released attempt after ReleaseClaim, got %+v", att2)
	}

	// Simulated pre-v15 claimed task (status=in_progress + task_claims row, no task_attempts row).
	tk3 := add(t, s, ctx, CreateTaskInput{Title: "Legacy claim task"})
	if _, err := s.StartTask(WithAgent(ctx, "alpha"), "RV", tk3.Key, false, agent, "alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DELETE FROM task_attempts WHERE task_id = ?`, tk3.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseClaim(ctx, "RV", tk3.Key); err != nil {
		t.Fatal(err)
	}
	att3, err := s.ListTaskAttempts(ctx, "RV", tk3.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(att3) != 1 || att3[0].Outcome != model.AttemptReleased || att3[0].AgentName != "alpha" || att3[0].Provider != "claude" {
		t.Fatalf("expected fallback released attempt with holder metadata, got %+v", att3)
	}

	// Direct CompleteTask from todo creates 1 closed done attempt.
	tk4 := add(t, s, ctx, CreateTaskInput{Title: "Direct complete"})
	if _, err := s.CompleteTask(WithAgent(ctx, "beta"), "RV", tk4.Key, "done directly", false, false, false, agent, "beta"); err != nil {
		t.Fatal(err)
	}
	att4, err := s.ListTaskAttempts(ctx, "RV", tk4.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(att4) != 1 || att4[0].Outcome != model.AttemptDone || att4[0].AgentName != "beta" {
		t.Fatalf("expected 1 done attempt for direct CompleteTask, got %+v", att4)
	}

	// LogCompletedTask creates 1 closed done attempt.
	loggedRes, err := s.LogCompletedTask(WithAgent(ctx, "alpha"), CreateTaskInput{
		ProjectKey: "RV",
		Title:      "Ad-hoc fix",
		ActorRole:  agent,
		ActorName:  "alpha",
	}, "fixed typo")
	if err != nil {
		t.Fatal(err)
	}
	attLogged, err := s.ListTaskAttempts(ctx, "RV", loggedRes.Task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(attLogged) != 1 || attLogged[0].Outcome != model.AttemptDone || attLogged[0].AgentName != "alpha" {
		t.Fatalf("expected 1 done attempt for LogCompletedTask, got %+v", attLogged)
	}

	// for:user task completed by user should not create a synthetic agent attempt.
	userTask := add(t, s, ctx, CreateTaskInput{Title: "Pick color", OwnerRole: model.OwnerUser, Kind: model.KindDecision})
	if _, err := s.CompleteTask(ctx, "RV", userTask.Key, "Blue", true, false, false, agent, "alpha"); err != nil {
		t.Fatal(err)
	}
	userSum, err := s.GetTaskTelemetrySummary(ctx, "RV", userTask.Key)
	if err != nil {
		t.Fatal(err)
	}
	if userSum != nil {
		t.Fatalf("expected nil telemetry summary for for:user task, got %+v", userSum)
	}
}

func TestRecordTaskTelemetryValidationRedactionIsolationAndArchive(t *testing.T) {
	conn := openTestDB(t, filepath.Join(t.TempDir(), "isolation.db"))

	acc := NewAccounts(conn)
	ctx := context.Background()
	u1, err := acc.EnsureBootstrapAdmin(ctx, "user1", HashToken("ptm_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	if err != nil {
		t.Fatal(err)
	}
	u2, err := acc.CreateUser(ctx, u1, CreateUserInput{Handle: "user2"})
	if err != nil {
		t.Fatal(err)
	}

	s1 := ForUser(conn, u1.ID)
	s2 := ForUser(conn, u2.ID)
	if _, err := s1.CreateProject(ctx, CreateProjectInput{Key: "ISO", Name: "Isolated"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.JoinTeam(ctx, model.JoinRequest{Project: "ISO", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	tk, err := s1.CreateTask(ctx, CreateTaskInput{ProjectKey: "ISO", Title: "Tracked task"})
	if err != nil {
		t.Fatal(err)
	}

	// Reject empty input.
	if _, err := s1.RecordTaskTelemetry(ctx, "ISO", tk.Key, model.TelemetryInput{}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("expected validation error for empty input, got %v", err)
	}

	// Reject negative counters.
	neg := int64(-1)
	negInt := -1
	for name, bad := range map[string]model.TelemetryInput{
		"duration_ms":     {DurationMs: &neg},
		"input_tokens":    {InputTokens: &neg},
		"output_tokens":   {OutputTokens: &neg},
		"cached_tokens":   {CachedTokens: &neg},
		"verify_attempts": {VerifyAttempts: &negInt},
	} {
		if _, err := s1.RecordTaskTelemetry(ctx, "ISO", tk.Key, bad); appCode(err) != model.ErrCodeValidation {
			t.Fatalf("%s: expected validation error, got %v", name, err)
		}
	}

	// Cross-user isolation: user2 sees NOT_FOUND.
	inTok := int64(100)
	if _, err := s2.RecordTaskTelemetry(ctx, "ISO", tk.Key, model.TelemetryInput{InputTokens: &inTok}); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("expected NOT_FOUND for cross-user RecordTaskTelemetry, got %v", err)
	}

	// Secret redaction, VerifyPassed auto-setting VerifyAttempts=1, and agent model sync.
	passed := true
	agentCtx := WithAgent(ctx, "heron")
	if _, err := s1.StartTask(agentCtx, "ISO", tk.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	rec, err := s1.RecordTaskTelemetry(agentCtx, "ISO", tk.Key, model.TelemetryInput{
		Provider:         "OpenAI sk-secretToken1234567890",
		Model:            "gpt-5 ptm_0123456789abcdef0123",
		VerifyPassed:     &passed,
		EscalationReason: "failed with Bearer abcdef1234567890",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.Provider, "sk-") || strings.Contains(rec.Model, "ptm_") || strings.Contains(rec.EscalationReason, "abcdef") {
		t.Fatalf("expected secret patterns redacted, got %+v", rec)
	}
	if rec.VerifyAttempts != 1 || rec.VerifyPassed == nil || !*rec.VerifyPassed {
		t.Fatalf("expected verify_attempts=1 verify_passed=true, got %+v", rec)
	}
	ag, err := s1.GetAgent(ctx, "heron")
	if err != nil {
		t.Fatal(err)
	}
	if ag.Model != rec.Model {
		t.Fatalf("expected agents.model synced to %q, got %q", rec.Model, ag.Model)
	}

	// Release then record Escalated: true -> upgrades outcome released -> escalated.
	if _, err := s1.ReleaseTask(agentCtx, "ISO", tk.Key, "too hard", agent, "heron"); err != nil {
		t.Fatal(err)
	}
	esc := true
	upgraded, err := s1.RecordTaskTelemetry(agentCtx, "ISO", tk.Key, model.TelemetryInput{
		Escalated:        &esc,
		EscalationReason: "needs opus",
	})
	if err != nil {
		t.Fatal(err)
	}
	if upgraded.Outcome != model.AttemptEscalated || !upgraded.Escalated || upgraded.EscalationReason != "needs opus" {
		t.Fatalf("expected released upgraded to escalated, got %+v", upgraded)
	}
	sum, err := s1.GetTaskTelemetrySummary(ctx, "ISO", tk.Key)
	if err != nil || sum == nil {
		t.Fatal(err)
	}
	if sum.EscalationCount != 1 || sum.ReleaseCount != 0 {
		t.Fatalf("expected EscalationCount=1 ReleaseCount=0 after upgrade, got %+v", sum)
	}

	// Archived project refuses RecordTaskTelemetry.
	archived := true
	if _, err := s1.UpdateProject(ctx, "ISO", UpdateProjectInput{Archived: &archived}); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.RecordTaskTelemetry(agentCtx, "ISO", tk.Key, model.TelemetryInput{InputTokens: &inTok}); appCode(err) != model.ErrCodeProjectArchived {
		t.Fatalf("expected PROJECT_ARCHIVED, got %v", err)
	}
}

func TestReportAgentTelemetryDeltasAndRehoming(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "DEST", Name: "Destination"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "ARC", Name: "Archived"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}

	// Negative delta rejected.
	if _, err := s.ReportAgent(ctx, model.TeamEvent{
		Agent:     "heron",
		Telemetry: &model.TelemetryDelta{InputTokens: -5},
	}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("expected validation error for negative telemetry delta, got %v", err)
	}

	// 0 claimed tasks: ev.Model persists on agent, delta is ignored (no synthetic attempt).
	ag, err := s.ReportAgent(ctx, model.TeamEvent{
		Agent: "heron",
		Model: "claude-sonnet-4-6",
		Telemetry: &model.TelemetryDelta{
			DurationMs:  500,
			InputTokens: 100,
		},
		Quiet: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ag.Model != "claude-sonnet-4-6" {
		t.Fatalf("expected agent model updated to claude-sonnet-4-6, got %q", ag.Model)
	}
	attemptsZero, err := s.ListProjectAttempts(ctx, "RV", false, 0)
	if err != nil || len(attemptsZero) != 0 {
		t.Fatalf("expected 0 project attempts with 0 claimed tasks, got %+v err=%v", attemptsZero, err)
	}

	// 1 claimed task: delta attributes cleanly; CompleteTask preserves hook-accumulated duration_ms > 0.
	t1 := add(t, s, ctx, CreateTaskInput{Title: "Single claimed"})
	agentCtx := WithAgent(ctx, "heron")
	if _, err := s.StartTask(agentCtx, "RV", t1.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReportAgent(ctx, model.TeamEvent{
		Agent: "heron",
		Model: "claude-opus-4-6",
		Telemetry: &model.TelemetryDelta{
			DurationMs:   4321,
			InputTokens:  1200,
			OutputTokens: 340,
			CachedTokens: 800,
		},
		Quiet: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReportAgent(ctx, model.TeamEvent{
		Agent: "heron",
		Telemetry: &model.TelemetryDelta{
			DurationMs:   100,
			InputTokens:  200,
			OutputTokens: 60,
			CachedTokens: 100,
		},
		Quiet: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(agentCtx, "RV", t1.Key, "finished", false, false, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	a1, err := s.ListTaskAttempts(ctx, "RV", t1.Key)
	if err != nil || len(a1) != 1 {
		t.Fatalf("expected 1 attempt for %s, got %+v err=%v", t1.Key, a1, err)
	}
	if a1[0].Model != "claude-opus-4-6" || a1[0].DurationMs != 4421 || a1[0].InputTokens != 1400 || a1[0].OutputTokens != 400 || a1[0].CachedTokens != 900 {
		t.Fatalf("expected preserved accumulated deltas on %s, got %+v", t1.Key, a1[0])
	}

	// 2 concurrent claimed tasks: model updates open attempts, but token/duration delta is skipped to prevent double-counting.
	t2 := add(t, s, ctx, CreateTaskInput{Title: "Concurrent A"})
	t3 := add(t, s, ctx, CreateTaskInput{Title: "Concurrent B"})
	if _, err := s.StartTask(agentCtx, "RV", t2.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTask(agentCtx, "RV", t3.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReportAgent(ctx, model.TeamEvent{
		Agent: "heron",
		Model: "claude-haiku-4-5",
		Telemetry: &model.TelemetryDelta{
			DurationMs:  999,
			InputTokens: 500,
		},
		Quiet: true,
	}); err != nil {
		t.Fatal(err)
	}
	a2, _ := s.ListTaskAttempts(ctx, "RV", t2.Key)
	a3, _ := s.ListTaskAttempts(ctx, "RV", t3.Key)
	if a2[0].Model != "claude-haiku-4-5" || a3[0].Model != "claude-haiku-4-5" {
		t.Fatalf("expected model updated on both open attempts, got %q and %q", a2[0].Model, a3[0].Model)
	}
	if a2[0].InputTokens != 0 || a2[0].DurationMs != 0 || a3[0].InputTokens != 0 || a3[0].DurationMs != 0 {
		t.Fatalf("expected zero token/duration attribution across 2 concurrent claims, got a2=%+v a3=%+v", a2[0], a3[0])
	}

	// ListProjectAttempts & archived project filtering + limit.
	arcTask := add(t, s, ctx, CreateTaskInput{ProjectKey: "ARC", Title: "Archived attempt"})
	if _, err := s.CompleteTask(ctx, "ARC", arcTask.Key, "done", false, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	archived := true
	if _, err := s.UpdateProject(ctx, "ARC", UpdateProjectInput{Archived: &archived}); err != nil {
		t.Fatal(err)
	}
	allAtt, err := s.ListProjectAttempts(ctx, "", true, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range allAtt {
		if a.TaskKey == arcTask.Key {
			t.Fatalf("allProjects=true included archived project attempt: %+v", a)
		}
	}
	limAtt, err := s.ListProjectAttempts(ctx, "RV", false, 2)
	if err != nil || len(limAtt) != 2 {
		t.Fatalf("expected limit=2 on RV attempts, got len=%d err=%v", len(limAtt), err)
	}

	// MoveTaskToProject updates task_attempts.project_id.
	if _, err := s.CompleteTask(agentCtx, "RV", t2.Key, "done A", false, false, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	moved, err := s.MoveTaskToProject(ctx, "RV", t2.Key, "DEST", "", agent, "heron")
	if err != nil {
		t.Fatal(err)
	}
	destAtt, err := s.ListProjectAttempts(ctx, "DEST", false, 0)
	if err != nil || len(destAtt) != 1 || destAtt[0].TaskKey != moved.Keys[t2.Key] {
		t.Fatalf("expected moved task attempt in DEST, got %+v err=%v", destAtt, err)
	}

	// MergeProject updates remaining RV task_attempts.project_id into DEST.
	if _, err := s.MergeProject(WithAgent(ctx, "heron"), "RV", "DEST", agent, "heron"); err != nil {
		t.Fatal(err)
	}
	destAll, err := s.ListProjectAttempts(ctx, "DEST", false, 0)
	if err != nil || len(destAll) != 3 {
		t.Fatalf("expected all 3 attempts moved to DEST after MergeProject, got len=%d (%+v) err=%v", len(destAll), destAll, err)
	}
	rvRemaining, err := s.ListProjectAttempts(ctx, "RV", false, 0)
	if err != nil || len(rvRemaining) != 0 {
		t.Fatalf("expected 0 attempts left in RV after MergeProject, got %+v err=%v", rvRemaining, err)
	}
}

func TestRecordVerifyRun(t *testing.T) {
	s, ctx := setupProject(t)
	tk := add(t, s, ctx, CreateTaskInput{Title: "Verify me"})

	// No attempt yet: one is recorded.
	sum, err := s.RecordVerifyRun(ctx, "RV", tk.Key, false)
	if err != nil {
		t.Fatal(err)
	}
	if sum == nil || sum.AttemptCount != 1 || sum.TotalVerifyAttempts != 1 || sum.VerifyPassed == nil || *sum.VerifyPassed {
		t.Fatalf("first run: %+v", sum)
	}

	// Later runs add to the current attempt.
	if _, err := s.StartTask(ctx, "RV", tk.Key, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordVerifyRun(ctx, "RV", tk.Key, false); err != nil {
		t.Fatal(err)
	}
	if sum, err = s.RecordVerifyRun(ctx, "RV", tk.Key, true); err != nil {
		t.Fatal(err)
	}
	attempts, err := s.ListTaskAttempts(ctx, "RV", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	cur := attempts[len(attempts)-1]
	if cur.Outcome != model.AttemptInProgress || cur.VerifyAttempts != 2 || cur.VerifyPassed == nil || !*cur.VerifyPassed {
		t.Fatalf("open attempt: %+v (all %+v)", cur, attempts)
	}
	if sum.TotalVerifyAttempts != 3 || !*sum.VerifyPassed {
		t.Fatalf("summary: %+v", sum)
	}

	if _, err := s.RecordVerifyRun(ctx, "RV", "RV-999", true); err == nil {
		t.Fatal("unknown task should fail")
	}
}

func TestRecordVerifyRecheck(t *testing.T) {
	s, ctx := setupProject(t)
	tk := add(t, s, ctx, CreateTaskInput{Title: "Recheck me"})
	cur := func() model.TaskAttempt {
		t.Helper()
		as, err := s.ListTaskAttempts(ctx, "RV", tk.Key)
		if err != nil || len(as) == 0 {
			t.Fatalf("attempts %+v err=%v", as, err)
		}
		return as[len(as)-1]
	}

	// A recheck with no verify run yet counts as one.
	if _, err := s.RecordVerifyRecheck(ctx, "RV", tk.Key, true); err != nil {
		t.Fatal(err)
	}
	if a := cur(); a.VerifyAttempts != 1 || a.VerifyPassed == nil || !*a.VerifyPassed {
		t.Fatalf("first recheck: %+v", a)
	}

	if _, err := s.StartTask(ctx, "RV", tk.Key, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	// Open attempt: verify.run passes, then the merge re-verify passes: still 1.
	if _, err := s.RecordVerifyRun(ctx, "RV", tk.Key, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordVerifyRecheck(ctx, "RV", tk.Key, true); err != nil {
		t.Fatal(err)
	}
	if a := cur(); a.VerifyAttempts != 1 || !*a.VerifyPassed {
		t.Fatalf("passed recheck counted: %+v", a)
	}
	// A failed recheck counts and clears verify_passed.
	if _, err := s.RecordVerifyRecheck(ctx, "RV", tk.Key, false); err != nil {
		t.Fatal(err)
	}
	if a := cur(); a.VerifyAttempts != 2 || *a.VerifyPassed {
		t.Fatalf("failed recheck: %+v", a)
	}
	// A passing recheck after a failure is a new attempt (the fix was verified).
	if _, err := s.RecordVerifyRecheck(ctx, "RV", tk.Key, true); err != nil {
		t.Fatal(err)
	}
	if a := cur(); a.VerifyAttempts != 3 || !*a.VerifyPassed {
		t.Fatalf("recheck after failure: %+v", a)
	}
}

func TestEfficiencyReport(t *testing.T) {
	s, ctx := setupProject(t)
	i64 := func(v int64) *int64 { return &v }
	in := func(v int) *int { return &v }
	b := func(v bool) *bool { return &v }

	easy := add(t, s, ctx, CreateTaskInput{Title: "Easy one", Difficulty: model.DifficultyEasy})
	hard := add(t, s, ctx, CreateTaskInput{Title: "Hard one", Difficulty: model.DifficultyHard})

	// easy: a released attempt, then a done one that passed verification first time.
	if _, err := s.StartTask(ctx, "RV", easy.Key, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordTaskTelemetry(ctx, "RV", easy.Key, model.TelemetryInput{Provider: "claude", Model: "haiku", InputTokens: i64(10)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReleaseTask(ctx, "RV", easy.Key, "later", agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTask(ctx, "RV", easy.Key, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordTaskTelemetry(ctx, "RV", easy.Key, model.TelemetryInput{Provider: "claude", Model: "haiku",
		InputTokens: i64(100), OutputTokens: i64(50), DurationMs: i64(1000), VerifyAttempts: in(1), VerifyPassed: b(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "RV", easy.Key, "done", false, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	// hard: done after two verify runs, escalated.
	if _, err := s.StartTask(ctx, "RV", hard.Key, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordTaskTelemetry(ctx, "RV", hard.Key, model.TelemetryInput{Provider: "claude", Model: "opus",
		InputTokens: i64(1000), OutputTokens: i64(500), VerifyAttempts: in(2), VerifyPassed: b(true), Escalated: b(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "RV", hard.Key, "done", false, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}

	rep, err := s.EfficiencyReport(ctx, "RV", false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Attempts != 3 || rep.Tasks != 2 || rep.Done != 2 || rep.Retries != 1 || rep.Releases != 1 || rep.Escalated != 1 ||
		rep.Verified != 2 || rep.FirstPass != 1 || rep.FirstPassRate == nil || *rep.FirstPassRate != 0.5 ||
		rep.DoneRate == nil || *rep.DoneRate != 0.667 || rep.InputTokens != 1110 || rep.TokensPerDone != (1110+550)/2 {
		t.Fatalf("totals = %+v", rep.EfficiencyStats)
	}
	if len(rep.Rows) != 2 {
		t.Fatalf("rows = %+v", rep.Rows)
	}
	e, h := rep.Rows[0], rep.Rows[1]
	if e.Difficulty != model.DifficultyEasy || e.Model != "haiku" || e.Attempts != 2 || e.Tasks != 1 || e.Retries != 1 || *e.FirstPassRate != 1 || e.TokensPerDone != 160 {
		t.Fatalf("easy row = %+v", e)
	}
	if h.Difficulty != model.DifficultyHard || h.Model != "opus" || *h.FirstPassRate != 0 || h.Escalated != 1 {
		t.Fatalf("hard row = %+v", h)
	}

	all, err := s.EfficiencyReport(ctx, "", true)
	if err != nil || all.Attempts != 3 {
		t.Fatalf("all projects: %+v %v", all.EfficiencyStats, err)
	}
	if _, err := s.EfficiencyReport(ctx, "NOPE", false); err == nil {
		t.Fatal("unknown project")
	}
}

// PTM-329: a dispatched run's attempt carries its band, effort and run id; a hand-run attempt
// leaves them empty; the efficiency report splits rows by effort and band.
func TestDispatchedAttemptCarriesBandAndEffort(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)
	manual, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DSP", Title: "By hand", Difficulty: "easy"})
	if err != nil {
		t.Fatal(err)
	}

	// The orchestrator pre-claims, then creates the run.
	claim := func(agent string) {
		t.Helper()
		if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "DSP", Name: agent, Machine: "pi"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.StartTask(WithAgent(ctx, agent), "DSP", task.Key, true, model.OwnerAgent, agent); err != nil {
			t.Fatal(err)
		}
	}
	claim("d-dsp-1-1")
	run, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude",
		Model: "claude-haiku-5-5", Band: ptr(2), Effort: "low", AgentName: "d-dsp-1-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTask(ctx, "DSP", manual.Key, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	atts, err := s.ListTaskAttempts(ctx, "DSP", task.Key)
	if err != nil || len(atts) != 1 {
		t.Fatalf("dispatched attempts = %+v, %v", atts, err)
	}
	a := atts[0]
	if a.Band == nil || *a.Band != 2 || a.Effort != "low" || a.DispatchRunID == nil || *a.DispatchRunID != run.ID {
		t.Fatalf("dispatched attempt = %+v", a)
	}
	atts, err = s.ListTaskAttempts(ctx, "DSP", manual.Key)
	if err != nil || len(atts) != 1 {
		t.Fatalf("manual attempts = %+v, %v", atts, err)
	}
	if m := atts[0]; m.Band != nil || m.DispatchRunID != nil || m.Effort != "" {
		t.Fatalf("manual attempt = %+v", m)
	}

	// An approved run claims after it is created: the new attempt is stamped when it opens.
	if _, err := s.ReleaseTask(WithAgent(AsOrchestrator(ctx), "d-dsp-1-1"), "DSP", task.Key, "next", model.OwnerAgent, "d-dsp-1-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.LeaveTeam(AsOrchestrator(ctx), "d-dsp-1-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled)}); err != nil {
		t.Fatal(err)
	}
	run2, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude",
		Model: "claude-haiku-5-5", Band: ptr(3), Effort: "medium", AgentName: "d-dsp-1-2", ParentRunID: &run.ID})
	if err != nil {
		t.Fatal(err)
	}
	claim("d-dsp-1-2")
	atts, err = s.ListTaskAttempts(ctx, "DSP", task.Key)
	if err != nil || len(atts) != 2 {
		t.Fatalf("attempts after retry = %+v, %v", atts, err)
	}
	var second model.TaskAttempt
	for _, x := range atts {
		if x.AttemptNum == 2 {
			second = x
		}
	}
	if second.Band == nil || *second.Band != 3 || second.Effort != "medium" || second.DispatchRunID == nil || *second.DispatchRunID != run2.ID {
		t.Fatalf("second attempt = %+v", second)
	}

	rep, err := s.EfficiencyReport(ctx, "DSP", false)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, r := range rep.Rows {
		seen[r.Effort+"/"+bandLabel(r.Band)] = true
	}
	if len(rep.Rows) != 3 || !seen["low/2"] || !seen["medium/3"] || !seen["/-"] {
		t.Fatalf("rows = %+v", rep.Rows)
	}
}
