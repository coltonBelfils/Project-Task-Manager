package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "mcp.db")
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return store.New(conn)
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
	srv := NewServer(st, Options{Version: "2.3.4"})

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

	// tools/list returns all 36 tools with schemas.
	listResps := runMessages(t, srv, `{"jsonrpc":"2.0","id":11,"method":"tools/list"}`)
	var listRes struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(listResps[0].Result, &listRes); err != nil {
		t.Fatal(err)
	}
	if len(listRes.Tools) != 36 {
		t.Fatalf("expected 36 registered tools, got %d", len(listRes.Tools))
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
	var created model.Task
	mustToolJSON(t, srv, "ptm_add", map[string]any{
		"project":     "BIG",
		"title":       "Large description task",
		"description": largeDesc,
	}, &created)
	if len(created.Description) != len(largeDesc) {
		t.Fatalf("description truncated: got %d, want %d", len(created.Description), len(largeDesc))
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
	var parent, dec, leaf1, leaf2 model.Task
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
	var moved model.Task
	mustToolJSON(t, srv, "ptm_move", map[string]any{"cwd": projDir, "task": leaf2.Key, "parent": parent.Key}, &moved)
	if moved.ParentKey != parent.Key {
		t.Fatalf("expected parent %s, got %s", parent.Key, moved.ParentKey)
	}
	var movedTop model.Task
	mustToolJSON(t, srv, "ptm_move", map[string]any{"cwd": projDir, "task": leaf2.Key, "parent": "none"}, &movedTop)
	if movedTop.ParentKey != "" {
		t.Fatalf("expected top-level after move to none, got %q", movedTop.ParentKey)
	}

	// Split leaf2 into 2 chained subtasks.
	var splitChildren []model.Task
	mustToolJSON(t, srv, "ptm_split", map[string]any{
		"cwd":      projDir,
		"task":     leaf2.Key,
		"subtasks": []string{"Step A", "Step B"},
		"chain":    true,
	}, &splitChildren)
	if len(splitChildren) != 2 {
		t.Fatalf("expected 2 split children, got %d", len(splitChildren))
	}

	// Update leaf1 difficulty to none and check optimistic version conflict.
	var updatedTask model.Task
	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"cwd":              projDir,
		"task":             leaf1.Key,
		"difficulty":       "none",
		"expected_version": leaf1.Version,
	}, &updatedTask)
	if updatedTask.Difficulty != model.DifficultyNone {
		t.Fatalf("expected cleared difficulty, got %q", updatedTask.Difficulty)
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
	var listed []model.Task
	mustToolJSON(t, srv, "ptm_list", map[string]any{"cwd": projDir, "difficulty": "trivial"}, &listed)
	if len(listed) != 1 || listed[0].Key != leaf1.Key {
		t.Fatalf("unexpected ptm_list difficulty filter result: %+v", listed)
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

	var resolveRes model.CompleteResult
	mustToolJSON(t, srv, "ptm_resolve", map[string]any{
		"cwd":        projDir,
		"task":       dec.Key,
		"resolution": "Use 1:1 OS threads",
		"by_user":    true,
	}, &resolveRes)
	if resolveRes.Task.Status != model.StatusDone || len(resolveRes.NewlyUnblocked) != 1 || resolveRes.NewlyUnblocked[0].Key != leaf1.Key {
		t.Fatalf("unexpected resolve result: %+v", resolveRes)
	}

	// 4. Ready, Next, Block, Unblock, Start, Done, Reopen, Comment.
	var ready []model.Task
	mustToolJSON(t, srv, "ptm_ready", map[string]any{
		"cwd":        projDir,
		"owner_role": "agent",
		"difficulty": "trivial",
	}, &ready)
	if len(ready) != 1 || ready[0].Key != leaf1.Key {
		t.Fatalf("unexpected ready result: %+v", ready)
	}

	var nextRep model.NextReport
	mustToolJSON(t, srv, "ptm_next", map[string]any{"cwd": projDir, "limit": 5}, &nextRep)
	if len(nextRep.ReadyAgent) == 0 {
		t.Fatalf("expected ready_agent in next report: %+v", nextRep)
	}

	var blocked model.Task
	mustToolJSON(t, srv, "ptm_block", map[string]any{"cwd": projDir, "task": leaf1.Key, "reason": "Waiting on ABI"}, &blocked)
	if blocked.Status != model.StatusBlocked {
		t.Fatalf("expected blocked status, got %s", blocked.Status)
	}
	var unblocked model.Task
	mustToolJSON(t, srv, "ptm_unblock", map[string]any{"cwd": projDir, "task": leaf1.Key}, &unblocked)
	if unblocked.Status != model.StatusTodo {
		t.Fatalf("expected todo status after unblock, got %s", unblocked.Status)
	}

	var started model.Task
	mustToolJSON(t, srv, "ptm_start", map[string]any{"cwd": projDir, "task": leaf1.Key}, &started)
	if started.Status != model.StatusInProgress {
		t.Fatalf("expected in_progress, got %s", started.Status)
	}

	var comment model.Comment
	mustToolJSON(t, srv, "ptm_comment", map[string]any{"cwd": projDir, "task": leaf1.Key, "body": "Working on it"}, &comment)
	if comment.Body != "Working on it" {
		t.Fatalf("unexpected comment: %+v", comment)
	}

	var doneRes model.CompleteResult
	mustToolJSON(t, srv, "ptm_done", map[string]any{"cwd": projDir, "task": leaf1.Key, "resolution": "Implemented"}, &doneRes)
	if doneRes.Task.Status != model.StatusDone || len(doneRes.AutoCompleted) != 1 {
		t.Fatalf("unexpected done result: %+v", doneRes)
	}

	var reopened model.Task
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
	var cancelOut struct {
		Task               model.Task      `json:"task"`
		ImpactedDependents []model.TaskRef `json:"impacted_dependents"`
		Warnings           []string        `json:"warnings"`
	}
	mustToolJSON(t, srv, "ptm_cancel", map[string]any{"cwd": projDir, "task": stepA, "reason": "No longer needed"}, &cancelOut)
	if cancelOut.Task.Status != model.StatusCancelled || len(cancelOut.Warnings) == 0 {
		t.Fatalf("expected cancelled task and warning, got %+v", cancelOut)
	}

	var delOut struct {
		Deleted            string          `json:"deleted"`
		ImpactedDependents []model.TaskRef `json:"impacted_dependents"`
		Warnings           []string        `json:"warnings"`
	}
	mustToolJSON(t, srv, "ptm_delete", map[string]any{"cwd": projDir, "task": stepA}, &delOut)
	if delOut.Deleted != stepA || len(delOut.Warnings) == 0 {
		t.Fatalf("expected deleted %s with warning, got %+v", stepA, delOut)
	}

	// 8. Search, Lint, Activity, Guide.
	var searchRes []model.Task
	mustToolJSON(t, srv, "ptm_search", map[string]any{"cwd": projDir, "query": "pool"}, &searchRes)
	if len(searchRes) == 0 {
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
	if len(rtl.ResourceTemplates) != 2 {
		t.Fatalf("expected 2 resource templates, got %+v", rtl.ResourceTemplates)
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
	if len(pl.Prompts) != 2 {
		t.Fatalf("expected 2 prompts, got %+v", pl.Prompts)
	}

	var gp0, gp1 GetPromptResult
	_ = json.Unmarshal(resps[9].Result, &gp0)
	_ = json.Unmarshal(resps[10].Result, &gp1)
	if len(gp0.Messages) != 1 || !strings.Contains(gp0.Messages[0].Content.Text, "PTM") {
		t.Fatalf("unexpected ptm_session_start prompt: %+v", gp0)
	}
	if len(gp1.Messages) != 1 || !strings.Contains(gp1.Messages[0].Content.Text, "Recommended Agent Session Loop") {
		t.Fatalf("unexpected ptm_guide prompt: %+v", gp1)
	}

	if resps[11].Error == nil || resps[11].Error.Code != codeInvalidParams {
		t.Fatalf("expected -32602 for invalid guide topic, got %+v", resps[11].Error)
	}
	if resps[12].Error == nil || resps[12].Error.Code != codeInvalidParams {
		t.Fatalf("expected -32602 for unknown prompt, got %+v", resps[12].Error)
	}
}
