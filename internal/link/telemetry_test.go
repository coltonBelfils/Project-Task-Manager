package link

import (
	"context"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

func TestExtractHookTelemetry(t *testing.T) {
	// Claude shape: top-level model/duration_ms and nested usage.
	claude := extractHookTelemetry([]byte(`{
		"hook_event_name":"Stop",
		"model":"claude-sonnet-4-6",
		"duration_ms":2400,
		"usage":{"input_tokens":1500,"output_tokens":320,"cache_read_input_tokens":900}
	}`))
	if claude == nil || claude.Model != "claude-sonnet-4-6" || claude.DurationMs != 2400 ||
		claude.InputTokens != 1500 || claude.OutputTokens != 320 || claude.CachedTokens != 900 || claude.Cumulative {
		t.Fatalf("unexpected claude telemetry: %+v", claude)
	}

	// Codex shape: model object {id} and token_usage with prompt/completion/cached_input tokens.
	codex := extractHookTelemetry([]byte(`{
		"hook_event_name":"Stop",
		"model":{"id":"gpt-5-codex"},
		"token_usage":{"prompt_tokens":800,"completion_tokens":200,"cached_input_tokens":400}
	}`))
	if codex == nil || codex.Model != "gpt-5-codex" || codex.InputTokens != 800 || codex.OutputTokens != 200 || codex.CachedTokens != 400 || codex.Cumulative {
		t.Fatalf("unexpected codex telemetry: %+v", codex)
	}

	// Antigravity shape: modelName, elapsedMs, usageMetadata.
	agy := extractHookTelemetry([]byte(`{
		"hookEventName":"Stop",
		"modelName":"gemini-2.5-pro",
		"elapsedMs":3100,
		"usageMetadata":{"promptTokenCount":1100,"candidatesTokenCount":450,"cachedContentTokenCount":600}
	}`))
	if agy == nil || agy.Model != "gemini-2.5-pro" || agy.DurationMs != 3100 ||
		agy.InputTokens != 1100 || agy.OutputTokens != 450 || agy.CachedTokens != 600 || agy.Cumulative {
		t.Fatalf("unexpected antigravity telemetry: %+v", agy)
	}

	// Cumulative fallback when incremental fields are absent.
	cum := extractHookTelemetry([]byte(`{
		"usage":{"total_input_tokens":5000,"total_output_tokens":1200,"total_cached_tokens":3000,"total_duration_ms":9000}
	}`))
	if cum == nil || !cum.Cumulative || cum.InputTokens != 5000 || cum.OutputTokens != 1200 || cum.CachedTokens != 3000 || cum.DurationMs != 9000 {
		t.Fatalf("unexpected cumulative telemetry: %+v", cum)
	}

	// Incremental preferred when both incremental and total_* fields exist.
	both := extractHookTelemetry([]byte(`{
		"usage":{"input_tokens":120,"output_tokens":30,"total_input_tokens":9999,"total_output_tokens":8888}
	}`))
	if both == nil || both.Cumulative || both.InputTokens != 120 || both.OutputTokens != 30 {
		t.Fatalf("expected incremental values preferred, got %+v", both)
	}

	// Negative counts clamped / ignored; secret strings in model rejected; prose-only payload ignored.
	negAndSecret := extractHookTelemetry([]byte(`{
		"model":"claude sk-secret1234567890",
		"prompt":"Please explain how to run tests with bearer xyz",
		"usage":{"input_tokens":-100,"output_tokens":50}
	}`))
	if negAndSecret == nil || negAndSecret.Model != "" || negAndSecret.InputTokens != 0 || negAndSecret.OutputTokens != 50 {
		t.Fatalf("expected secret model rejected and negative count clamped, got %+v", negAndSecret)
	}

	if proseOnly := extractHookTelemetry([]byte(`{"prompt":"secret text","tool_output":"stdout logs"}`)); proseOnly != nil {
		t.Fatalf("expected nil telemetry for prompt/prose-only payload, got %+v", proseOnly)
	}
}

func TestDaemonForwardsHookTelemetryModelAndRateLimitSafely(t *testing.T) {
	w := newWorld(t)

	// 1. SessionStart persists agent model.
	w.claude("one", "SessionStart", `,"model":"claude-sonnet-4-6"`)
	a := w.name("one")
	w.until("agent model persisted on join", func() bool {
		ag, err := w.st.GetAgent(context.Background(), a)
		return err == nil && ag.Model == "claude-sonnet-4-6"
	})

	// 2. Claim a task, emit incremental + cumulative hooks, and check attempt totals + deduplication.
	ctx := context.Background()
	tk, err := w.st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "Hook telemetry task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.StartTask(store.WithAgent(ctx, a), "TM", tk.Key, false, model.OwnerAgent, a); err != nil {
		t.Fatal(err)
	}

	w.claude("one", "Stop", `,"model":"claude-opus-4-6","duration_ms":1500,"usage":{"input_tokens":600,"output_tokens":150,"cache_read_input_tokens":200}`)
	w.until("incremental Stop telemetry recorded", func() bool {
		att, err := w.st.ListTaskAttempts(ctx, "TM", tk.Key)
		return err == nil && len(att) == 1 && att[0].Model == "claude-opus-4-6" &&
			att[0].DurationMs == 1500 && att[0].InputTokens == 600 && att[0].OutputTokens == 150 && att[0].CachedTokens == 200
	})

	// Cumulative counters deduplicate across consecutive calls.
	w.claude("one", "Stop", `,"usage":{"total_input_tokens":1000,"total_output_tokens":250,"total_cached_tokens":300,"total_duration_ms":2000}`)
	w.claude("one", "Stop", `,"usage":{"total_input_tokens":1250,"total_output_tokens":300,"total_cached_tokens":350,"total_duration_ms":2400}`)
	w.until("cumulative watermark delta recorded", func() bool {
		att, err := w.st.ListTaskAttempts(ctx, "TM", tk.Key)
		return err == nil && len(att) == 1 &&
			att[0].InputTokens == 1850 && att[0].OutputTokens == 450 && att[0].CachedTokens == 550 && att[0].DurationMs == 3900
	})

	// 3. Subagent hook does NOT overwrite parent model or parent attempt tokens.
	w.claude("one", "Stop", `,"agent_id":"helper","model":"claude-haiku-4-5","duration_ms":9999,"usage":{"input_tokens":50000,"output_tokens":9000}`)
	time.Sleep(150 * time.Millisecond)
	ag, err := w.st.GetAgent(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	attAfterSub, err := w.st.ListTaskAttempts(ctx, "TM", tk.Key)
	if err != nil || len(attAfterSub) != 1 {
		t.Fatalf("ListTaskAttempts: %v %+v", err, attAfterSub)
	}
	if ag.Model != "claude-opus-4-6" || attAfterSub[0].InputTokens != 1850 {
		t.Fatalf("subagent hook leaked into parent telemetry: agent.Model=%q attempt=%+v", ag.Model, attAfterSub[0])
	}

	// 4. StopFailure attaches rate_limited + model + usage in one TeamEvent without clobbering rate_limited.
	future := time.Now().UTC().Add(20 * time.Minute).Truncate(time.Second)
	w.claude("one", "StopFailure", `,"error":"rate_limit","error_details":"Rate limit reached until `+future.Format(time.RFC3339)+`","model":"claude-opus-4-6-fast","usage":{"input_tokens":100,"output_tokens":20}`)
	w.until("rate_limited and StopFailure telemetry both persisted", func() bool {
		ag, err := w.st.GetAgent(ctx, a)
		att, err2 := w.st.ListTaskAttempts(ctx, "TM", tk.Key)
		return err == nil && err2 == nil && len(att) == 1 &&
			ag.State == model.AgentRateLimited &&
			strings.Contains(ag.StatusNote, "rate_limit") &&
			ag.ResumeAt == future.Format(time.RFC3339) &&
			ag.Model == "claude-opus-4-6-fast" &&
			att[0].InputTokens == 1950 && att[0].OutputTokens == 470
	})
}
