package store

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"ptm/internal/calibrate"
	"ptm/internal/model"
)

// The dispatch tier boundaries reproduce every seeded tier from its list-price cost_weight.
func TestTierForReproducesSeeds(t *testing.T) {
	for _, p := range DefaultModelProfiles {
		if got := calibrate.TierFor(p.CostWeight); p.ExpenseTier == nil || got != *p.ExpenseTier {
			t.Errorf("%s/%s/%s weight %v: TierFor %d, seeded %v", p.Provider, p.ModelSlug, p.Effort, p.CostWeight, got, p.ExpenseTier)
		}
	}
}

func TestAttemptSlot(t *testing.T) {
	for in, want := range map[[3]string]model.SlotKey{
		{"Claude", "claude-opus-5-5[1m]", "high"}:    {Provider: "claude", Model: "claude-opus-5-5", Effort: "high"},
		{"claude", "claude-opus-5-5-20261101", ""}:   {Provider: "claude", Model: "claude-opus-5-5", Effort: ""},
		{"antigravity", "gemini-4-neon-high", ""}:    {Provider: "antigravity", Model: "gemini-4-neon", Effort: "high"},
		{"antigravity", "gemini-4-neon-high", "low"}: {Provider: "antigravity", Model: "gemini-4-neon", Effort: "low"},
	} {
		if got := attemptSlot(in[0], in[1], in[2]); got != want {
			t.Errorf("attemptSlot%v = %+v, want %+v", in, got, want)
		}
	}
}

// runAttempts finishes n easy tasks, each one attempt of the model costing outTokens output
// tokens at list price.
func runAttempts(t *testing.T, s *Store, ctx context.Context, n int, mdl, effort string, outTokens int64) {
	t.Helper()
	for i := 0; i < n; i++ {
		tk := add(t, s, ctx, CreateTaskInput{Title: fmt.Sprintf("%s %s %d", mdl, effort, i), Difficulty: model.DifficultyEasy})
		if _, err := s.StartTask(ctx, "RV", tk.Key, false, model.OwnerAgent, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RecordTaskTelemetry(ctx, "RV", tk.Key, model.TelemetryInput{Provider: "claude", Model: mdl,
			Effort: effort, OutputTokens: &outTokens}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CompleteTask(ctx, "RV", tk.Key, "done", false, false, false, model.OwnerAgent, ""); err != nil {
			t.Fatal(err)
		}
	}
}

func profileTier(t *testing.T, s *Store, ctx context.Context, provider, mdl, effort string) (int64, *int) {
	t.Helper()
	ps, err := s.ListModelProfiles(ctx, ModelProfileFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.Provider == provider && p.ModelSlug == mdl && p.Effort == effort {
			return p.ID, p.ExpenseTier
		}
	}
	t.Fatalf("no profile %s/%s/%s", provider, mdl, effort)
	return 0, nil
}

const (
	haiku  = "claude-haiku-5-5"  // $0.5 per million output: weight 0.25 at low
	sonnet = "claude-sonnet-5-5" // $10: weight 10 at medium (E3)
	opus   = "claude-opus-5-5"   // $20: weight 30 at high (E5)
)

// The periodic recalibration follows finished tasks: tiers hold below the sample minimum, move once
// there is enough evidence, and each move is logged with that evidence.
func TestExpenseTiersFollowObservedCost(t *testing.T) {
	s, ctx := setupProject(t)
	if err := s.EnsureDefaultModelProfiles(ctx); err != nil {
		t.Fatal(err)
	}
	// $0.01 per unit of weight: haiku and opus cost what their list price predicts.
	runAttempts(t, s, ctx, 8, haiku, "low", 5_000)  // $0.0025
	runAttempts(t, s, ctx, 8, opus, "high", 15_000) // $0.30
	// Sonnet medium costs $0.25 per attempt: weight 25, E4. The run at 20 finished attempts
	// saw only 4 of these, below the minimum, and left it alone.
	runAttempts(t, s, ctx, 4, sonnet, "medium", 25_000)
	if err := s.RecalibrateIfDue(ctx); err != nil {
		t.Fatal(err)
	}
	if _, tier := profileTier(t, s, ctx, "claude", sonnet, "medium"); tier == nil || *tier != 3 {
		t.Fatalf("moved below the sample minimum: %v", tier)
	}
	// Five more finished attempts make the next run due; sonnet now has 9 samples. Finishing the
	// tasks does not run it (PTM-862).
	runAttempts(t, s, ctx, 5, sonnet, "medium", 25_000)
	if _, tier := profileTier(t, s, ctx, "claude", sonnet, "medium"); tier == nil || *tier != 3 {
		t.Fatalf("finishing a task recalibrated: tier %v", tier)
	}
	if err := s.RecalibrateIfDue(ctx); err != nil {
		t.Fatal(err)
	}
	id, tier := profileTier(t, s, ctx, "claude", sonnet, "medium")
	if tier == nil || *tier != 4 {
		t.Fatalf("sonnet medium tier %v, want 4", tier)
	}
	// Sonnet through Antigravity has no evidence of its own and keeps its seed.
	if _, tier := profileTier(t, s, ctx, "antigravity", sonnet, "medium"); tier == nil || *tier != 3 {
		t.Fatalf("antigravity sonnet tier %v", tier)
	}
	changes, err := s.ListExpenseTierChanges(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 {
		t.Fatalf("changes %+v", changes)
	}
	c := changes[0]
	if c.ProfileID == nil || *c.ProfileID != id || c.Status != model.TierChangeApplied || c.FromTier == nil ||
		*c.FromTier != 3 || c.ToTier != 4 || c.DecidedAt == "" {
		t.Fatalf("change %+v", c)
	}
	var ev calibrate.TierEvidence
	if err := json.Unmarshal(c.Evidence, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Samples != 9 || ev.ByDifficulty["easy"] != 9 || ev.ListWeight != 10 || ev.ObservedWeight < 24.9 || ev.ObservedWeight > 25.1 {
		t.Fatalf("evidence %+v", ev)
	}
	// Running again with the same evidence changes nothing.
	rep, err := s.RecalibrateExpenseTiers(ctx)
	if err != nil || len(rep.Changes) != 0 || rep.Attempts != 25 || rep.Priced != 25 {
		t.Fatalf("rerun %+v %v", rep, err)
	}
}

// A move that would stop a model needing approval waits for the user. Approving applies it;
// a rejected move is not proposed again until there is twice the evidence.
func TestExpenseTierMoveOutOfApprovalWaitsForUser(t *testing.T) {
	s, ctx := setupProject(t)
	runAttempts(t, s, ctx, 8, haiku, "low", 5_000)
	runAttempts(t, s, ctx, 8, sonnet, "medium", 10_000)
	// Opus high costs $0.20 per attempt: weight 20, E4, which no longer needs approval.
	runAttempts(t, s, ctx, 8, opus, "high", 10_000)
	rep, err := s.RecalibrateExpenseTiers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Changes) != 1 || rep.Changes[0].Status != model.TierChangePending || rep.Changes[0].ToTier != 4 {
		t.Fatalf("changes %+v", rep.Changes)
	}
	if _, tier := profileTier(t, s, ctx, "claude", opus, "high"); tier == nil || *tier != 5 {
		t.Fatalf("applied without approval: %v", tier)
	}
	// Re-running keeps the one pending change.
	if rep, err := s.RecalibrateExpenseTiers(ctx); err != nil || len(rep.Changes) != 0 {
		t.Fatalf("rerun %+v %v", rep, err)
	}
	pending, err := s.ListExpenseTierChanges(ctx, model.TierChangePending, 0)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending %+v %v", pending, err)
	}
	// A project's own change is found by the project's slug as well as its key.
	if _, err := s.db.ExecContext(ctx, `UPDATE expense_tier_changes SET project_id = (SELECT id FROM projects WHERE key = 'RV') WHERE id = ?`, pending[0].ID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"rv", "review"} {
		if got, err := s.PendingExpenseTierChanges(ctx, name, false); err != nil || len(got) != 1 {
			t.Fatalf("pending in project %q: %+v %v", name, got, err)
		}
	}

	// Rejected: not proposed again on the same evidence.
	if c, err := s.DecideExpenseTierChange(ctx, pending[0].ID, false); err != nil || c.Status != model.TierChangeRejected {
		t.Fatalf("reject %+v %v", c, err)
	}
	if rep, err := s.RecalibrateExpenseTiers(ctx); err != nil || len(rep.Changes) != 0 {
		t.Fatalf("re-proposed after rejection: %+v %v", rep, err)
	}
	if _, err := s.DecideExpenseTierChange(ctx, pending[0].ID, true); err == nil {
		t.Fatal("decided a change twice")
	}
	// With twice the evidence it is proposed again, and approving applies it.
	runAttempts(t, s, ctx, 8, opus, "high", 10_000)
	rep, err = s.RecalibrateExpenseTiers(ctx)
	if err != nil || len(rep.Changes) != 1 || rep.Changes[0].Status != model.TierChangePending {
		t.Fatalf("not re-proposed: %+v %v", rep, err)
	}
	c, err := s.DecideExpenseTierChange(ctx, rep.Changes[0].ID, true)
	if err != nil || c.Status != model.TierChangeApproved {
		t.Fatalf("approve %+v %v", c, err)
	}
	if _, tier := profileTier(t, s, ctx, "claude", opus, "high"); tier == nil || *tier != 4 {
		t.Fatalf("approved move not applied: %v", tier)
	}
}

// With approval switched off (line 6) in every project, no move removes approval, so it applies.
func TestExpenseTierMoveAppliesWhenNoApprovalLine(t *testing.T) {
	s, ctx := setupProject(t)
	never := model.ExpenseMax + 1
	if _, err := s.UpdateDispatchSettings(ctx, "RV", model.DispatchSettingsPatch{ApproveFromExpense: &never}); err != nil {
		t.Fatal(err)
	}
	runAttempts(t, s, ctx, 8, haiku, "low", 5_000)
	runAttempts(t, s, ctx, 8, sonnet, "medium", 10_000)
	runAttempts(t, s, ctx, 8, opus, "high", 10_000)
	rep, err := s.RecalibrateExpenseTiers(ctx)
	if err != nil || len(rep.Changes) != 1 || rep.Changes[0].Status != model.TierChangeApplied {
		t.Fatalf("%+v %v", rep, err)
	}
}

// ptm_next lists a project's own pending tier moves and global ones, not other projects' (PTM-368).
func TestNextListsPendingTierChanges(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "OT", Name: "Other"}); err != nil {
		t.Fatal(err)
	}
	ins := func(projectKey string) {
		t.Helper()
		var pid any
		if projectKey != "" {
			var id int64
			if err := s.db.QueryRowContext(ctx, `SELECT id FROM projects WHERE key = ?`, projectKey).Scan(&id); err != nil {
				t.Fatal(err)
			}
			pid = id
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO expense_tier_changes(owner_id, project_id, provider, model_slug,
			effort, from_tier, to_tier, status, evidence_json, created_at) VALUES (?, ?, 'claude', ?, '', 5, 4, 'pending', '{}', ?)`,
			s.userID, pid, "m-"+projectKey, nowUTC()); err != nil {
			t.Fatal(err)
		}
	}
	ins("")
	ins("RV")
	ins("OT")
	rep, err := s.GetNext(ctx, "RV", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.PendingTierChanges) != 2 || rep.PendingTierChanges[0].ProjectKey != "" || rep.PendingTierChanges[1].ProjectKey != "RV" {
		t.Fatalf("RV pending %+v", rep.PendingTierChanges)
	}
	if rep, err = s.GetNext(ctx, "", true, 10); err != nil || len(rep.PendingTierChanges) != 3 {
		t.Fatalf("all projects pending %+v %v", rep.PendingTierChanges, err)
	}
}
