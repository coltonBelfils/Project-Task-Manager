package mcp

import (
	"testing"

	"ptm/internal/model"
)

func TestMCPTelemetryLifecycleShowAndTeam(t *testing.T) {
	srv, _ := feedbackServer(t)

	var joined struct {
		Agent string `json:"agent"`
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "join"}, &joined)
	agName := joined.Agent

	tk := addTask(t, srv, map[string]any{
		"title":      "Telemetry lifecycle",
		"difficulty": "medium",
	})
	mustToolJSON(t, srv, "ptm_start", map[string]any{
		"project": "FB",
		"task":    tk.Key,
		"agent":   agName,
	}, nil)

	// Record verification telemetry mid-flight and verify team status surfaces updated model.
	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"project": "FB",
		"task":    tk.Key,
		"agent":   agName,
		"telemetry": map[string]any{
			"provider":        "claude",
			"model":           "claude-sonnet-4-6",
			"effort":          "High",
			"verify_attempts": 2,
			"verify_passed":   false,
		},
	}, nil)

	var teamStat struct {
		Agents []teamMember `json:"agents"`
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{
		"project": "FB",
		"action":  "status",
		"agent":   agName,
	}, &teamStat)
	if len(teamStat.Agents) != 1 || teamStat.Agents[0].Model != "claude-sonnet-4-6" {
		t.Fatalf("expected team status agent model claude-sonnet-4-6, got %+v", teamStat.Agents)
	}

	// Complete task with final usage/verification telemetry.
	mustToolJSON(t, srv, "ptm_done", map[string]any{
		"project":    "FB",
		"task":       tk.Key,
		"agent":      agName,
		"resolution": "verified and done",
		"telemetry": map[string]any{
			"duration_ms":        12500,
			"input_tokens":       4000,
			"output_tokens":      1200,
			"cached_tokens":      2500,
			"cache_write_tokens": 700,
			"verify_attempts":    3,
			"verify_passed":      true,
		},
	}, nil)

	var brief model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": tk.Key}, &brief)
	if brief.Telemetry == nil || brief.Telemetry.AttemptCount != 1 || brief.Telemetry.TotalDurationMs != 12500 ||
		brief.Telemetry.TotalInputTokens != 4000 || brief.Telemetry.TotalOutputTokens != 1200 ||
		brief.Telemetry.TotalCachedTokens != 2500 || brief.Telemetry.TotalCacheWrite != 700 || brief.Telemetry.TotalVerifyAttempts != 3 ||
		brief.Telemetry.VerifyPassed == nil || !*brief.Telemetry.VerifyPassed ||
		brief.Telemetry.LatestProvider != "claude" || brief.Telemetry.LatestModel != "claude-sonnet-4-6" ||
		brief.Telemetry.LatestOutcome != model.AttemptDone {
		t.Fatalf("unexpected brief ptm_show telemetry: %+v", brief.Telemetry)
	}

	var full struct {
		Context shapedContext `json:"context"`
	}
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": tk.Key, "detail": "full"}, &full)
	if full.Context.Telemetry == nil || full.Context.Telemetry.TotalInputTokens != 4000 || full.Context.Telemetry.LatestModel != "claude-sonnet-4-6" {
		t.Fatalf("unexpected full ptm_show telemetry: %+v", full.Context.Telemetry)
	}
	// PTM-343: effort is stored (normalized) on the attempt, and negative cache writes are refused.
	attempts, err := srv.store.ListProjectAttempts(t.Context(), "FB", false, 0)
	if err != nil || len(attempts) != 1 || attempts[0].Effort != "high" || attempts[0].CacheWriteTokens != 700 {
		t.Fatalf("attempt effort/cache writes: %+v %v", attempts, err)
	}
	if env, ctr := callTool(t, srv, 2, "ptm_update", map[string]any{"project": "FB", "task": tk.Key, "agent": agName,
		"telemetry": map[string]any{"cache_write_tokens": -1}}); env.Error == nil && !ctr.IsError {
		t.Fatal("negative cache_write_tokens accepted")
	}
}

func TestMCPTelemetryBatchReleaseEscalationTitleAndValidation(t *testing.T) {
	srv, _ := feedbackServer(t)
	agName := join(t, srv)

	// 1. ptm_done with items (batch) and title (ad-hoc logged work).
	b1 := addTask(t, srv, map[string]any{"title": "Batch item 1"})
	b2 := addTask(t, srv, map[string]any{"title": "Batch item 2"})
	mustToolJSON(t, srv, "ptm_done", map[string]any{
		"project": "FB",
		"agent":   agName,
		"items": []map[string]any{
			{
				"task":       b1.Key,
				"resolution": "done 1",
				"telemetry": map[string]any{
					"provider":      "codex",
					"model":         "gpt-5",
					"input_tokens":  500,
					"output_tokens": 120,
				},
			},
			{
				"task":       b2.Key,
				"resolution": "done 2",
				"telemetry": map[string]any{
					"provider":      "codex",
					"model":         "gpt-5",
					"input_tokens":  700,
					"verify_passed": true,
				},
			},
		},
	}, nil)

	var d1, d2 model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": b1.Key}, &d1)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": b2.Key}, &d2)
	if d1.Telemetry == nil || d1.Telemetry.TotalInputTokens != 500 || d2.Telemetry == nil || d2.Telemetry.TotalVerifyAttempts != 1 {
		t.Fatalf("unexpected batch done telemetry: d1=%+v d2=%+v", d1.Telemetry, d2.Telemetry)
	}

	var logged writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{
		"project":    "FB",
		"agent":      agName,
		"title":      "Ad-hoc telemetry chore",
		"resolution": "cleaned up",
		"telemetry": map[string]any{
			"provider":     "claude",
			"model":        "claude-haiku-4-5",
			"duration_ms":  900,
			"input_tokens": 250,
		},
	}, &logged)
	var dLogged model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": logged.Key}, &dLogged)
	if dLogged.Telemetry == nil || dLogged.Telemetry.LatestModel != "claude-haiku-4-5" || dLogged.Telemetry.TotalInputTokens != 250 {
		t.Fatalf("unexpected title-mode done telemetry: %+v", dLogged.Telemetry)
	}

	// 2. ptm_update {action: "release", reason, telemetry: {escalated: true}} defaults escalation_reason from reason.
	escTask := addTask(t, srv, map[string]any{"title": "Needs stronger model"})
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": escTask.Key, "agent": agName}, nil)
	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"project": "FB",
		"task":    escTask.Key,
		"agent":   agName,
		"action":  "release",
		"reason":  "needs stronger model",
		"telemetry": map[string]any{
			"escalated":     true,
			"verify_passed": false,
		},
	}, nil)
	var dEsc model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": escTask.Key}, &dEsc)
	if dEsc.Telemetry == nil || dEsc.Telemetry.EscalationCount != 1 || dEsc.Telemetry.ReleaseCount != 0 || dEsc.Telemetry.LatestOutcome != model.AttemptEscalated {
		t.Fatalf("unexpected escalated release telemetry summary: %+v", dEsc.Telemetry)
	}
	attempts, err := srv.store.ListTaskAttempts(t.Context(), "FB", escTask.Key)
	if err != nil || len(attempts) != 1 || attempts[0].EscalationReason != "needs stronger model" {
		t.Fatalf("expected escalation_reason defaulted from reason, got %+v err=%v", attempts, err)
	}

	// 3. ptm_update items mixing telemetry + verify_cmds/field edits together (PTM-249 + PTM-251 interop).
	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"project": "FB",
		"agent":   agName,
		"items": []map[string]any{
			{
				"task":              b1.Key,
				"verify_cmds":       []string{"go test ./..."},
				"file_scope_policy": "strict",
				"telemetry": map[string]any{
					"cached_tokens": 123,
				},
			},
			{
				"task": escTask.Key,
				"telemetry": map[string]any{
					"input_tokens": 321,
				},
			},
		},
	}, nil)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": b1.Key}, &d1)
	if len(d1.VerifyCmds) != 1 || d1.VerifyCmds[0] != "go test ./..." || d1.FileScopePolicy != model.FileScopeStrict || d1.Telemetry.TotalCachedTokens != 123 {
		t.Fatalf("expected PTM-249 verify fields and PTM-251 telemetry both applied in batch update: task=%+v tel=%+v", d1.Task, d1.Telemetry)
	}

	// 4. Validation errors and atomic rollback on ptm_done.
	expectToolAppError(t, srv, "ptm_update", map[string]any{
		"project":   "FB",
		"task":      escTask.Key,
		"telemetry": map[string]any{},
	}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_update", map[string]any{
		"project":   "FB",
		"task":      escTask.Key,
		"telemetry": map[string]any{"input_tokens": -1},
	}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_update", map[string]any{
		"project":   "FB",
		"task":      escTask.Key,
		"telemetry": map[string]any{"unknown_key": 1},
	}, model.ErrCodeValidation)

	rollbackTask := addTask(t, srv, map[string]any{"title": "Rollback completion"})
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": rollbackTask.Key, "agent": agName}, nil)
	expectToolAppError(t, srv, "ptm_done", map[string]any{
		"project":    "FB",
		"task":       rollbackTask.Key,
		"agent":      agName,
		"resolution": "should fail atomically",
		"telemetry":  map[string]any{"output_tokens": -5},
	}, model.ErrCodeValidation)
	var afterFail model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": rollbackTask.Key}, &afterFail)
	if afterFail.Status != model.StatusInProgress {
		t.Fatalf("expected %s rolled back to in_progress on telemetry failure, got %s", rollbackTask.Key, afterFail.Status)
	}
}
