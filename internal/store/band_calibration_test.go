package store

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"ptm/internal/calibrate"
	"ptm/internal/model"
)

// seedDispatchedAttempts inserts n finished dispatched attempts, each the first of a new task
// of difficulty diff, run by provider/model/effort at band. The first pass ones pass first
// time, the next fail ones escalate, and the rest are done after a verify retry.
func seedDispatchedAttempts(t *testing.T, s *Store, ctx context.Context, provider, mdl, effort, diff string, band, n, pass, fail int) {
	t.Helper()
	for i := 0; i < n; i++ {
		tk := add(t, s, ctx, CreateTaskInput{Title: fmt.Sprintf("%s %s b%d %d", mdl, diff, band, i), Difficulty: model.Difficulty(diff)})
		outcome, verifyAttempts, escalated := model.AttemptDone, 1, 0
		switch {
		case i < pass:
		case i < pass+fail:
			outcome, escalated = model.AttemptEscalated, 1
		default:
			verifyAttempts = 2
		}
		if _, err := s.DB().ExecContext(ctx, `INSERT INTO task_attempts(task_id, project_id, attempt_num, agent_name, provider, model,
			task_difficulty, outcome, started_at, ended_at, effort, band, verify_attempts, verify_passed, escalated, created_at, updated_at)
			VALUES (?, ?, 1, 'd-1', ?, ?, ?, ?, '2026-12-11T10:00:00Z', '2026-12-11T10:05:00Z', ?, ?, ?, 1, ?, '2026-12-11T10:00:00Z', '2026-12-11T10:05:00Z')`,
			tk.ID, tk.ProjectID, provider, mdl, diff, outcome, effort, band, verifyAttempts, escalated); err != nil {
			t.Fatal(err)
		}
	}
}

func findProfile(t *testing.T, s *Store, ctx context.Context, provider, mdl, effort string) model.ModelProfile {
	t.Helper()
	ps, err := s.ListModelProfiles(ctx, ModelProfileFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.Provider == provider && p.ModelSlug == mdl && p.Effort == effort && p.ProjectKey == "" {
			return p
		}
	}
	t.Fatalf("no profile %s/%s/%s", provider, mdl, effort)
	return model.ModelProfile{}
}

// Profiles move one band to follow outcomes at their band, with an audit trail; a user-made
// profile only gets a suggestion; and learned starting bands reach the dispatch settings.
func TestRecalibrateBands(t *testing.T) {
	s, ctx := setupProject(t)
	if err := s.EnsureDefaultModelProfiles(ctx); err != nil {
		t.Fatal(err)
	}
	failing := findProfile(t, s, ctx, "claude", "claude-sonnet-5-5", "low")
	easy := findProfile(t, s, ctx, "claude", "claude-haiku-5-5", "high")
	if failing.Band < 2 || easy.Band >= model.BandMax {
		t.Fatalf("seed bands moved: sonnet/low %d, haiku/high %d", failing.Band, easy.Band)
	}
	// Under the minimum nothing moves.
	seedDispatchedAttempts(t, s, ctx, "claude", "claude-sonnet-5-5", "low", "medium", failing.Band, calibrate.BandMinSamples-1, 0, calibrate.BandMinSamples-1)
	rep, err := s.RecalibrateBands(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Changes) != 0 {
		t.Fatalf("changes below the minimum: %+v", rep.Changes)
	}

	// One more failure moves the failing profile down; the easy passer moves up.
	seedDispatchedAttempts(t, s, ctx, "claude", "claude-sonnet-5-5", "low", "medium", failing.Band, 1, 0, 1)
	seedDispatchedAttempts(t, s, ctx, "claude", "claude-haiku-5-5", "high", "easy", easy.Band, 10, 10, 0)
	rep, err = s.RecalibrateBands(ctx)
	if err != nil {
		t.Fatal(err)
	}
	placements := map[int64]model.BandChange{}
	for _, c := range rep.Changes {
		if c.Kind == model.BandChangePlacement {
			placements[*c.ProfileID] = c
		}
	}
	if c := placements[failing.ID]; c.ToBand != failing.Band-1 || c.Status != model.BandChangeApplied || c.Reason != calibrate.BandReasonFailing {
		t.Fatalf("failing change = %+v (all %+v)", c, rep.Changes)
	}
	var ev calibrate.BandEvidence
	if err := json.Unmarshal(placements[failing.ID].Evidence, &ev); err != nil || ev.Samples != 10 || ev.Failed != 10 {
		t.Fatalf("evidence = %s, %v", placements[failing.ID].Evidence, err)
	}
	if c := placements[easy.ID]; c.ToBand != easy.Band+1 || c.Reason != calibrate.BandReasonEasyPass {
		t.Fatalf("easy change = %+v", c)
	}
	if p := findProfile(t, s, ctx, "claude", "claude-sonnet-5-5", "low"); p.Band != failing.Band-1 {
		t.Fatalf("sonnet/low band = %d", p.Band)
	}
	if p := findProfile(t, s, ctx, "claude", "claude-haiku-5-5", "high"); p.Band != easy.Band+1 {
		t.Fatalf("haiku/high band = %d", p.Band)
	}

	// The old-band evidence no longer counts: a re-run moves nothing.
	rep, err = s.RecalibrateBands(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range rep.Changes {
		if c.Kind == model.BandChangePlacement {
			t.Fatalf("moved again on old evidence: %+v", c)
		}
	}

	// Medium tasks started at band 2 pass 60% first time: medium's learned starting band
	// becomes 2 (the default is 4) and the settings carry it.
	seedDispatchedAttempts(t, s, ctx, "antigravity", "gemini-4-hydrogen", "low", "medium", 2, 10, 6, 2)
	if _, err := s.RecalibrateBands(ctx); err != nil {
		t.Fatal(err)
	}
	ds, err := s.GetDispatchSettings(ctx, "RV")
	if err != nil {
		t.Fatal(err)
	}
	if ds.StartBands["medium"] != 2 || ds.StartBandTarget != model.DefaultStartBandTarget {
		t.Fatalf("settings start bands = %v, target %v", ds.StartBands, ds.StartBandTarget)
	}
	starts, err := s.ListBandChanges(ctx, model.BandChangeStartBand, "", 0)
	if err != nil || len(starts) != 1 || starts[0].Difficulty != "medium" || starts[0].FromBand != model.DefaultRunBand ||
		starts[0].ToBand != 2 || starts[0].ProjectKey != "RV" {
		t.Fatalf("start band changes = %+v, %v", starts, err)
	}

	// Raising the project's target past 60% puts medium back on its default.
	target := 0.7
	if _, err := s.UpdateDispatchSettings(ctx, "RV", model.DispatchSettingsPatch{StartBandTarget: &target}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecalibrateBands(ctx); err != nil {
		t.Fatal(err)
	}
	if ds, err = s.GetDispatchSettings(ctx, "RV"); err != nil || len(ds.StartBands) != 0 || ds.StartBandTarget != 0.7 {
		t.Fatalf("after target 0.7: %+v, %v", ds, err)
	}
	bad := 0.0
	if _, err := s.UpdateDispatchSettings(ctx, "RV", model.DispatchSettingsPatch{StartBandTarget: &bad}); err == nil {
		t.Fatal("target 0 accepted")
	}
}

func TestUserProfileBandMoveIsOnlySuggested(t *testing.T) {
	s, ctx := setupProject(t)
	p, err := s.SaveModelProfile(ctx, model.ModelProfile{Band: 5, Provider: "codex", ModelSlug: "gpt-6.1-sol", Effort: "medium",
		Locality: "cloud", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	seedDispatchedAttempts(t, s, ctx, "codex", "gpt-6.1-sol", "medium", "hard", 5, 10, 1, 8)
	for i := 0; i < 2; i++ { // a re-run refreshes the suggestion instead of logging it again
		if _, err := s.RecalibrateBands(ctx); err != nil {
			t.Fatal(err)
		}
	}
	cs, err := s.ListBandChanges(ctx, model.BandChangePlacement, "", 0)
	if err != nil || len(cs) != 1 || cs[0].Status != model.BandChangeSuggested || cs[0].ToBand != 4 {
		t.Fatalf("changes = %+v, %v", cs, err)
	}
	if got := findProfile(t, s, ctx, "codex", "gpt-6.1-sol", "medium"); got.ID != p.ID || got.Band != 5 {
		t.Fatalf("user profile moved: %+v", got)
	}
}

// RecalibrateIfDue re-runs the band recalibration once enough dispatched attempts are new, and
// finishing a task does not run it (PTM-862).
func TestRecalibrateIfDueLearnsBands(t *testing.T) {
	s, ctx := setupProject(t)
	if err := s.EnsureDefaultModelProfiles(ctx); err != nil {
		t.Fatal(err)
	}
	hard := func() int {
		t.Helper()
		ds, err := s.GetDispatchSettings(ctx, "RV")
		if err != nil {
			t.Fatal(err)
		}
		return ds.StartBands["hard"]
	}
	run := func() {
		t.Helper()
		if err := s.RecalibrateIfDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	unlearned := hard()
	seedDispatchedAttempts(t, s, ctx, "antigravity", "gemini-4-hydrogen", "low", "hard", 3, 4, 4, 0)
	run()
	var runs int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM band_recalibrations`).Scan(&runs); err != nil || runs != 0 {
		t.Fatalf("ran after 4 new attempts: %d runs, %v", runs, err)
	}
	seedDispatchedAttempts(t, s, ctx, "antigravity", "gemini-4-hydrogen", "low", "hard", 3, 6, 5, 0)
	tk := add(t, s, ctx, CreateTaskInput{Title: "trigger"})
	if _, err := s.StartTask(ctx, "RV", tk.Key, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "RV", tk.Key, "done", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if got := hard(); got != unlearned {
		t.Fatalf("finishing a task recalibrated: hard start band %d", got)
	}
	run()
	if got := hard(); got != 3 {
		t.Fatalf("hard start band = %d, want 3", got)
	}
}
