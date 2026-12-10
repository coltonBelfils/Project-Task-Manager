package mcp

import (
	"context"
	"strings"
	"testing"

	"ptm/internal/model"
)

func escalationSetup(t *testing.T) (*Server, string, string) {
	t.Helper()
	srv, _ := feedbackServer(t)
	task := addTask(t, srv, map[string]any{"title": "Looked easy", "difficulty": "easy"})
	var started struct {
		Agent string `json:"agent"`
	}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": task.Key}, &started)
	return srv, task.Key, started.Agent
}

func escalationCount(t *testing.T, srv *Server, key string) int {
	t.Helper()
	sum, err := srv.store.GetTaskTelemetrySummary(context.Background(), "FB", key)
	if err != nil || sum == nil {
		t.Fatalf("telemetry: %+v %v", sum, err)
	}
	return sum.EscalationCount
}

func TestUpdateEscalateReleasesWithEvidenceAndHarderDifficulty(t *testing.T) {
	srv, key, agent := escalationSetup(t)
	secret := "sk-" + strings.Repeat("a", 36)
	var r writeReply
	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"project": "FB", "task": key, "agent": agent, "action": "escalate", "reason": "race I cannot explain", "difficulty": "hard",
		"evidence": map[string]any{
			"command": "go test ./internal/store",
			"output":  "FAIL TestX " + secret + " " + strings.Repeat("x", 10000),
			"files":   []string{"internal/db/schema.go"},
		},
	}, &r)
	if r.Status != model.StatusTodo {
		t.Fatalf("escalate: %+v", r)
	}
	d := taskNow(t, srv, key)
	if d.Task.Status != model.StatusTodo || d.Task.ClaimedBy != "" || d.Task.Difficulty != model.DifficultyHard {
		t.Fatalf("after escalate: %+v", d.Task)
	}
	c := comments(d)
	for _, want := range []string{"race I cannot explain", "easy -> hard", "go test ./internal/store", "FAIL TestX", "internal/db/schema.go"} {
		if !strings.Contains(c, want) {
			t.Fatalf("comment misses %q: %s", want, c)
		}
	}
	if strings.Contains(c, secret) || len(c) > 5000 {
		t.Fatalf("evidence must be redacted and clipped, %d bytes", len(c))
	}
	if n := escalationCount(t, srv, key); n != 1 {
		t.Fatalf("escalation count: %d", n)
	}
	attempts, err := srv.store.ListTaskAttempts(context.Background(), "FB", key)
	if err != nil || len(attempts) != 1 || attempts[0].Outcome != model.AttemptEscalated ||
		attempts[0].EscalationReason != "race I cannot explain" || attempts[0].TaskDifficulty != model.DifficultyEasy {
		t.Fatalf("the attempt records what was tried: %+v %v", attempts, err)
	}
	msgs, err := srv.store.TeamMessages(context.Background(), "FB", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range msgs {
		found = found || (m.Kind == "event" && m.TaskKey == key && m.To == "" && strings.Contains(m.Body, "escalated"))
	}
	if !found {
		t.Fatalf("no team event: %+v", msgs)
	}
}

func TestUpdateEscalateKeepsTheClaimOfADispatchedRun(t *testing.T) {
	srv, key, agent := escalationSetup(t)
	if _, err := srv.store.CreateDispatchRun(context.Background(), model.NewDispatchRun{ProjectKey: "FB", TaskKey: key, AgentName: agent, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"}); err != nil {
		t.Fatal(err)
	}
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": key, "agent": agent, "action": "escalate", "reason": "stuck"}, nil)
	d := taskNow(t, srv, key)
	if d.Task.Status != model.StatusInProgress || d.Task.ClaimedBy != agent || d.Task.Difficulty != model.DifficultyEasy {
		t.Fatalf("dispatched escalate: %+v", d.Task)
	}
	if n := escalationCount(t, srv, key); n != 1 {
		t.Fatalf("escalation count: %d", n)
	}
}

func TestUpdateEscalateRefusals(t *testing.T) {
	srv, key, agent := escalationSetup(t)
	args := func(extra map[string]any) map[string]any {
		m := map[string]any{"project": "FB", "task": key, "agent": agent}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	expectToolAppError(t, srv, "ptm_update", args(map[string]any{"action": "escalate"}), model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_update", args(map[string]any{"action": "escalate", "reason": "r", "difficulty": "trivial"}), model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_update", args(map[string]any{"action": "release", "evidence": map[string]any{"output": "x"}}), model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_update", args(map[string]any{"action": "escalate", "reason": "r", "agent": "someone-else"}), model.ErrCodeNotFound)
	if d := taskNow(t, srv, key); d.Task.Status != model.StatusInProgress {
		t.Fatalf("refused calls must change nothing: %+v", d.Task)
	}
	todo := addTask(t, srv, map[string]any{"title": "Not started"})
	expectToolAppError(t, srv, "ptm_update", map[string]any{"project": "FB", "task": todo.Key, "action": "escalate", "reason": "r"}, model.ErrCodeValidation)
}
