package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"ptm/internal/model"
)

func workerFor(t *testing.T, full *Server, key, agent string) *Server {
	t.Helper()
	return NewServer(full.store, Options{ActorRole: model.OwnerAgent, WorkerTask: key, WorkerAgent: agent})
}

func request(t *testing.T, srv *Server, method string) (map[string]any, *jsonRPCError) {
	t.Helper()
	resp := srv.processLine(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"`+method+`"}`))
	if resp.Error != nil {
		return nil, resp.Error
	}
	b, _ := json.Marshal(resp.Result)
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out, nil
}

func taskNow(t *testing.T, srv *Server, key string) model.TaskDetail {
	t.Helper()
	d, err := srv.store.GetTask(context.Background(), "FB", key)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func comments(d model.TaskDetail) string {
	var b strings.Builder
	for _, c := range d.Comments {
		b.WriteString(c.Body + "\n")
	}
	return b.String()
}

func TestWorkerToolsList(t *testing.T) {
	full, _ := feedbackServer(t)
	task := addTask(t, full, map[string]any{"title": "Leaf"})
	w := workerFor(t, full, task.Key, "cedar")

	init, rpcErr := request(t, w, "initialize")
	if rpcErr != nil {
		t.Fatalf("initialize: %+v", rpcErr)
	}
	list, _ := request(t, w, "tools/list")
	var names []string
	for _, tool := range list["tools"].([]any) {
		names = append(names, tool.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "ptm_task,ptm_finish" {
		t.Fatalf("tools = %v", names)
	}
	b, _ := json.Marshal(list)
	if n := len(b) + len(init["instructions"].(string)); n >= 2048 {
		t.Fatalf("worker instructions plus tool list are %d bytes, want < 2048", n)
	}
	for _, name := range []string{"ptm_next", "ptm_start", "ptm_context"} {
		env, _ := callTool(t, w, 1, name, map[string]any{})
		if env.Error == nil || !strings.Contains(env.Error.Message, "unknown tool") {
			t.Errorf("%s should be unknown, got %+v", name, env.Error)
		}
	}
	for method, field := range map[string]string{"resources/list": "resources", "prompts/list": "prompts"} {
		res, _ := request(t, w, method)
		if got := res[field].([]any); len(got) != 0 {
			t.Errorf("%s = %v, want empty", method, got)
		}
	}
	if _, rpcErr := request(t, w, "resources/read"); rpcErr == nil {
		t.Error("resources/read should be refused")
	}
}

func TestWorkerUnknownTask(t *testing.T) {
	full, _ := feedbackServer(t)
	w := workerFor(t, full, "FB-999", "cedar")
	for _, method := range []string{"initialize", "tools/list"} {
		if _, rpcErr := request(t, w, method); rpcErr == nil {
			t.Errorf("%s with an unknown task should fail", method)
		}
	}
}

func TestWorkerTask(t *testing.T) {
	full, _ := feedbackServer(t)
	task := addTask(t, full, map[string]any{"title": "Leaf", "description": "leaf-desc"})
	w := workerFor(t, full, task.Key, "")
	for range 2 {
		if got := rawTool(t, w, "ptm_task", map[string]any{}); !strings.Contains(got, "leaf-desc") || strings.HasPrefix(got, `"`) {
			t.Fatalf("want a plain-text packet, got %s", got)
		}
	}
	if d := taskNow(t, full, task.Key); d.Task.Status != model.StatusInProgress || d.Task.ClaimedBy == "" {
		t.Fatalf("not claimed: %+v", d.Task)
	}

	other := addTask(t, full, map[string]any{"title": "Held"})
	mustToolJSON(t, full, "ptm_team", map[string]any{"project": "FB", "action": "join", "name": "red"}, nil)
	mustToolJSON(t, full, "ptm_start", map[string]any{"project": "FB", "task": other.Key, "agent": "red"}, nil)
	thief := workerFor(t, full, other.Key, "cedar")
	expectToolAppError(t, thief, "ptm_task", map[string]any{}, model.ErrCodeConflict)
	expectToolAppError(t, thief, "ptm_finish", map[string]any{"outcome": "done", "report": "x"}, model.ErrCodeConflict)
	if d := taskNow(t, full, other.Key); d.Task.ClaimedBy != "red" || d.Task.Status != model.StatusInProgress {
		t.Fatalf("other agent's task changed: %+v", d.Task)
	}

	user := addTask(t, full, map[string]any{"title": "Yours", "owner_role": "user"})
	expectToolAppError(t, workerFor(t, full, user.Key, "cedar"), "ptm_task", map[string]any{}, model.ErrCodeGuardrailUserTask)
}

func TestWorkerFinish(t *testing.T) {
	full, _ := feedbackServer(t)
	start := func(title string, dispatched bool) (*Server, string) {
		task := addTask(t, full, map[string]any{"title": title})
		w := workerFor(t, full, task.Key, "cedar")
		rawTool(t, w, "ptm_task", map[string]any{})
		if dispatched {
			if _, err := full.store.CreateDispatchRun(context.Background(), model.NewDispatchRun{ProjectKey: "FB", TaskKey: task.Key, AgentName: "cedar", Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"}); err != nil {
				t.Fatal(err)
			}
		}
		return w, task.Key
	}
	done := map[string]any{"outcome": "done", "report": "report-text"}
	secret := "sk-" + strings.Repeat("a", 36)
	escalate := map[string]any{"outcome": "escalate", "report": "too-hard", "evidence": "go test failed " + secret + " " + strings.Repeat("x", 10000)}

	w, key := start("done direct", false)
	mustToolJSON(t, w, "ptm_finish", done, nil)
	if d := taskNow(t, full, key); d.Task.Status != model.StatusDone || d.Task.Resolution != "report-text" {
		t.Fatalf("done without a run: %+v", d.Task)
	}
	expectToolAppError(t, w, "ptm_finish", done, model.ErrCodeConflict)

	w, key = start("done dispatched", true)
	mustToolJSON(t, w, "ptm_finish", done, nil)
	mustToolJSON(t, w, "ptm_finish", map[string]any{"outcome": "done", "report": "fixed-verify"}, nil)
	if d := taskNow(t, full, key); d.Task.Status != model.StatusInProgress || d.Task.ClaimedBy != "cedar" ||
		!strings.Contains(comments(d), "report-text") || !strings.Contains(comments(d), "fixed-verify") {
		t.Fatalf("done with a run: %+v %s", d.Task, comments(d))
	}

	for _, dispatched := range []bool{false, true} {
		w, key = start("escalate", dispatched)
		mustToolJSON(t, w, "ptm_finish", escalate, nil)
		d := taskNow(t, full, key)
		want := model.StatusTodo
		if dispatched {
			want = model.StatusInProgress
		}
		c := comments(d)
		if d.Task.Status != want || !strings.Contains(c, "too-hard") || !strings.Contains(c, "go test failed") {
			t.Fatalf("escalate (dispatched=%v): %+v %s", dispatched, d.Task, c)
		}
		if strings.Contains(c, secret) || len(c) > 4300 {
			t.Fatalf("evidence must be redacted and clipped, %d bytes", len(c))
		}
		sum, err := full.store.GetTaskTelemetrySummary(context.Background(), "FB", key)
		if err != nil || sum == nil || sum.EscalationCount != 1 {
			t.Fatalf("escalation telemetry: %+v %v", sum, err)
		}
	}
}
