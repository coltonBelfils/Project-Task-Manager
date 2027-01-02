package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"ptm/docs"
	"ptm/internal/db/dbtest"
	"ptm/internal/model"
	"ptm/internal/store"
)

// compactPage decodes the paged compact list replies of ptm_list, ptm_ready and ptm_search.
type compactPage struct {
	Tasks     []model.CompactTask `json:"tasks"`
	Total     int                 `json:"total"`
	Returned  int                 `json:"returned"`
	Truncated bool                `json:"truncated"`
}

func newTestStore(t testing.TB) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "mcp.db")
	conn := dbtest.Open(t, dbPath)
	return store.NewLocal(conn)
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *jsonRPCError   `json:"error"`
}

func runMessages(t *testing.T, srv *Server, lines ...string) []rpcEnvelope {
	t.Helper()
	input := strings.Join(lines, "\n") + "\n"
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	rawLines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if strings.TrimSpace(out.String()) == "" {
		return nil
	}
	var resps []rpcEnvelope
	for _, l := range rawLines {
		var env rpcEnvelope
		if err := json.Unmarshal([]byte(l), &env); err != nil {
			t.Fatalf("invalid compact JSON response line %q: %v", l, err)
		}
		resps = append(resps, env)
	}
	return resps
}

func callTool(t *testing.T, srv *Server, id any, name string, args any) (rpcEnvelope, CallToolResult) {
	t.Helper()
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	resps := runMessages(t, srv, string(b))
	if len(resps) != 1 {
		t.Fatalf("expected 1 response for %s, got %d", name, len(resps))
	}
	if resps[0].Error != nil {
		return resps[0], CallToolResult{}
	}
	var ctr CallToolResult
	if err := json.Unmarshal(resps[0].Result, &ctr); err != nil {
		t.Fatalf("unmarshal CallToolResult for %s: %v", name, err)
	}
	return resps[0], ctr
}

func mustToolJSON(t *testing.T, srv *Server, name string, args any, dst any) {
	t.Helper()
	env, ctr := callTool(t, srv, 1, name, args)
	if env.Error != nil {
		t.Fatalf("%s returned JSON-RPC error: %+v", name, env.Error)
	}
	if ctr.IsError {
		t.Fatalf("%s returned tool error: %+v", name, ctr.Content)
	}
	if len(ctr.Content) == 0 || ctr.Content[0].Type != "text" {
		t.Fatalf("%s returned empty/non-text content: %+v", name, ctr.Content)
	}
	if dst != nil {
		if err := json.Unmarshal([]byte(ctr.Content[0].Text), dst); err != nil {
			t.Fatalf("unmarshal tool %s output %q: %v", name, ctr.Content[0].Text, err)
		}
	}
}

func expectToolAppError(t *testing.T, srv *Server, name string, args any, wantCode string) model.AppError {
	t.Helper()
	env, ctr := callTool(t, srv, 1, name, args)
	if env.Error != nil {
		t.Fatalf("%s returned JSON-RPC error instead of tool error: %+v", name, env.Error)
	}
	if !ctr.IsError || len(ctr.Content) == 0 {
		t.Fatalf("%s expected tool error %s, got %+v", name, wantCode, ctr)
	}
	var errEnv struct {
		OK    bool           `json:"ok"`
		Error model.AppError `json:"error"`
	}
	if err := json.Unmarshal([]byte(ctr.Content[0].Text), &errEnv); err != nil {
		t.Fatalf("unmarshal tool error %q: %v", ctr.Content[0].Text, err)
	}
	if errEnv.OK || errEnv.Error.Code != wantCode {
		t.Fatalf("%s expected error code %s, got %+v", name, wantCode, errEnv)
	}
	return errEnv.Error
}

func TestProtocolLifecycleErrorsAndFraming(t *testing.T) {
	st := newTestStore(t)
	opts := hostedOptions("")
	opts.Version = "2.3.4"
	srv := NewServer(st, opts)

	// 1. Notifications must emit zero bytes, including notifications/initialized & notifications/cancelled.
	var emptyOut bytes.Buffer
	notifInput := strings.Join([]string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		``,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`,
	}, "\n")
	if err := srv.Serve(context.Background(), strings.NewReader(notifInput), &emptyOut); err != nil {
		t.Fatalf("Serve notifications: %v", err)
	}
	if emptyOut.Len() != 0 {
		t.Fatalf("expected 0 bytes for notifications, got %q", emptyOut.String())
	}

	// 2. Initialize negotiation (supported & unsupported fallback), ping, numeric 0 and string IDs, EOF without newline.
	var out bytes.Buffer
	batch := strings.Join([]string{
		`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"test"}}}`,
		`{"jsonrpc":"2.0","id":"str-1","method":"initialize","params":{"protocolVersion":"1999-01-01"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`not json`,
		`{"jsonrpc":"1.0","id":3,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":4,"method":"unknown/method"}`,
	}, "\n") // intentionally no trailing newline
	if err := srv.Serve(context.Background(), strings.NewReader(batch), &out); err != nil {
		t.Fatalf("Serve batch: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("expected 6 responses, got %d: %q", len(lines), out.String())
	}

	var envs [6]rpcEnvelope
	for i, l := range lines {
		if err := json.Unmarshal([]byte(l), &envs[i]); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i, err)
		}
	}

	if string(envs[0].ID) != "0" {
		t.Fatalf("expected numeric id 0, got %s", envs[0].ID)
	}
	var init0 struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Capabilities map[string]any `json:"capabilities"`
		Instructions string         `json:"instructions"`
	}
	if err := json.Unmarshal(envs[0].Result, &init0); err != nil {
		t.Fatal(err)
	}
	if init0.ProtocolVersion != "2025-11-25" || init0.ServerInfo.Name != "ptm" || init0.ServerInfo.Version != "2.3.4" || init0.Instructions == "" {
		t.Fatalf("unexpected initialize result: %+v", init0)
	}
	if _, ok := init0.Capabilities["tools"]; !ok {
		t.Fatalf("missing tools capability: %+v", init0.Capabilities)
	}

	if string(envs[1].ID) != `"str-1"` {
		t.Fatalf("expected string id \"str-1\", got %s", envs[1].ID)
	}
	var init1 struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(envs[1].Result, &init1)
	if init1.ProtocolVersion != defaultProtocolVersion {
		t.Fatalf("expected fallback protocol version %s, got %s", defaultProtocolVersion, init1.ProtocolVersion)
	}

	if envs[2].Error != nil || string(envs[2].Result) != "{}" {
		t.Fatalf("unexpected ping response: %+v", envs[2])
	}
	if envs[3].Error == nil || envs[3].Error.Code != codeParseError {
		t.Fatalf("expected parse error -32700, got %+v", envs[3].Error)
	}
	if envs[4].Error == nil || envs[4].Error.Code != codeInvalidRequest {
		t.Fatalf("expected invalid request -32600, got %+v", envs[4].Error)
	}
	if envs[5].Error == nil || envs[5].Error.Code != codeMethodNotFound {
		t.Fatalf("expected method not found -32601, got %+v", envs[5].Error)
	}

	// 3. Unknown tool, unknown resource, unknown prompt, and null/missing tool arguments.
	env, _ := callTool(t, srv, 10, "nonexistent_tool", map[string]any{})
	if env.Error == nil || env.Error.Code != codeInvalidParams {
		t.Fatalf("expected -32602 for unknown tool, got %+v", env.Error)
	}

	// tools/list returns only the core tools, in order; legacy names stay callable.
	listResps := runMessages(t, srv, `{"jsonrpc":"2.0","id":11,"method":"tools/list"}`)
	var listRes struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(listResps[0].Result, &listRes); err != nil {
		t.Fatal(err)
	}
	if len(listRes.Tools) != len(coreTools) {
		t.Fatalf("expected %d listed tools, got %d", len(coreTools), len(listRes.Tools))
	}
	for i, tool := range listRes.Tools {
		if tool.Name != coreTools[i] {
			t.Fatalf("tools/list[%d] = %s, want %s", i, tool.Name, coreTools[i])
		}
	}

	// tools/call with null arguments works for zero-arg tool ptm_project_list.
	nullResps := runMessages(t, srv, `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"ptm_project_list","arguments":null}}`)
	if nullResps[0].Error != nil {
		t.Fatalf("null arguments failed: %+v", nullResps[0].Error)
	}

	// Unknown argument field rejected with VALIDATION_ERROR.
	expectToolAppError(t, srv, "ptm_project_list", map[string]any{"bogus_field": true}, model.ErrCodeValidation)
}

func TestLargePayloadOverStdio(t *testing.T) {
	st := newTestStore(t)
	srv := NewServer(st, Options{})
	mustToolJSON(t, srv, "ptm_project_create", map[string]any{"key": "BIG", "name": "Big"}, nil)

	largeDesc := strings.Repeat("x", 150*1024)
	var created writeReply
	mustToolJSON(t, srv, "ptm_add", map[string]any{
		"project":     "BIG",
		"title":       "Large description task",
		"description": largeDesc,
		"verbose":     true,
	}, &created)
	if created.Task == nil || len(created.Task.Description) != len(largeDesc) {
		t.Fatalf("description truncated or missing in verbose reply")
	}
}

func TestAllToolsAndWorkflowGuardrails(t *testing.T) {
	st := newTestStore(t)
	projDir := t.TempDir()
	otherDir := t.TempDir()
	srv := NewServer(st, Options{ActorRole: model.OwnerAgent, ActorName: "mcp-agent"})

	// Missing project error when nothing is registered/detected.
	expectToolAppError(t, srv, "ptm_status", map[string]any{}, model.ErrCodeValidation)

	// 1. Project create, list, update, archive/unarchive.
	var proj model.Project
	mustToolJSON(t, srv, "ptm_project_create", map[string]any{
		"key":         "LOW",
		"name":        "Lowlight",
		"description": "Compiler",
		"root_path":   projDir,
	}, &proj)
	if proj.Key != "LOW" {
		t.Fatalf("expected project LOW, got %+v", proj)
	}

	var updatedProj model.Project
	mustToolJSON(t, srv, "ptm_project_update", map[string]any{
		"project":     "LOW",
		"description": "Lowlight compiler",
	}, &updatedProj)
	if updatedProj.Description != "Lowlight compiler" {
		t.Fatalf("project update failed: %+v", updatedProj)
	}

	var projList []model.ProjectSummary
	mustToolJSON(t, srv, "ptm_project_list", map[string]any{"include_archived": false}, &projList)
	if len(projList) != 1 || projList[0].Key != "LOW" {
		t.Fatalf("unexpected project list: %+v", projList)
	}

	// Second project for all_projects & precedence tests.
	mustToolJSON(t, srv, "ptm_project_create", map[string]any{
		"key":       "OTH",
		"name":      "Other",
		"root_path": otherDir,
	}, nil)

	// Precedence: explicit project > explicit cwd > DefaultProject > DefaultCWD.
	srvWithDefaults := NewServer(st, Options{DefaultProject: "OTH", DefaultCWD: otherDir})
	var statusSum model.ProjectSummary
	mustToolJSON(t, srvWithDefaults, "ptm_status", map[string]any{"cwd": projDir}, &statusSum)
	if statusSum.Key != "LOW" {
		t.Fatalf("expected explicit cwd to win over DefaultProject, got %s", statusSum.Key)
	}
	mustToolJSON(t, srvWithDefaults, "ptm_status", map[string]any{"project": "OTH", "cwd": projDir}, &statusSum)
	if statusSum.Key != "OTH" {
		t.Fatalf("expected explicit project to win over explicit cwd, got %s", statusSum.Key)
	}
	mustToolJSON(t, srvWithDefaults, "ptm_status", map[string]any{}, &statusSum)
	if statusSum.Key != "OTH" {
		t.Fatalf("expected DefaultProject when omitted, got %s", statusSum.Key)
	}
	var allSums []model.ProjectSummary
	mustToolJSON(t, srv, "ptm_status", map[string]any{"all_projects": true}, &allSums)
	if len(allSums) != 2 {
		t.Fatalf("expected 2 projects in all_projects status, got %d", len(allSums))
	}

	// 2. Tasks: ptm_add (including user decision), ptm_split, ptm_move, ptm_update, ptm_show, ptm_context, ptm_list, ptm_tree.
	var parent, dec, leaf1, leaf2 writeReply
	mustToolJSON(t, srv, "ptm_add", map[string]any{
		"cwd":        projDir,
		"title":      "Concurrency epic",
		"kind":       "epic",
		"priority":   1,
		"difficulty": "medium",
		"file_refs":  []string{"std/sync/pool.ll"},
		"tags":       []string{"runtime"},
	}, &parent)

	mustToolJSON(t, srv, "ptm_add", map[string]any{
		"cwd":         projDir,
		"title":       "Choose concurrency model",
		"kind":        "decision",
		"owner_role":  "user",
		"description": "1:1 threads vs M:N",
	}, &dec)

	mustToolJSON(t, srv, "ptm_add", map[string]any{
		"cwd":                 projDir,
		"parent":              parent.Key,
		"title":               "Implement pool",
		"difficulty":          "trivial",
		"acceptance_criteria": "pool tests pass",
		"depends_on":          []string{dec.Key},
	}, &leaf1)

	mustToolJSON(t, srv, "ptm_add", map[string]any{
		"cwd":        projDir,
		"title":      "Standalone task",
		"difficulty": "easy",
	}, &leaf2)

	// Move leaf2 under parent, then back to top-level.
	var moved writeReply
	mustToolJSON(t, srv, "ptm_move", map[string]any{"cwd": projDir, "task": leaf2.Key, "parent": parent.Key, "verbose": true}, &moved)
	if moved.Task == nil || moved.Task.ParentKey != parent.Key {
		t.Fatalf("expected parent %s, got %+v", parent.Key, moved.Task)
	}
	var movedTop writeReply
	mustToolJSON(t, srv, "ptm_move", map[string]any{"cwd": projDir, "task": leaf2.Key, "parent": "none", "verbose": true}, &movedTop)
	if movedTop.Task == nil || movedTop.Task.ParentKey != "" {
		t.Fatalf("expected top-level after move to none, got %+v", movedTop.Task)
	}

	// Split leaf2 into 2 chained subtasks.
	var splitRes multiWriteReply
	mustToolJSON(t, srv, "ptm_split", map[string]any{
		"cwd":      projDir,
		"task":     leaf2.Key,
		"subtasks": []string{"Step A", "Step B"},
		"chain":    true,
	}, &splitRes)
	splitChildren := splitRes.Tasks
	if len(splitChildren) != 2 || splitRes.Parent == nil || splitRes.Parent.Key != leaf2.Key {
		t.Fatalf("expected 2 split children under %s, got %+v", leaf2.Key, splitRes)
	}

	// Update leaf1 difficulty to none and check optimistic version conflict.
	var updatedTask writeReply
	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"cwd":              projDir,
		"task":             leaf1.Key,
		"difficulty":       "none",
		"expected_version": leaf1.Version,
		"verbose":          true,
	}, &updatedTask)
	if updatedTask.Task == nil || updatedTask.Task.Difficulty != model.DifficultyNone {
		t.Fatalf("expected cleared difficulty, got %+v", updatedTask.Task)
	}
	expectToolAppError(t, srv, "ptm_update", map[string]any{
		"cwd":              projDir,
		"task":             leaf1.Key,
		"title":            "Stale version",
		"expected_version": leaf1.Version,
	}, model.ErrCodeVersionMismatch)

	// Restore difficulty=trivial for ready filter test.
	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"cwd":        projDir,
		"task":       leaf1.Key,
		"difficulty": "trivial",
	}, &updatedTask)

	// Show & Context.
	var detail model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"cwd": projDir, "task": leaf1.Key}, &detail)
	if detail.Key != leaf1.Key || len(detail.Dependencies) != 1 {
		t.Fatalf("unexpected show detail: %+v", detail)
	}
	var dossier model.ContextDossier
	mustToolJSON(t, srv, "ptm_context", map[string]any{"cwd": projDir, "task": leaf1.Key}, &dossier)
	if dossier.Task.Key != leaf1.Key || len(dossier.Ancestors) != 1 {
		t.Fatalf("unexpected context dossier: %+v", dossier)
	}

	// List & conflicting filters.
	expectToolAppError(t, srv, "ptm_list", map[string]any{"cwd": projDir, "ready_only": true, "blocked_only": true}, model.ErrCodeValidation)
	var listedPage compactPage
	mustToolJSON(t, srv, "ptm_list", map[string]any{"cwd": projDir, "difficulty": "trivial"}, &listedPage)
	listed := listedPage.Tasks
	if len(listed) != 1 || listed[0].Key != leaf1.Key || listedPage.Total != 1 || listedPage.Truncated {
		t.Fatalf("unexpected ptm_list difficulty filter result: %+v", listedPage)
	}

	// Tree.
	var tree []*model.TaskNode
	mustToolJSON(t, srv, "ptm_tree", map[string]any{"cwd": projDir}, &tree)
	if len(tree) == 0 {
		t.Fatal("expected non-empty tree")
	}

	// 3. Guardrails on for:user task dec, ptm_user_queue, and ptm_resolve.
	expectToolAppError(t, srv, "ptm_start", map[string]any{"cwd": projDir, "task": dec.Key}, model.ErrCodeGuardrailUserTask)
	expectToolAppError(t, srv, "ptm_done", map[string]any{"cwd": projDir, "task": dec.Key}, model.ErrCodeGuardrailUserTask)
	expectToolAppError(t, srv, "ptm_resolve", map[string]any{"cwd": projDir, "task": dec.Key, "resolution": "1:1"}, model.ErrCodeGuardrailUserTask)
	expectToolAppError(t, srv, "ptm_resolve", map[string]any{"cwd": projDir, "task": dec.Key, "resolution": "   ", "by_user": true}, model.ErrCodeValidation)

	var uq []model.UserQueueItem
	mustToolJSON(t, srv, "ptm_user_queue", map[string]any{"cwd": projDir}, &uq)
	if len(uq) != 1 || uq[0].Key != dec.Key || len(uq[0].WaitingTasks) != 1 {
		t.Fatalf("unexpected user_queue: %+v", uq)
	}

	var resolveRes writeReply
	mustToolJSON(t, srv, "ptm_resolve", map[string]any{
		"cwd":        projDir,
		"task":       dec.Key,
		"resolution": "Use 1:1 OS threads",
		"by_user":    true,
	}, &resolveRes)
	if resolveRes.Status != model.StatusDone || len(resolveRes.NewlyUnblocked) != 1 || resolveRes.NewlyUnblocked[0].Key != leaf1.Key {
		t.Fatalf("unexpected resolve result: %+v", resolveRes)
	}

	// 4. Ready, Next, Block, Unblock, Start, Done, Reopen, Comment.
	var readyPage compactPage
	mustToolJSON(t, srv, "ptm_ready", map[string]any{
		"cwd":        projDir,
		"owner_role": "agent",
		"difficulty": "trivial",
	}, &readyPage)
	ready := readyPage.Tasks
	if len(ready) != 1 || ready[0].Key != leaf1.Key {
		t.Fatalf("unexpected ready result: %+v", ready)
	}

	var nextRep compactNext
	mustToolJSON(t, srv, "ptm_next", map[string]any{"cwd": projDir, "limit": 5}, &nextRep)
	if len(nextRep.ReadyAgent) == 0 {
		t.Fatalf("expected ready_agent in next report: %+v", nextRep)
	}

	var blocked writeReply
	mustToolJSON(t, srv, "ptm_block", map[string]any{"cwd": projDir, "task": leaf1.Key, "reason": "Waiting on ABI"}, &blocked)
	if blocked.Status != model.StatusBlocked {
		t.Fatalf("expected blocked status, got %s", blocked.Status)
	}
	var unblocked writeReply
	mustToolJSON(t, srv, "ptm_unblock", map[string]any{"cwd": projDir, "task": leaf1.Key}, &unblocked)
	if unblocked.Status != model.StatusTodo {
		t.Fatalf("expected todo status after unblock, got %s", unblocked.Status)
	}

	var started struct {
		writeReply
		Agent string `json:"agent"`
	}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"cwd": projDir, "task": leaf1.Key}, &started)
	if started.Status != model.StatusInProgress {
		t.Fatalf("expected in_progress, got %s", started.Status)
	}

	var comment model.Comment
	mustToolJSON(t, srv, "ptm_comment", map[string]any{"cwd": projDir, "task": leaf1.Key, "body": "Working on it"}, &comment)
	if comment.Body != "Working on it" {
		t.Fatalf("unexpected comment: %+v", comment)
	}

	var doneRes writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"cwd": projDir, "task": leaf1.Key, "resolution": "Implemented", "agent": started.Agent}, &doneRes)
	if doneRes.Status != model.StatusDone || len(doneRes.AutoCompleted) != 1 || doneRes.AutoCompleted[0] != parent.Key || doneRes.Task != nil {
		t.Fatalf("unexpected done result: %+v", doneRes)
	}

	var reopened writeReply
	mustToolJSON(t, srv, "ptm_reopen", map[string]any{"cwd": projDir, "task": leaf1.Key}, &reopened)
	if reopened.Status != model.StatusTodo {
		t.Fatalf("expected reopened todo, got %s", reopened.Status)
	}

	// 5. Dependencies (add, cycle error, tree, remove) & References (add, remove).
	stepA := splitChildren[0].Key
	stepB := splitChildren[1].Key
	expectToolAppError(t, srv, "ptm_dep_add", map[string]any{"cwd": projDir, "task": stepA, "depends_on": stepB}, model.ErrCodeCycle)

	mustToolJSON(t, srv, "ptm_dep_add", map[string]any{"cwd": projDir, "task": leaf1.Key, "depends_on": stepA}, nil)
	var depTree model.DepTreeNode
	mustToolJSON(t, srv, "ptm_dep_tree", map[string]any{"cwd": projDir, "task": leaf1.Key, "direction": "up"}, &depTree)
	if len(depTree.Children) == 0 {
		t.Fatalf("expected dependencies in dep_tree: %+v", depTree)
	}
	mustToolJSON(t, srv, "ptm_dep_remove", map[string]any{"cwd": projDir, "task": leaf1.Key, "depends_on": stepA}, nil)

	mustToolJSON(t, srv, "ptm_ref_add", map[string]any{
		"cwd":           projDir,
		"from":          leaf1.Key,
		"to":            stepA,
		"relation_type": "related",
		"note":          "Related code",
	}, nil)
	mustToolJSON(t, srv, "ptm_ref_remove", map[string]any{
		"cwd":           projDir,
		"from":          leaf1.Key,
		"to":            stepA,
		"relation_type": "related",
	}, nil)

	// 6. Staleness: flag-update, stale, clear-update.
	var flagRes model.FlagUpdateResult
	mustToolJSON(t, srv, "ptm_flag_update", map[string]any{
		"cwd":    projDir,
		"task":   leaf2.Key,
		"reason": "API changed",
	}, &flagRes)
	if len(flagRes.FlaggedKeys) < 2 {
		t.Fatalf("expected recursive flag_update, got %+v", flagRes)
	}
	var staleGroups []model.StaleGroup
	mustToolJSON(t, srv, "ptm_stale", map[string]any{"cwd": projDir}, &staleGroups)
	if len(staleGroups) != 1 {
		t.Fatalf("expected 1 stale group, got %+v", staleGroups)
	}
	var clearRes model.ClearUpdateResult
	mustToolJSON(t, srv, "ptm_clear_update", map[string]any{
		"cwd":       projDir,
		"task":      leaf2.Key,
		"recursive": true,
		"note":      "Synced",
	}, &clearRes)
	if len(clearRes.ClearedKeys) < 2 {
		t.Fatalf("expected recursive clear, got %+v", clearRes)
	}

	// 7. Cancel & Delete (with impacted dependents warning).
	var cancelOut writeReply
	mustToolJSON(t, srv, "ptm_cancel", map[string]any{"cwd": projDir, "task": stepA, "reason": "No longer needed"}, &cancelOut)
	if cancelOut.Status != model.StatusCancelled || len(cancelOut.Warnings) == 0 {
		t.Fatalf("expected cancelled task and warning, got %+v", cancelOut)
	}

	var delOut struct {
		Deleted  string   `json:"deleted"`
		Warnings []string `json:"warnings"`
	}
	// Agents need force to drop an open dependent's prerequisite (PTM-78).
	expectToolAppError(t, srv, "ptm_delete", map[string]any{"cwd": projDir, "task": stepA}, model.ErrCodeConflict)
	mustToolJSON(t, srv, "ptm_delete", map[string]any{"cwd": projDir, "task": stepA, "force": true}, &delOut)
	if delOut.Deleted != stepA || len(delOut.Warnings) == 0 {
		t.Fatalf("expected deleted %s with warning, got %+v", stepA, delOut)
	}

	// 8. Search, Lint, Activity, Guide.
	var searchRes compactPage
	mustToolJSON(t, srv, "ptm_search", map[string]any{"cwd": projDir, "query": "pool"}, &searchRes)
	if len(searchRes.Tasks) == 0 {
		t.Fatal("expected search hit for 'pool'")
	}

	var lintRes []model.LintIssue
	mustToolJSON(t, srv, "ptm_lint", map[string]any{"cwd": projDir}, &lintRes)
	if lintRes == nil {
		t.Fatal("expected non-nil lint slice")
	}

	var actRes []model.ActivityEvent
	mustToolJSON(t, srv, "ptm_activity", map[string]any{"cwd": projDir, "limit": 10}, &actRes)
	if len(actRes) == 0 {
		t.Fatal("expected non-empty activity log")
	}

	var guideRes map[string]string
	mustToolJSON(t, srv, "ptm_guide", map[string]any{"topic": "mcp"}, &guideRes)
	if guideRes["topic"] != "mcp" || guideRes["content"] == "" {
		t.Fatalf("unexpected ptm_guide response: %+v", guideRes)
	}
	expectToolAppError(t, srv, "ptm_guide", map[string]any{"topic": "bogus"}, model.ErrCodeValidation)
}

// The guide resource is the short core guide; each topic has an address of its own (PTM-873).
func TestGuideResources(t *testing.T) {
	srv := NewServer(newTestStore(t), Options{})
	read := func(uri string) string {
		t.Helper()
		rc, rpcErr := srv.readResource(t.Context(), uri)
		if rpcErr != nil {
			t.Fatalf("%s: %+v", uri, rpcErr)
		}
		if rc.URI != uri || rc.MimeType != "text/markdown" {
			t.Errorf("%s: uri %q, type %q", uri, rc.URI, rc.MimeType)
		}
		return rc.Text
	}
	if read("ptm://guide") != docs.GuideCore() {
		t.Error("ptm://guide is not the core guide")
	}
	for _, topic := range docs.GuideTopics {
		want, _ := docs.SelectGuideTopic(topic)
		if topic == "setup" {
			want = srv.setupGuide("")
		}
		if read("ptm://guide/"+topic) != want {
			t.Errorf("ptm://guide/%s is not that topic", topic)
		}
	}
	for _, uri := range []string{"ptm://guide/bogus", "ptm://guide/"} {
		if _, rpcErr := srv.readResource(t.Context(), uri); rpcErr == nil || rpcErr.Code != codeResourceNotFound {
			t.Errorf("%s: %+v", uri, rpcErr)
		}
	}
	for _, name := range docs.CraftSkillNames() {
		want, ok := docs.CraftSkillBody(name)
		if !ok {
			t.Fatalf("CraftSkillBody(%q) missing", name)
		}
		if got := read("ptm://skill/" + name); got != want {
			t.Errorf("ptm://skill/%s does not match CraftSkillBody", name)
		}
	}
	for _, uri := range []string{"ptm://skill/bogus", "ptm://skill/", "ptm://skill/a/b", "ptm://skill/ptm"} {
		if _, rpcErr := srv.readResource(t.Context(), uri); rpcErr == nil || rpcErr.Code != codeResourceNotFound {
			t.Errorf("%s: %+v", uri, rpcErr)
		}
	}
	gp, rpcErr := srv.getPrompt("ptm_guide", map[string]string{"skill": "testing-craft"})
	if rpcErr != nil || len(gp.Messages) != 1 || !strings.Contains(gp.Messages[0].Content.Text, "# Testing Craft") {
		t.Fatalf("ptm_guide prompt with skill failed: %+v %+v", gp, rpcErr)
	}
	if _, rpcErr := srv.getPrompt("ptm_guide", map[string]string{"skill": "bogus"}); rpcErr == nil || rpcErr.Code != codeInvalidParams {
		t.Errorf("expected invalid params for unknown skill prompt, got %+v", rpcErr)
	}
	if _, rpcErr := srv.getPrompt("ptm_guide", map[string]string{"topic": "craft", "skill": "testing-craft"}); rpcErr == nil || rpcErr.Code != codeInvalidParams {
		t.Errorf("expected invalid params for both topic and skill prompt, got %+v", rpcErr)
	}
}

func TestResourcesAndPrompts(t *testing.T) {
	st := newTestStore(t)
	srv := NewServer(st, Options{})

	mustToolJSON(t, srv, "ptm_project_create", map[string]any{"key": "PTM", "name": "Todo"}, nil)
	var task model.Task
	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "PTM", "title": "Write MCP docs"}, &task)

	resps := runMessages(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"resources/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"resources/templates/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"ptm://guide"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"ptm://projects"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"ptm://schema"}}`,
		`{"jsonrpc":"2.0","id":6,"method":"resources/read","params":{"uri":"ptm://project/PTM"}}`,
		`{"jsonrpc":"2.0","id":7,"method":"resources/read","params":{"uri":"ptm://task/`+task.Key+`"}}`,
		`{"jsonrpc":"2.0","id":8,"method":"resources/read","params":{"uri":"ptm://unknown"}}`,
		`{"jsonrpc":"2.0","id":9,"method":"prompts/list"}`,
		`{"jsonrpc":"2.0","id":10,"method":"prompts/get","params":{"name":"ptm_session_start","arguments":{"project":"PTM"}}}`,
		`{"jsonrpc":"2.0","id":11,"method":"prompts/get","params":{"name":"ptm_guide","arguments":{"topic":"workflow"}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"prompts/get","params":{"name":"ptm_guide","arguments":{"topic":"invalid"}}}`,
		`{"jsonrpc":"2.0","id":13,"method":"prompts/get","params":{"name":"unknown_prompt"}}`,
	)
	if len(resps) != 13 {
		t.Fatalf("expected 13 responses, got %d", len(resps))
	}

	var rl struct {
		Resources []Resource `json:"resources"`
	}
	_ = json.Unmarshal(resps[0].Result, &rl)
	if len(rl.Resources) != 3 {
		t.Fatalf("expected 3 static resources, got %+v", rl.Resources)
	}

	var rtl struct {
		ResourceTemplates []ResourceTemplate `json:"resourceTemplates"`
	}
	_ = json.Unmarshal(resps[1].Result, &rtl)
	if len(rtl.ResourceTemplates) != 4 {
		t.Fatalf("expected 4 resource templates, got %+v", rtl.ResourceTemplates)
	}

	for idx := 2; idx <= 6; idx++ {
		if resps[idx].Error != nil {
			t.Fatalf("resources/read[%d] failed: %+v", idx, resps[idx].Error)
		}
		var rr struct {
			Contents []ResourceContents `json:"contents"`
		}
		if err := json.Unmarshal(resps[idx].Result, &rr); err != nil || len(rr.Contents) != 1 || rr.Contents[0].Text == "" {
			t.Fatalf("unexpected resources/read[%d] payload: %s", idx, string(resps[idx].Result))
		}
	}

	if resps[7].Error == nil || resps[7].Error.Code != codeResourceNotFound {
		t.Fatalf("expected -32002 for unknown resource, got %+v", resps[7].Error)
	}

	var pl struct {
		Prompts []Prompt `json:"prompts"`
	}
	_ = json.Unmarshal(resps[8].Result, &pl)
	if len(pl.Prompts) != 3 {
		t.Fatalf("expected 3 prompts, got %+v", pl.Prompts)
	}

	var gp0, gp1 GetPromptResult
	_ = json.Unmarshal(resps[9].Result, &gp0)
	_ = json.Unmarshal(resps[10].Result, &gp1)
	if len(gp0.Messages) != 1 || !strings.Contains(gp0.Messages[0].Content.Text, "PTM") {
		t.Fatalf("unexpected ptm_session_start prompt: %+v", gp0)
	}
	if len(gp1.Messages) != 1 || !strings.Contains(gp1.Messages[0].Content.Text, "Every session") {
		t.Fatalf("unexpected ptm_guide prompt: %+v", gp1)
	}

	if resps[11].Error == nil || resps[11].Error.Code != codeInvalidParams {
		t.Fatalf("expected -32602 for invalid guide topic, got %+v", resps[11].Error)
	}
	if resps[12].Error == nil || resps[12].Error.Code != codeInvalidParams {
		t.Fatalf("expected -32602 for unknown prompt, got %+v", resps[12].Error)
	}
}

func TestErgonomicFeatures(t *testing.T) {
	st := newTestStore(t)
	srv := NewServer(st, Options{ActorRole: model.OwnerAgent, ActorName: "ergo-agent"})

	mustToolJSON(t, srv, "ptm_project_create", map[string]any{"key": "NG", "name": "NextGen"}, nil)

	// 1. Inline refs on ptm_add and ptm_update.
	var baseTask, specTask writeReply
	mustToolJSON(t, srv, "ptm_add", map[string]any{
		"project": "NG",
		"title":   "Define spec",
	}, &specTask)
	mustToolJSON(t, srv, "ptm_add", map[string]any{
		"project": "NG",
		"title":   "Implement base",
		"refs": []map[string]any{
			{"to": specTask.Key, "relation_type": "informed_by", "note": "Follows spec"},
		},
	}, &baseTask)

	var baseDetail model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"task": baseTask.Key}, &baseDetail)
	if len(baseDetail.References) != 1 || baseDetail.References[0].ToKey != specTask.Key || baseDetail.References[0].RelationType != model.RelInformedBy {
		t.Fatalf("expected inline ref on ptm_add, got %+v", baseDetail.References)
	}

	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"task": baseTask.Key,
		"refs": []map[string]any{
			{"to": specTask.Key, "relation_type": "related", "note": "Added on update"},
		},
	}, &baseTask)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"task": baseTask.Key}, &baseDetail)
	if len(baseDetail.References) != 2 {
		t.Fatalf("expected 2 refs after ptm_update inline ref, got %+v", baseDetail.References)
	}

	// 2. ptm_batch_add with symbolic @tmp_id forward/backward references across parent, depends_on, and refs.
	var batchRes multiWriteReply
	mustToolJSON(t, srv, "ptm_batch_add", map[string]any{
		"project": "NG",
		"tasks": []map[string]any{
			{
				"tmp_id":     "service",
				"parent":     "@epic", // forward reference to epic defined later in batch
				"title":      "Build service",
				"depends_on": []string{"@store_iface"},
				"refs":       []map[string]any{{"to": "@epic", "relation_type": "see_also", "note": "Parent context"}},
			},
			{
				"tmp_id":              "store_iface",
				"parent":              "@epic",
				"title":               "Define store interface",
				"acceptance_criteria": "go test ./store passes",
				"difficulty":          "easy",
				"tags":                []string{"storage"},
			},
			{
				"tmp_id": "epic",
				"title":  "Storage Epic",
				"kind":   "epic",
			},
		},
	}, &batchRes)
	if len(batchRes.Tasks) != 3 {
		t.Fatalf("expected 3 batch tasks, got %d", len(batchRes.Tasks))
	}
	idMap := map[string]string{}
	for _, it := range batchRes.Tasks {
		idMap[it.TmpID] = it.Key
	}
	epicKey := idMap["epic"]
	ifaceKey := idMap["store_iface"]
	serviceKey := idMap["service"]
	if epicKey == "" || ifaceKey == "" || serviceKey == "" {
		t.Fatalf("missing tmp_id entries: %+v", batchRes.Tasks)
	}

	var serviceDetail model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"task": serviceKey}, &serviceDetail)
	if serviceDetail.ParentKey != epicKey {
		t.Fatalf("expected service parent %s, got %s", epicKey, serviceDetail.ParentKey)
	}
	if len(serviceDetail.Dependencies) != 1 || serviceDetail.Dependencies[0].Key != ifaceKey {
		t.Fatalf("expected service depends_on %s, got %+v", ifaceKey, serviceDetail.Dependencies)
	}
	if len(serviceDetail.References) != 1 || serviceDetail.References[0].ToKey != epicKey {
		t.Fatalf("expected service ref -> %s, got %+v", epicKey, serviceDetail.References)
	}

	// Cycle in ptm_batch_add rolls back atomically.
	expectToolAppError(t, srv, "ptm_batch_add", map[string]any{
		"project": "NG",
		"tasks": []map[string]any{
			{"tmp_id": "a", "title": "Cycle A", "depends_on": []string{"@b"}},
			{"tmp_id": "b", "title": "Cycle B", "depends_on": []string{"@a"}},
		},
	}, model.ErrCodeCycle)

	// Unknown tmp_id fails validation atomically.
	expectToolAppError(t, srv, "ptm_batch_add", map[string]any{
		"project": "NG",
		"tasks": []map[string]any{
			{"title": "Bad ref", "depends_on": []string{"@missing"}},
		},
	}, model.ErrCodeValidation)

	// 3. ptm_split with mixed string + rich objects, tmp_id, difficulty:"none", and chain:true.
	var splitOut multiWriteReply
	mustToolJSON(t, srv, "ptm_split", map[string]any{
		"task":    serviceKey,
		"chain":   true,
		"verbose": true,
		"subtasks": []any{
			map[string]any{
				"tmp_id":              "s1",
				"title":               "Implement SQLite store",
				"description":         "Write queries",
				"acceptance_criteria": "go test passes",
				"difficulty":          "hard",
				"file_refs":           []string{"store.go"},
				"tags":                []string{"db"},
			},
			"Add unit tests",
			map[string]any{
				"title":      "Document store API",
				"difficulty": "none",
				"depends_on": []string{"@s1"},
				"refs":       []map[string]any{{"to": "@s1", "relation_type": "informed_by"}},
			},
		},
	}, &splitOut)
	splitKids := splitOut.Full
	if len(splitKids) != 3 {
		t.Fatalf("expected 3 split children, got %d", len(splitKids))
	}
	if splitKids[0].Description != "Write queries" || splitKids[0].Difficulty != model.DifficultyHard || len(splitKids[0].Tags) != 1 || splitKids[0].Tags[0] != "db" {
		t.Fatalf("unexpected rich split child[0]: %+v", splitKids[0])
	}
	if splitKids[1].Title != "Add unit tests" || len(splitKids[1].BlockingDeps) != 2 || splitKids[1].BlockingDeps[0].Key != splitKids[0].Key {
		t.Fatalf("expected chained string child[1] depending on %s (plus inherited %s), got %+v", splitKids[0].Key, ifaceKey, splitKids[1])
	}
	if splitKids[2].Difficulty != model.DifficultyNone {
		t.Fatalf("expected difficulty cleared to none on child[2], got %q", splitKids[2].Difficulty)
	}

	// 4. Compact & depth-limited ptm_tree + status filter.
	var compactTree []*model.CompactTaskNode
	mustToolJSON(t, srv, "ptm_tree", map[string]any{
		"project":   "NG",
		"compact":   true,
		"max_depth": 1,
	}, &compactTree)
	// Check raw JSON has no "description" or "created_at".
	_, rawTreeCtr := callTool(t, srv, 99, "ptm_tree", map[string]any{"project": "NG", "compact": true, "max_depth": 0})
	if strings.Contains(rawTreeCtr.Content[0].Text, `"description"`) || strings.Contains(rawTreeCtr.Content[0].Text, `"created_at"`) {
		t.Fatalf("compact tree should omit description and created_at, got %s", rawTreeCtr.Content[0].Text)
	}
	// Find epic in compactTree (depth 1): service child should exist, but service's split children (depth 2) should be trimmed.
	var foundEpic *model.CompactTaskNode
	for _, n := range compactTree {
		if n.Key == epicKey {
			foundEpic = n
			break
		}
	}
	if foundEpic == nil || len(foundEpic.Children) != 2 {
		t.Fatalf("expected epic with 2 children at max_depth=1, got %+v", foundEpic)
	}
	for _, c := range foundEpic.Children {
		if len(c.Children) != 0 {
			t.Fatalf("expected depth-2 grandchildren trimmed at max_depth=1, got %+v", c.Children)
		}
	}

	// Mark specTask done, then filter tree by status=done.
	mustToolJSON(t, srv, "ptm_done", map[string]any{"task": specTask.Key, "resolution": "done"}, nil)
	var doneTree []*model.CompactTaskNode
	mustToolJSON(t, srv, "ptm_tree", map[string]any{"project": "NG", "compact": true, "status": "done"}, &doneTree)
	if len(doneTree) != 1 || doneTree[0].Key != specTask.Key {
		t.Fatalf("expected only done specTask in status=done tree, got %+v", doneTree)
	}

	// 5. Summary leaf vs composite counts on ptm_status and ptm_project_list.
	var sum model.ProjectSummary
	mustToolJSON(t, srv, "ptm_status", map[string]any{"project": "NG"}, &sum)
	// Tasks in NG:
	// - specTask (leaf, done)
	// - baseTask (leaf, todo, ready)
	// - epic (composite: children service, store_iface)
	// - store_iface (leaf, todo, ready)
	// - service (composite: children splitKids[0..2])
	// - splitKids[0] (leaf, todo, blocked by store_iface via parent service? No, service depends_on store_iface -> inherited!)
	// - splitKids[1] (leaf, todo, blocked)
	// - splitKids[2] (leaf, todo, blocked)
	// Total = 8; Composite = 2 (epic, service); Leaves = 6; DoneLeaves = 1; OpenLeaves = 5; ReadyLeaves = 2 (baseTask, store_iface).
	if sum.TotalTasks != 8 || sum.CompositeTasks != 2 || sum.TotalLeaves != 6 || sum.OpenLeaves != 5 || sum.DoneLeaves != 1 || sum.ReadyLeaves != 2 {
		t.Fatalf("unexpected leaf/composite summary counts: %+v", sum)
	}
	if sum.ReadyLeaves != sum.ReadyAgent+sum.ReadyUser {
		t.Fatalf("expected ReadyLeaves (%d) == ReadyAgent (%d) + ReadyUser (%d)", sum.ReadyLeaves, sum.ReadyAgent, sum.ReadyUser)
	}
	var listSums []model.ProjectSummary
	mustToolJSON(t, srv, "ptm_project_list", map[string]any{}, &listSums)
	if len(listSums) != 1 || listSums[0].TotalLeaves != 6 || listSums[0].CompositeTasks != 2 {
		t.Fatalf("expected matching leaf counts in ptm_project_list, got %+v", listSums)
	}
}
