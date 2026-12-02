# Agent-facing Overhaul Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Cut the MCP surface from 42 to 14 tools, add light task paths, project notes and a user-question hook, fix core graph bugs, and rewrite agent teaching.

**Architecture:** Store gains notes, ad-hoc completion, overlap hints and a lint rule; core graph bugs are fixed in place. The MCP layer registers 14 listed tools whose handlers reuse the existing ones; the 42 old names stay callable as hidden aliases that add a deprecation note. Docs are rewritten in layers (server instructions → core guide → topics → skill).

**Tech Stack:** Go, SQLite (modernc), cobra CLI, hand-rolled MCP JSON-RPC.

**Spec:** `docs/superpowers/specs/2026-12-02-agent-overhaul-design.md`

## Global Constraints

- `make test` and `make vet` pass after every task; tests use `t.TempDir()` DBs only.
- Never point an in-progress build at `~/.local/share/ptm/ptm.db`.
- Every query stays owner-scoped (multi-user); new tables are reached only through an owner-checked project.
- Write replies stay compact by default (`verbose` for full).
- Old tool names keep working; tools/list shows only the 14 new ones.
- `STALE_READY` threshold: 21 days.

## Review Focus

1. Agent calls `ptm_update` with `action: "cancel"` on a for:user task → must fail `GUARDRAIL_USER_TASK` exactly as `ptm_cancel` did (test in Task 7).
2. `ptm_update` with field edits plus an action plus deps where one part fails → nothing applies (atomic) (test in Task 7).
3. User B calls `ptm_note list` / `ptm_find` / `ptm_show` on user A's project key → NOT_FOUND (isolation test in Task 7).
4. `ptm_done` with `title` and no `task` on a project whose `root_path` is unset → logs the work, no overlap hints, no error (test in Task 5).
5. Agent calls an old name (`ptm_context`) → same result as before plus a deprecation note naming `ptm_show` (test in Task 6).

---

### Task 1: for:user guardrail holes (PTM-58, PTM-77, PTM-85)

**Files:** Modify `internal/store/tasks.go` (UpdateTask, ReopenTask, BlockTaskWithOptions, UnblockTask), `internal/store/relations.go` (RemoveDependency). Test `internal/store/guardrails_user_test.go`.

- [ ] Tests: `TestAgentCannotRewriteUserResolution` (agent UpdateTask with Resolution on resolved user decision → `GUARDRAIL_USER_TASK`; actor user OK), `TestAgentCannotReopenUserTask`, `TestAgentCannotRemoveDepOnOpenUserTask` (open user prereq → refused; done user prereq and agent prereq → allowed; actor user allowed), `TestAgentCannotBlockOrUnblockUserTask`.
- [ ] Run `go test ./internal/store -run 'TestAgentCannot'` → FAIL.
- [ ] Apply the existing `guardUserOwnedTask` helper in each path (RemoveDependency checks the prerequisite's owner and status).
- [ ] Re-run → PASS; `make test`.

### Task 2: rollups and reopen invariants (PTM-7, PTM-8)

**Files:** `internal/store/tasks.go` (syncAncestorsTx, BlockTaskWithOptions, ReopenTask), `internal/store/graph_helpers.go` (validateCombinedGraphTx). Test `internal/store/rollup_reopen_test.go`.

- [ ] Tests: `TestBlockedParentNotAutoCompleted` (external block and unfinished dep), `TestParentRevertsToTodoWhenNoActiveChild` (after child block/cancel/move), `TestReopenRejectsCycleFormedWhileCancelled`, `TestReopenRejectsUnderCancelledParent`.
- [ ] FAIL → fix: syncAncestorsTx skips auto-complete when the parent has an external block or open deps and downgrades `in_progress` parents with no in-progress descendant; BlockTask/UnblockTask call syncAncestorsTx; ReopenTask validates the graph including the reopened node and refuses a cancelled parent → PASS.

### Task 3: staleness propagation (PTM-9, PTM-12, PTM-13)

**Files:** `internal/store/tasks.go` (CreateTask, MoveTask, SplitTask*, flagSubtreeTx), `internal/store/staleness.go`. Test `internal/store/staleness_fixes_test.go`.

- [ ] Tests: `TestChildCreatedUnderStaleParentInheritsFlag`, `TestMoveOutOfStaleSubtreeClearsPropagated`, `TestFlagSkipsCancelled`, `TestCascadeKeepsDirectFlagsNoDupes`, `TestRecursiveClearFromIntermediateNode`.
- [ ] FAIL → fix: new helper `inheritStalenessTx(tx *Tx, taskID, parentID int64) error` used by create/move/split; flagSubtreeTx excludes cancelled; cascaded dependents get `propagated` with origin = flagged root unless already `direct`; FlaggedKeys deduped; recursive clear matches descendants whose origin is the node or any cleared ancestor, then syncs ancestors bottom-up → PASS.

### Task 4: unblock counts through ancestors (PTM-10)

**Files:** `internal/store/graph_helpers.go` (countTransitiveUnblocked), `internal/store/queries.go` (collectWaitingTaskRefs). Test in `internal/store/staleness_fixes_test.go` sibling `unblocks_test.go`.

- [ ] Test `TestUserSubtaskBlockingEpicDependentsCounts`: epic E has user decision D; task T depends on E → D.UnblocksCount ≥ 1 and D appears in `GetNext().BlockingUser`.
- [ ] FAIL → walk "if this completes, does its parent complete" up the ancestor chain and include each ancestor's dependents → PASS.

### Task 5: store additions — notes, log-done, overlap hints, STALE_READY

**Files:** Create `internal/db/migrations/006_notes.sql`, `internal/model/notes.go`, `internal/store/notes.go`, `internal/store/notes_test.go`, `internal/store/agent_paths_test.go`. Modify `internal/store/tasks.go` (CompleteTask result), `internal/store/queries.go` (Lint, GetContext, GetNext), `internal/model/model.go`.

**Interfaces (produces):**
- `model.Note{ID int64; ProjectKey string; Title, Body string; Tags, FileRefs []string; Pinned, Archived bool; CreatedAt, UpdatedAt time.Time}`
- `store.NoteInput{ProjectKey string; Title, Body *string; Tags, FileRefs *[]string; Pinned *bool}`
- `(s *Store) AddNote(ctx, NoteInput, actorRole, actorName) (model.Note, error)`; `UpdateNote(ctx, projectKey string, id int64, NoteInput, ...)`; `ArchiveNote(ctx, projectKey string, id int64, ...)`; `ListNotes(ctx, NoteFilter{ProjectKey, Query, Tag string; PinnedOnly, IncludeArchived bool; Limit int}) ([]model.Note, error)`; `RelevantNotes(ctx, projectKey string, t model.Task) ([]model.Note, error)` (pinned ∪ tag overlap ∪ file_ref overlap).
- `(s *Store) LogCompletedTask(ctx, CreateTaskInput, resolution string) (model.CompleteResult, error)` — creates with status done in one tx.
- `model.CompleteResult.PossiblyStale []model.TaskRef` (`json:"possibly_stale,omitempty"`): open tasks in the project (excluding the task and its ancestors) whose normalized file_refs share a path with the completed task's.
- `model.ContextDossier.Notes []model.Note`, `model.NextReport.Notes []model.Note` (pinned), `model.NextReport.Summary *model.ProjectSummary` (single-project only).
- Lint code `STALE_READY` (info): ready agent leaf with `updated_at` older than 21 days.

- [ ] Tests: notes CRUD + archive; notes invisible to another owner (`ForUser` principal B on A's project → NOT_FOUND); `RelevantNotes` matches by tag and by path segment; `TestLogCompletedTask` (done, resolution set, parent rollup, no root_path OK); `TestCompletePossiblyStale` (`internal/a.go:Foo` vs open task with `internal/a.go` → listed; cancelled/done not listed); `TestLintStaleReady` (backdate updated_at).
- [ ] FAIL → implement (migration: `notes(id, project_id REFERENCES projects ON DELETE CASCADE, title, body, tags TEXT JSON, file_refs TEXT JSON, pinned, archived, user_id, created_at, updated_at)`; activity actions `note_added|note_updated|note_archived`; path normalization shared with `missingFileRefs`) → PASS; `make test`.

### Task 6: MCP alias mechanism + read tools

**Files:** Modify `internal/mcp/server.go` (registerTool/registerAlias, tools/list, tools/call, serverInstructions, session prompt), `internal/mcp/tools.go`. Create `internal/mcp/core_read.go`. Tests `internal/mcp/core_tools_test.go`; update `server_test.go` expectations.

**Interfaces:** `registerAlias(oldName, replacement string)` marks an existing registration hidden: it stays in `s.tools`, is removed from `toolList`, and tools/call appends a text content `"<old> is deprecated; use <replacement>"`. Listed tools in order: `ptm_next, ptm_show, ptm_find, ptm_add, ptm_ask, ptm_start, ptm_done, ptm_update, ptm_resolve, ptm_note, ptm_delete, ptm_project, ptm_audit, ptm_guide`.

- [ ] Tests: `TestToolsListIsCore` (exactly the 14 names), `TestOldNamesStillWork` (`ptm_context` result equals `ptm_show detail=full` dossier + deprecation text), `TestNextIncludesSummaryAndNotes`, `TestNextUserSection`, `TestShowBriefAndFull`, `TestFindModes` (query→search, `ready:true`, `stale:true` grouped, `view:"tree"`), `TestAuditLintAndActivity`, `TestProjectActions`.
- [ ] Implement: `ptm_next` (adds `summary`, `notes`; `section:"user"` returns user queue; `all_projects` returns project summaries + next), `ptm_show` (`detail: brief|full`; full = dossier + `why_blocked` when not ready + relevant notes), `ptm_find`, `ptm_audit` (`include: ["lint","activity"]`, default lint), `ptm_project` (`action: list|create|update`). Old read tools → aliases.

### Task 7: MCP write tools

**Files:** Create `internal/mcp/core_write.go`; modify `internal/mcp/batch.go`, `tools.go`. Tests `internal/mcp/core_write_test.go`; extend the cross-tenant suite (`isolation_test.go` or the PTM-125 file) to the new tools.

**Interfaces:**
- `ptm_add`: single-task fields, or `tasks[]` (tmp_ids) → BatchCreateTasks; `parent` + `chain:true` with `tasks[]` under an existing task → SplitTaskRich.
- `ptm_ask`: `{question, options[], context, blocks[], parent, priority}` → creates `kind:decision, owner_role:user`, description = context + numbered options; adds each `blocks[i]` → depends on it; one tx. Reply includes `newly_blocked`.
- `ptm_start`: StartTask then reply `{task summary, context: dossier(compact ancestors), notes}`; `brief:true` skips the dossier.
- `ptm_done`: `task` | `items[]` | `title` (+ `parent`, `file_refs`, `kind`, `tags`) → LogCompletedTask. Reply adds `possibly_stale`.
- `ptm_update`: per item `{task, <fields>, parent, add_deps[], remove_deps[], add_refs[], remove_refs[], action: block|unblock|cancel|reopen, reason, review_after, cascade, flag_stale: reason, flag_options{include_done, cascade_dependents}, clear_stale, clear_recursive, comment}`; top-level same fields or `items[]`; whole call in one `RunInTx`, item errors via `itemError`.
- `ptm_note`: `action: add|update|archive|list` over Task 5 store API.

- [ ] Tests: `TestAddSingleBatchAndSplit`, `TestAskCreatesDecisionAndBlocks`, `TestStartReturnsContext`, `TestDoneLogsAdHocWork`, `TestDonePossiblyStale`, `TestUpdateCombinedAtomic` (bad dep in last item → no field changes persisted), `TestUpdateActionGuardrails` (agent cancel/block on user task refused), `TestNoteTool`, isolation over the 14 tools.
- [ ] Implement, delegating to existing store calls; register old write tools as aliases → PASS; `make test`.

### Task 8: CLI notes and done --title

**Files:** Create `internal/cli/notes.go`; modify `internal/cli/workflow.go` (done), `root.go`. Test `internal/cli/notes_test.go`.

- [ ] Tests: `ptm note add "Title" --body ... --tag t --file f --pin`, `ptm note list --json`, `ptm note edit ID`, `ptm note archive ID`; `ptm done --title "X" --resolution "Y"` creates a done task.
- [ ] Implement → PASS.

### Task 9: Teaching overhaul

**Files:** Rewrite `docs/AGENT_GUIDE.md`; modify `docs/embed.go` (topics: `core` default, `planning`, `user`, `notes`, `staleness`, `replanning`, `reference`, `cli`, `remote`), `internal/mcp/server.go` serverInstructions + `ptm_session_start` prompt; create `docs/skill/SKILL.md`, `docs/AGENTS_SNIPPET.md`; update `README.md`, `AGENTS.md`.

- [ ] Guide core ≤ ~80 lines naming only the 14 tools; `TestGuideTopicsResolve` and a test that the core guide and serverInstructions mention no hidden tool name.
- [ ] `make test && make vet` → PASS.
