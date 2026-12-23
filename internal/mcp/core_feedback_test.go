package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func newFeedbackTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "ptm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	st := store.NewLocal(conn)
	if _, err := st.CreateProject(context.Background(), store.CreateProjectInput{Key: "FBT", Name: "Feedback Test"}); err != nil {
		t.Fatal(err)
	}
	return NewServer(st, feedbackOptions()), st
}

func feedbackOptions() Options {
	return Options{ActorName: "tester", NoWorkingDirFallback: true, FeedbackProject: "PTM"}
}

// createReceiver makes the project that receives feedback.
func createReceiver(t *testing.T, st *store.Store) {
	t.Helper()
	if _, err := st.CreateProject(context.Background(), store.CreateProjectInput{Key: "PTM", Name: "ptm"}); err != nil {
		t.Fatal(err)
	}
}

// storedFeedback reads one report back.
func storedFeedback(t *testing.T, st *store.Store, id int64) (f model.NewFeedback) {
	t.Helper()
	var sessionContext string
	if err := st.DB().QueryRow(`SELECT author_role, author_name, client_name, client_version, project_key, category, tool, severity, summary, context
		FROM feedback WHERE id = ?`, id).Scan(&f.AuthorRole, &f.AuthorName, &f.ClientName, &f.ClientVersion, &f.ProjectKey,
		&f.Category, &f.Tool, &f.Severity, &f.Summary, &sessionContext); err != nil {
		t.Fatal(err)
	}
	f.Context = json.RawMessage(sessionContext)
	return f
}

func fbCall(t *testing.T, s *Server, name string, args map[string]any) (string, bool) {
	t.Helper()
	reply := call(t, s, "tools/call", map[string]any{"name": name, "arguments": args})
	var resp struct {
		Result CallToolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(reply), &resp); err != nil {
		t.Fatalf("decode %s: %v", reply, err)
	}
	if len(resp.Result.Content) == 0 {
		t.Fatalf("no content: %s", reply)
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

func TestFeedbackToolListedWithSchema(t *testing.T) {
	s, _ := newFeedbackTestServer(t)
	var found *Tool
	for _, tool := range s.AllTools() {
		if tool.Name == "ptm_feedback" {
			found = &tool
		}
	}
	if found == nil {
		t.Fatal("ptm_feedback not listed")
	}
	req, _ := found.InputSchema["required"].([]string)
	if strings.Join(req, ",") != "category,summary" {
		t.Fatalf("required = %v", req)
	}
}

func TestFeedbackToolStoresEntry(t *testing.T) {
	s, st := newFeedbackTestServer(t)
	text, isErr := fbCall(t, s, "ptm_feedback", map[string]any{
		"category": "efficiency", "summary": "ptm_show then ptm_start repeats the context",
		"tool": "context", "severity": "high", "suggestion": "drop the dossier from ptm_start when brief",
		"project": "FBT",
	})
	if isErr {
		t.Fatalf("error: %s", text)
	}
	if text != `{"feedback_id":1,"ok":true}` {
		t.Fatalf("reply should be short, got %s", text)
	}
	e := storedFeedback(t, st, 1)
	// "context" is a hidden alias of ptm_show; the entry names the listed tool.
	if e.Tool != "ptm_show" || e.ProjectKey != "FBT" || e.AuthorName != "tester" ||
		e.AuthorRole != "agent" || e.Severity != "high" || e.Category != "efficiency" {
		t.Fatalf("unexpected entry %+v", e)
	}
}

func TestFeedbackToolErrors(t *testing.T) {
	s, st := newFeedbackTestServer(t)
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"category": "rant", "summary": "x"}, "ergonomics, efficiency"},
		{map[string]any{"category": "docs"}, "summary is required"},
		{map[string]any{"category": "docs", "summary": "x", "tool": "ptm_nope"}, "ptm_next"},
		{map[string]any{"category": "docs", "summary": "x", "bogus": 1}, "unknown field"},
	}
	for _, c := range cases {
		text, isErr := fbCall(t, s, "ptm_feedback", c.args)
		if !isErr || !strings.Contains(text, "VALIDATION_ERROR") || !strings.Contains(text, c.want) {
			t.Errorf("%v: want VALIDATION_ERROR mentioning %q, got %s", c.args, c.want, text)
		}
	}
	// An unknown project is context only: dropped, not refused.
	text, isErr := fbCall(t, s, "ptm_feedback", map[string]any{"category": "docs", "summary": "x", "project": "NOPE"})
	if isErr {
		t.Fatalf("unknown project should not fail feedback: %s", text)
	}
	if e := storedFeedback(t, st, 1); e.ProjectKey != "" {
		t.Fatalf("got %+v", e)
	}
}

func TestFeedbackToolWhenDisabled(t *testing.T) {
	_, st := newFeedbackTestServer(t)
	s := NewServer(st, Options{NoWorkingDirFallback: true})
	text, isErr := fbCall(t, s, "ptm_feedback", map[string]any{"category": "docs", "summary": "x"})
	if !isErr || !strings.Contains(text, "not enabled") {
		t.Fatalf("got %s", text)
	}
}

func TestFeedbackCapturesSessionContext(t *testing.T) {
	s, st := newFeedbackTestServer(t)
	call(t, s, "initialize", map[string]any{"protocolVersion": "2025-06-18",
		"clientInfo": map[string]any{"name": "claude-code", "version": "9.9"}})
	fbCall(t, s, "ptm_next", map[string]any{"project": "FBT"})
	fbCall(t, s, "ptm_show", map[string]any{"project": "FBT", "task": "SECRET-TASK-TEXT"})
	if _, isErr := fbCall(t, s, "ptm_feedback", map[string]any{"category": "error_message", "summary": "show error unclear"}); isErr {
		t.Fatal("feedback failed")
	}
	e := storedFeedback(t, st, 1)
	if e.ClientName != "claude-code" || e.ClientVersion != "9.9" {
		t.Fatalf("client not captured: %+v", e)
	}
	ctxText := string(e.Context)
	for _, want := range []string{`"tool":"ptm_next"`, `"ok":true`, `"tool":"ptm_show"`, `"error_code":"NOT_FOUND"`, `"protocol_version":"2025-06-18"`, `"reply_bytes"`} {
		if !strings.Contains(ctxText, want) {
			t.Errorf("context lacks %s: %s", want, ctxText)
		}
	}
	if strings.Contains(ctxText, "SECRET-TASK-TEXT") || strings.Contains(ctxText, "FBT") {
		t.Fatalf("context must not record arguments: %s", ctxText)
	}

	// include_context:false stores neither the client nor the calls.
	if _, isErr := fbCall(t, s, "ptm_feedback", map[string]any{"category": "docs", "summary": "private", "include_context": false}); isErr {
		t.Fatal("feedback failed")
	}
	e = storedFeedback(t, st, 2)
	if string(e.Context) != "{}" || e.ClientName != "" {
		t.Fatalf("include_context false still captured: %+v", e)
	}
}

func TestFeedbackSessionsDoNotShareContext(t *testing.T) {
	s1, st := newFeedbackTestServer(t)
	call(t, s1, "initialize", map[string]any{"clientInfo": map[string]any{"name": "first"}})
	fbCall(t, s1, "ptm_next", map[string]any{"project": "FBT"})
	s2 := NewServer(st, feedbackOptions())
	fbCall(t, s2, "ptm_feedback", map[string]any{"category": "docs", "summary": "from s2"})
	e := storedFeedback(t, st, 1)
	if e.ClientName != "" || strings.Contains(string(e.Context), "ptm_next") {
		t.Fatalf("second session saw the first one's context: %+v", e)
	}
}

func TestFeedbackDuplicatesAndRateLimits(t *testing.T) {
	s, st := newFeedbackTestServer(t)
	args := map[string]any{"category": "efficiency", "summary": "same thing", "tool": "ptm_next"}
	fbCall(t, s, "ptm_feedback", args)
	text, isErr := fbCall(t, s, "ptm_feedback", args)
	if isErr || !strings.Contains(text, `"duplicate":true`) || !strings.Contains(text, `"count":2`) || !strings.Contains(text, `"feedback_id":1`) {
		t.Fatalf("duplicate reply: %s", text)
	}
	for i := 2; i < maxFeedbackPerSession; i++ {
		if text, isErr := fbCall(t, s, "ptm_feedback", map[string]any{"category": "docs", "summary": "n" + string(rune('a'+i))}); isErr {
			t.Fatalf("call %d refused early: %s", i, text)
		}
	}
	text, isErr = fbCall(t, s, "ptm_feedback", map[string]any{"category": "docs", "summary": "one too many"})
	if !isErr || !strings.Contains(text, "RATE_LIMITED") || !strings.Contains(text, "recorded") {
		t.Fatalf("session limit: %s", text)
	}

	// The daily per-user limit holds across sessions (the stateless HTTP transport).
	for i := 0; i < maxFeedbackPerUserPerDay; i++ {
		if _, _, err := st.AddFeedback(context.Background(), "", model.NewFeedback{Category: "other", Summary: "bulk " + strings.Repeat("x", i+1)}); err != nil {
			t.Fatal(err)
		}
	}
	fresh := NewServer(st, feedbackOptions())
	text, isErr = fbCall(t, fresh, "ptm_feedback", map[string]any{"category": "docs", "summary": "new session"})
	if !isErr || !strings.Contains(text, "RATE_LIMITED") || !strings.Contains(text, "24 hours") {
		t.Fatalf("daily limit: %s", text)
	}
}

// allText returns every content block of a tools/call reply.
func allText(t *testing.T, s *Server, name string, args map[string]any) string {
	t.Helper()
	reply := call(t, s, "tools/call", map[string]any{"name": name, "arguments": args})
	var resp struct {
		Result CallToolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(reply), &resp); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, c := range resp.Result.Content {
		b.WriteString(c.Text + "\n")
	}
	return b.String()
}

func TestFeedbackErrorNudgeOncePerTool(t *testing.T) {
	s, _ := newFeedbackTestServer(t)
	bad := map[string]any{"project": "FBT", "bogus": true}
	if out := allText(t, s, "ptm_add", bad); strings.Contains(out, "ptm_feedback") {
		t.Fatalf("nudged after one error: %s", out)
	}
	out := allText(t, s, "ptm_add", bad)
	if !strings.Contains(out, "ptm_feedback") || !strings.Contains(out, `tool: "ptm_add"`) {
		t.Fatalf("no nudge after the second error: %s", out)
	}
	if out := allText(t, s, "ptm_add", bad); strings.Contains(out, "ptm_feedback") {
		t.Fatalf("nudged twice for one tool: %s", out)
	}
	// A legacy alias counts against the tool that replaced it.
	allText(t, s, "ptm_batch_add", bad)
	if out := allText(t, s, "ptm_find", map[string]any{"bogus": 1}); strings.Contains(out, "ptm_feedback") {
		t.Fatalf("other tool nudged after one error: %s", out)
	}
	// Not-found errors are not friction with ptm itself.
	for i := 0; i < 3; i++ {
		if out := allText(t, s, "ptm_show", map[string]any{"project": "FBT", "task": "FBT-999"}); strings.Contains(out, "ptm_feedback") {
			t.Fatalf("nudged on NOT_FOUND: %s", out)
		}
	}
}

func TestFeedbackEndOfSessionAsk(t *testing.T) {
	s, st := newFeedbackTestServer(t)
	for _, title := range []string{"one", "two"} {
		allText(t, s, "ptm_add", map[string]any{"project": "FBT", "title": title})
	}
	allText(t, s, "ptm_team", map[string]any{"project": "FBT", "action": "join", "name": "cedar"})
	allText(t, s, "ptm_start", map[string]any{"project": "FBT", "task": "FBT-1", "agent": "cedar"})
	allText(t, s, "ptm_start", map[string]any{"project": "FBT", "task": "FBT-2", "agent": "cedar"})
	// FBT-2 is still in progress: not the end yet.
	if out := allText(t, s, "ptm_done", map[string]any{"task": "FBT-1", "resolution": "done", "agent": "cedar"}); strings.Contains(out, "ptm_feedback") {
		t.Fatalf("asked while work is in progress: %s", out)
	}
	out := allText(t, s, "ptm_done", map[string]any{"task": "FBT-2", "resolution": "done", "agent": "cedar"})
	if !strings.Contains(out, "once per session") {
		t.Fatalf("no end-of-session ask: %s", out)
	}
	if out := allText(t, s, "ptm_done", map[string]any{"project": "FBT", "title": "log", "resolution": "r"}); strings.Contains(out, "ptm_feedback") {
		t.Fatalf("asked twice: %s", out)
	}

	// Short sessions, sessions that already sent feedback, and servers without feedback are not asked.
	short := NewServer(st, feedbackOptions())
	if out := allText(t, short, "ptm_done", map[string]any{"project": "FBT", "title": "quick", "resolution": "r"}); strings.Contains(out, "ptm_feedback") {
		t.Fatalf("one-shot session asked: %s", out)
	}
	sent := NewServer(st, feedbackOptions())
	allText(t, sent, "ptm_feedback", map[string]any{"category": "praise", "summary": "nice"})
	for i := 0; i < 5; i++ {
		allText(t, sent, "ptm_next", map[string]any{"project": "FBT"})
	}
	if out := allText(t, sent, "ptm_done", map[string]any{"project": "FBT", "title": "after", "resolution": "r"}); strings.Contains(out, "once per session") {
		t.Fatalf("asked after feedback was sent: %s", out)
	}
	off := NewServer(st, Options{NoWorkingDirFallback: true})
	for i := 0; i < 5; i++ {
		allText(t, off, "ptm_next", map[string]any{"project": "FBT"})
	}
	if out := allText(t, off, "ptm_done", map[string]any{"project": "FBT", "title": "off", "resolution": "r"}); strings.Contains(out, "ptm_feedback") {
		t.Fatalf("asked with feedback disabled: %s", out)
	}
}

// With a receiving project, a report is a task there that is not work until the user accepts it.
func TestFeedbackBecomesATaskTheUserReviews(t *testing.T) {
	s, st := newFeedbackTestServer(t)
	createReceiver(t, st)
	report := func(summary string) {
		t.Helper()
		if text, isErr := fbCall(t, s, "ptm_feedback", map[string]any{"category": "bug", "summary": summary, "project": "FBT"}); isErr {
			t.Fatal(text)
		}
	}
	text, isErr := fbCall(t, s, "ptm_feedback", map[string]any{"category": "bug", "summary": "find loses rows", "project": "FBT"})
	if isErr || !strings.Contains(text, `"task":"PTM-1"`) {
		t.Fatalf("reply: %s", text)
	}
	report("second")

	// ptm_next says how many wait and offers none of them as work.
	next, _ := fbCall(t, s, "ptm_next", map[string]any{"project": "PTM"})
	if !strings.Contains(next, `"in_review":2`) || strings.Contains(next, "find loses rows") {
		t.Fatalf("ptm_next: %s", next)
	}
	for _, compact := range []bool{true, false} {
		found, isErr := fbCall(t, s, "ptm_find", map[string]any{"project": "PTM", "status": "in_review", "compact": compact})
		if isErr || !strings.Contains(found, "PTM-1") || !strings.Contains(found, "PTM-2") || !strings.Contains(found, "in_review") {
			t.Fatalf("ptm_find: %s", found)
		}
	}
	for _, detail := range []string{"brief", "compact", "full"} {
		shown, isErr := fbCall(t, s, "ptm_show", map[string]any{"task": "PTM-1", "detail": detail})
		if isErr || !strings.Contains(shown, "in_review") || strings.Contains(shown, "why_blocked") {
			t.Fatalf("ptm_show %s: %s", detail, shown)
		}
	}

	// An agent may not review alone, and a review says which way it went.
	refused := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"task": "PTM-1", "approve": true}, "by_user"},
		{map[string]any{"task": "PTM-1", "by_user": true, "resolution": "yes"}, "approve"},
		{map[string]any{"task": "PTM-1", "by_user": true, "approve": false}, "reason"},
	}
	for _, c := range refused {
		if text, isErr := fbCall(t, s, "ptm_resolve", c.args); !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%v: want an error about %q, got %s", c.args, c.want, text)
		}
	}
	if text, isErr := fbCall(t, s, "ptm_resolve", map[string]any{"task": "PTM-1", "approve": true, "by_user": true}); isErr {
		t.Fatal(text)
	}
	if text, isErr := fbCall(t, s, "ptm_resolve", map[string]any{"task": "PTM-2", "approve": false, "by_user": true, "resolution": "by design"}); isErr {
		t.Fatal(text)
	}
	next, _ = fbCall(t, s, "ptm_next", map[string]any{"project": "PTM"})
	if !strings.Contains(next, "find loses rows") || strings.Contains(next, `"in_review"`) || strings.Contains(next, "second") {
		t.Fatalf("ptm_next after the review: %s", next)
	}
	if shown, _ := fbCall(t, s, "ptm_show", map[string]any{"task": "PTM-2"}); !strings.Contains(shown, "by design") || !strings.Contains(shown, "cancelled") {
		t.Fatalf("rejected task: %s", shown)
	}
	// approve belongs to a review only.
	if text, isErr := fbCall(t, s, "ptm_resolve", map[string]any{"task": "PTM-1", "approve": true, "by_user": true, "resolution": "x"}); !isErr || !strings.Contains(text, "not waiting for review") {
		t.Fatalf("second review: %s", text)
	}
}
