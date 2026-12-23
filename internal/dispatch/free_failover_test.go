package dispatch_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// freeMachine gives the env's machine ptm-link's OpenAI-compatible adapter with keys for the
// named free providers, next to T3. With noT3 it has only the free adapter.
func (e *env) freeMachine(noT3 bool, providers ...string) {
	e.t.Helper()
	var offers []map[string]string
	for _, p := range providers {
		offers = append(offers, map[string]string{"provider": p})
	}
	adapters := []map[string]any{{"adapter": "openai_compat", "available": true, "supports_launch": true, "cancel_mode": "hard_kill", "providers": offers}}
	if !noT3 {
		adapters = append(adapters, map[string]any{"adapter": "t3", "available": true, "supports_launch": true, "cancel_mode": "soft_hook_stop",
			"providers": []map[string]string{{"provider": "claude"}, {"provider": "antigravity"}}})
	}
	raw, _ := json.Marshal(adapters)
	if _, err := e.st.UpsertMachineCapabilities(e.ctx, model.MachineCapabilities{Machine: "mac", MaxConcurrency: 4, DispatchEnabled: true,
		Adapters: raw, Repos: json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"}]`)}); err != nil {
		e.t.Fatal(err)
	}
}

// smallTask is a worker-ready task, so easy and trivial ones stay in bands 2 and 1.
func (e *env) smallTask(title string, difficulty model.Difficulty) model.Task {
	e.t.Helper()
	tk, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: title, Difficulty: difficulty,
		Description: "Change a.go so the thing works.", AcceptanceCriteria: "go test ./... passes for the thing",
		VerifyCmds: []string{"go test ./..."}, FileRefs: []string{strings.ReplaceAll(strings.ToLower(title), " ", "_") + ".go"}})
	if err != nil {
		e.t.Fatal(err)
	}
	return tk
}

func (e *env) limited(r model.DispatchRun, note, resumeAt string) model.DispatchRun {
	e.t.Helper()
	out, err := e.o.RateLimited(e.ctx, r.ID, note, resumeAt)
	if err != nil {
		e.t.Fatalf("rate limited run %d: %v", r.ID, err)
	}
	return out
}

func (e *env) health() map[string]model.ProviderHealth {
	e.t.Helper()
	hs, err := e.st.ListProviderHealth(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]model.ProviderHealth{}
	for _, h := range hs {
		out[h.Provider] = h
	}
	return out
}

func isFree(r model.DispatchRun) bool {
	return r.Adapter == "openai_compat" && r.Provider != "claude" && r.Provider != "antigravity"
}

func TestFreeRotationOn429StaysInBand(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(false, "nvidia", "zai")
	tk := e.smallTask("Free work", model.DifficultyEasy) // band 2: nvidia glm-5.3-flash, zai glm-4.7-flash, then paid
	first := e.dispatch(tk.Key)
	if !isFree(first) || first.Band != 2 || first.State != model.RunRunning || first.ApprovalTaskKey != "" {
		t.Fatalf("free first: %+v", first)
	}
	second := e.limited(first, "rate_limit (HTTP 429): slow down", "")
	if !isFree(second) || second.Provider == first.Provider || second.Move != model.MoveFailover || second.Band != 2 {
		t.Fatalf("free-to-free rotation: %+v (from %s)", second, first.Provider)
	}
	if h := e.health()[model.QuotaPool(first.Provider, first.Model)]; h.State != model.ProviderRateLimited {
		t.Fatalf("first pool not cooled: %+v", e.health())
	}
	third := e.limited(second, "rate_limit (HTTP 429)", "")
	if isFree(third) || third.Band != 2 || third.Move != model.MoveFailover {
		t.Fatalf("paid in the same band after the free pools: %+v", third)
	}
	// Each switch, free-to-free included, counts against max_failovers.
	switches := 0
	for _, r := range e.runs(tk.Key) {
		if r.Move == model.MoveFailover {
			switches++
		}
	}
	if switches != 2 {
		t.Fatalf("failovers counted: %d", switches)
	}
}

func TestTrainingFreeProfileExcludedOnFailover(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{AllowTrainingFreeTiers: ptr(false)})
	e.freeMachine(false, "gemini", "nvidia")
	tk := e.smallTask("Private work", model.DifficultyEasy) // band 2: gemini flash-lite trains on data
	first := e.dispatch(tk.Key)
	if first.Provider != "nvidia" {
		t.Fatalf("first: %+v", first)
	}
	next := e.limited(first, "rate_limit (HTTP 429)", "")
	if next.Provider == "gemini" || isFree(next) {
		t.Fatalf("failover reached a training profile: %+v", next)
	}
}

func TestAllFreePoolsCooledPausesAtEarliestResume(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia", "zai") // no T3: only the free pools can run band 2
	tk := e.smallTask("Free only", model.DifficultyEasy)
	first := e.dispatch(tk.Key)
	soon, later := e.now.Add(time.Hour).Format(time.RFC3339), e.now.Add(3*time.Hour).Format(time.RFC3339)
	second := e.limited(first, "429", later)
	if !isFree(second) || second.Provider == first.Provider {
		t.Fatalf("second: %+v", second)
	}
	paused := e.limited(second, "429", soon)
	if paused.ID != second.ID || paused.State != model.RunPausedRateLimit || !strings.Contains(paused.StatusNote, soon[:16]) {
		t.Fatalf("paused at the earliest resume (%s): %+v", soon, paused)
	}
	if paused.Band != 2 {
		t.Fatalf("quota must not raise the band: %+v", paused)
	}
}

func TestTooLargeFailsOverWithoutCooling(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(false, "groq", "nvidia")
	tk := e.smallTask("Tiny", model.DifficultyTrivial) // band 1: groq gpt-oss-20b, nvidia nemotron, then haiku
	var r model.DispatchRun
	for r = e.dispatch(tk.Key); r.Provider != "groq"; {
		r = e.limited(r, "rate_limit (HTTP 429)", "") // move off anything ahead of groq
		if r.State != model.RunRunning {
			t.Fatalf("never reached groq: %+v", r)
		}
	}
	before := len(e.health())
	next := e.limited(r, "request_too_large (HTTP 413): Request too large for model: Limit 8000, Requested 9500", "")
	if next.Provider == "groq" || next.Move != model.MoveFailover || next.State != model.RunRunning {
		t.Fatalf("413 failover: %+v", next)
	}
	if len(e.health()) != before {
		t.Fatalf("413 cooled a pool: %+v", e.health())
	}
	if old, _ := e.st.GetDispatchRun(e.ctx, r.ID); old.ErrorCode != dispatch.ErrCodeTooLarge {
		t.Fatalf("too-large run: %+v", old)
	}
}

func TestDailyLimitCoolsUntilReset(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(false, "gemini", "groq")
	tk := e.smallTask("Daily", model.DifficultyEasy) // band 2: gemini flash-lite (resets midnight Pacific)
	first := e.dispatch(tk.Key)
	if first.Provider != "gemini" {
		t.Fatalf("first: %+v", first)
	}
	e.limited(first, "quota_exceeded (HTTP 429): requests per day", "")
	want := model.QuotaEnvelope{Reset: model.QuotaResetPacific}.NextReset(e.now)
	h := e.health()["gemini"]
	if got, _ := time.Parse(time.RFC3339Nano, h.CooldownUntil); !got.Equal(want) {
		t.Fatalf("gemini cooldown until %s, want the Pacific reset %s", h.CooldownUntil, want)
	}

	// Groq resets at midnight UTC and cools only that model.
	tk2 := e.smallTask("Daily groq", model.DifficultyTrivial)
	r := e.dispatch(tk2.Key)
	for r.Provider != "groq" && r.State == model.RunRunning {
		r = e.limited(r, "429", "")
	}
	e.limited(r, "rate_limit (HTTP 429): tokens per day (TPD) exceeded", "")
	want = model.QuotaEnvelope{}.NextReset(e.now)
	if got, _ := time.Parse(time.RFC3339Nano, e.health()["groq:openai/gpt-oss-20b"].CooldownUntil); !got.Equal(want) {
		t.Fatalf("groq cooldown: %+v, want %s", e.health(), want)
	}
	if _, ok := e.health()["groq"]; ok {
		t.Fatal("a per-model limit cooled the whole provider")
	}
	// A per-minute limit with no hint keeps the short default.
	if dispatch.IsDailyLimitError("rate_limit (HTTP 429)") {
		t.Fatal("per-minute limit treated as daily")
	}
	tk3 := e.smallTask("Per minute", model.DifficultyEasy)
	r = e.dispatch(tk3.Key)
	pool := model.QuotaPool(r.Provider, r.Model)
	e.limited(r, "rate_limit (HTTP 429)", "")
	if got, _ := time.Parse(time.RFC3339Nano, e.health()[pool].CooldownUntil); time.Until(got) > store.DefaultProviderCooldown+time.Minute {
		t.Fatalf("per-minute cooldown %s on %s", e.health()[pool].CooldownUntil, pool)
	}
}

func TestTPMPreflightSkipsGroqForALargePacket(t *testing.T) {
	e := newEnv(t)
	e.o.Dossier = func(_ context.Context, _, task string) (model.ContextDossier, error) {
		return packetFor(task, strings.Repeat("x", 40000)), nil // ~10K tokens
	}
	e.freeMachine(true, "groq", "nvidia")
	tk := e.smallTask("Big packet", model.DifficultyTrivial)
	r := e.dispatch(tk.Key)
	if r.Provider == "groq" || r.Move != "" || r.State != model.RunRunning {
		t.Fatalf("large packet: %+v", r)
	}
	if len(e.health()) != 0 {
		t.Fatalf("a pre-flight skip cooled a pool: %+v", e.health())
	}
}

// The PTM-413 drill: a T3 run rate-limited into a free API run, which goes on in the T3-made
// worktree in place. Its merge must still remove that worktree, though the merging run is not T3.
func TestFreeFailoverFromT3RemovesTheT3Worktree(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(false, "nvidia", "zai")
	tk := e.smallTask("Mixed work", model.DifficultyEasy)
	first, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key,
		Target: dispatch.Target{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"}})
	if err != nil {
		t.Fatal(err)
	}
	if first.Adapter != "t3" || first.WorktreePath != "/t3wt/"+first.TaskBranch {
		t.Fatalf("T3 first: %+v", first)
	}
	next := e.limited(first, "rate_limit (HTTP 429)", "")
	if !isFree(next) || next.WorktreePath != first.WorktreePath || next.TaskBranch != first.TaskBranch {
		t.Fatalf("free failover in place: %+v", next)
	}
	if done := e.finished(next, model.WorkerReport{Summary: "done"}); done.State != model.RunSucceeded {
		t.Fatalf("finish: %+v", done)
	}
	var mp model.GitMergePayload
	for _, c := range e.link.cmds {
		if c.Kind == model.LinkCmdGitMerge {
			_ = json.Unmarshal(c.Payload, &mp)
		}
	}
	if mp.WorktreeDir != first.WorktreePath || !mp.RemoveUnmanaged || len(e.link.tornDown) != 0 {
		t.Fatalf("merge payload %+v, torn down %v", mp, e.link.tornDown)
	}
}
