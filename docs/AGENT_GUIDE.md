# `ptm` — Project Todo Manager Agent Guide

`ptm` is the SQLite-backed source of truth for multi-project task tracking across AI agents and the human user.

**Use the `ptm` MCP server (`ptm_*` tools) as your primary interface.** Because the MCP server runs outside per-command terminal sandboxes, agents in any workspace can read and update `~/.local/share/ptm/ptm.db` without filesystem sandbox errors. Always pass `project` (key/slug) or `cwd` (workspace path) on project-scoped MCP calls when not pre-configured on the server. Fall back to the `ptm` CLI with `--json` only when no MCP server is configured.

---

## 1. Mental Model

1. **Projects & Short Keys**:
   - Each project has an uppercase key (e.g., `LOW`, `PTM`), a slug, and an optional `root_path`.
   - Pass `project` (e.g., `"LOW"`) or `cwd` (workspace root) on MCP calls to target a project, or `all_projects: true` where supported. (When using the CLI inside a registered project directory or a directory with `.ptm-project`, `ptm` auto-detects the active project; override with `-p <KEY>` or `--all-projects`.)
   - Tasks have globally unique keys like `LOW-42`. Inside an active project, bare numbers like `42` also resolve to `LOW-42`.
2. **Subtasks (`parent`) vs. Dependencies (`depends_on`) vs. References (`ptm_ref_add`)**:
   - **Subtasks (`parent_id`)**: Decompose broad goals into small, **atomic leaf tasks**.
     - **Leaf tasks** (no non-cancelled children) are the only directly actionable tasks.
     - **Composite parent tasks** (tasks with children) automatically track rollup progress (`children_done / children_total`), bubble `in_progress` up when a child starts, and auto-complete when the last open child finishes (unless flagged `needs_update`).
   - **Dependencies (`depends_on`)**: Blocking execution order (`B` cannot start until `A` is `done`).
     - Ancestor dependencies inherit top-down: if a parent depends on `A`, all of its subtasks are blocked until `A` is `done`.
     - Only `done` satisfies a dependency. If `A` is **cancelled**, `B` stays blocked until someone removes the dependency (`ptm_dep_remove` / `ptm dep rm B --on A`) or reopens `A`. `ptm_cancel` (`ptm cancel`) lists affected dependents, and `ptm_lint` (`ptm lint`) reports them as `DEPENDENCY_CANCELLED`.
     - Deleting a task removes its dependency edges, so its dependents may become ready. `ptm_delete` (`ptm delete`) lists them.
     - Deadlocks/cycles across both subtasks and dependencies are rejected automatically.
   - **References (`ptm_ref_add` / `ptm ref add`)**: Non-blocking typed links (`related`, `see_also`, `supersedes`, `informed_by`, `duplicates`) with an optional `note`.
3. **Ownership (`for: agent` vs `for: user`)**:
   - Every task has `owner_role`: `agent` (default) or `user`.
   - **`for: user` tasks** (especially `decision` and `question` tasks) belong to the human user. **Never** implement or unilaterally close a `for: user` task. Present it to the user clearly and record their answer once they respond.
4. **Recursive Staleness (`needs_update`)**:
   - When code changes invalidate an existing plan or task spec, flag that task with `ptm_flag_update` (or CLI `ptm flag-update <id> --reason "..."`).
   - Flagging a parent **recursively flags all non-terminal children** (`needs_update_source = propagated`), recording the originating ancestor so the whole affected subtree is held back until refreshed.

---

## 2. Recommended Agent Session Loop

1. **Orient yourself**:
   - MCP: call `ptm_status` and `ptm_next` (passing `project` or `cwd`).
   - CLI fallback: `ptm status --json && ptm next --json`.
2. **Check `blocking_user` and `needs_update` first**:
   - If `blocking_user` is non-empty, present those `for: user` questions/tasks to the user (include which downstream tasks they unblock and any options from `description`) and wait for their answer—or pick an unblocked `ready_agent` task in parallel if one exists.
   - If a task you are about to work on (or a parent area affected by recent edits) is flagged `needs_update`, inspect it with `ptm_context` (`ptm context <id>`), update its description/acceptance criteria/subtasks to match the new code, and clear the flag (`ptm_update` with `clear_update: true`, or `ptm_clear_update` with `recursive: true`).
3. **Load full context in one call**:
   - MCP: call `ptm_context` with `{"task": "LOW-42"}`.
   - CLI fallback: `ptm context LOW-42 --json`.
   - `context` returns the task, ancestor chain, direct subtasks, own + inherited dependencies (including the recorded `resolution` of completed prerequisites/decisions!), downstream dependents, references, and comments.
4. **Execute atomically**:
   - MCP: call `ptm_start` (`{"task": "LOW-42"}`), implement and verify, then call `ptm_done` (`{"task": "LOW-42", "resolution": "Implemented X in foo.go; tests pass."}`).
   - CLI fallback: `ptm start LOW-42` ... `ptm done LOW-42 --resolution "Implemented X in foo.go; tests pass."`.
   - `done` refuses tasks that are already `done` or `cancelled`; use `ptm_update` (`resolution`) to amend a resolution, or `ptm_reopen` first.
5. **Maintain the graph as you code**:
   - If your code change breaks assumptions in another planned task, flag it with `ptm_flag_update` (`{"task": "LOW-55", "reason": "Parser AST node changed to SideTable; update lowering plan"}`).
   - If you discover new bugs/follow-ups, add atomic tasks (`ptm_add`) instead of burying them in comments.
   - If a task turns out to be too big, break it up immediately with `ptm_split` (`{"task": "LOW-42", "subtasks": ["Step A", "Step B"], "chain": true}`).

---

## 3. Handling `for: user` Tasks & Decisions

- Create a user decision or manual user task:
  - MCP: `ptm_add` with `{"title": "Choose concurrency model", "owner_role": "user", "kind": "decision", "description": "Options: 1) 1:1 OS threads 2) M:N green threads"}`
- Inspect all open user tasks sorted by downstream impact:
  - MCP: `ptm_user_queue` (CLI fallback: `ptm user-queue --json`)
- **Guardrail**: As `agent`, these fail with `GUARDRAIL_USER_TASK` (CLI exit code `5`) on a `for: user` task: `ptm_start`, `ptm_done`, `ptm_resolve` without `by_user: true`, `ptm_cancel`, `ptm_delete`, reassigning via `ptm_update` (`owner_role: "agent"`), and `complete_children` / `cancel` / `delete` with `cascade: true` on a parent whose subtree contains open user tasks.
- Only pass `by_user: true` (CLI `--by-user` or `--actor user`) after the user has actually answered. The activity log records `recorded_by: agent` when an agent resolves on the user's behalf.
- **When the user answers in conversation**, record their decision/completion immediately:
  - MCP: `ptm_resolve` with `{"task": "LOW-12", "by_user": true, "resolution": "Use 1:1 OS threads with structured scope."}`
  - CLI fallback: `ptm resolve LOW-12 --by-user --resolution "Use 1:1 OS threads with structured scope."`
  - `resolve` marks the task `done`, saves `resolution`, auto-completes eligible parents, and outputs `newly_unblocked` tasks! (The user can also resolve items directly in the local Web UI via `ptm serve`.)

---

## 4. Handling `needs_update` Staleness

- **Flag a task + all non-terminal descendants recursively**:
  - MCP: `ptm_flag_update` with `{"task": "LOW-30", "reason": "Arena moved to std/core/arena.ll"}` (CLI fallback: `ptm flag-update LOW-30 --reason "..."`)
  - Useful options:
    - `include_done` (`--include-done`): also flag already-completed descendants that must be revisited.
    - `cascade_dependents` (`--cascade-dependents`): also flag downstream tasks that depend on this subtree.
- **View stale work grouped by originating ancestor**:
  - MCP: `ptm_stale` (CLI fallback: `ptm stale --json`)
- **Refresh and clear**:
  - Single task refresh: `ptm_update` with `{"task": "LOW-31", "description": "Updated implementation plan...", "file_refs": ["std/core/arena.ll"], "clear_update": true}`
  - Clear an entire refreshed subtree (automatically preserves independent `direct` flags on children unless `force_all: true` is passed): `ptm_clear_update` with `{"task": "LOW-30", "recursive": true, "note": "Reviewed and aligned with new Arena API"}`

---

## 5. Atomicity Best Practices

Keep every leaf task **as atomic as possible**—ideally one focused change verifiable in a single pass:
- Write an imperative `title` ("Fix NaN != handling in emitBinaryOp", not "LLVM work").
- Fill `acceptance_criteria` (`--accept`) with the exact test or command proving completion.
- Attach exact file/symbol pointers with `file_refs` (`--files "internal/codegen/llvmgen.go:emitBinaryOp"`).
- Optionally set `difficulty` (`trivial|easy|medium|hard|expert`) when creating/updating tasks, and filter with `ptm_ready` or `ptm_list` (`difficulty: "trivial"`, etc.) to match tasks to the right effort level (pass `difficulty: "none"` on `ptm_update` to clear).
- If a leaf has >5 files or multiple independent deliverables, split it with `ptm_split` (`chain: true`).
- Run `ptm_lint` (`ptm lint`) periodically to catch oversized leaves, cancelled dependencies, and empty user decisions.

---

## 6. JSON Envelope & Exit Codes

Every CLI `--json` command (and MCP `isError: true` error payload) uses:
- Success (CLI `--json`): `{"ok": true, "data": ...}`
- Error: `{"ok": false, "error": {"code": "...", "message": "...", "hint": "..."}}`

CLI exit codes:
- `0`: Success
- `1`: General/internal error
- `2`: Invalid usage or validation error
- `3`: Not found (project or task key)
- `4`: Conflict (dependency cycle, duplicate key, or `--expected-version` mismatch). Reopening a cancelled task is also rejected if it would bring back a cycle.
- `5`: Workflow guardrail triggered (`GUARDRAIL_USER_TASK`, `GUARDRAIL_NEEDS_UPDATE`, `GUARDRAIL_COMPOSITE_TASK`, `GUARDRAIL_BLOCKED_TASK`)

---

## 7. MCP Server Mode

`ptm mcp` is the **primary agent interface** to `ptm`, exposing a Model Context Protocol (MCP) JSON-RPC 2.0 server over stdio. Because the host application launches the MCP server outside per-command workspace sandboxes, agents in any workspace can read and update `~/.local/share/ptm/ptm.db` via structured MCP tools without needing filesystem access to `~/.local/share/ptm`.

- **Project resolution**: Pass `project` (key/slug) or `cwd` (workspace path) on tool calls, or start the server with `-p <KEY>` / `--cwd <PATH>`. Precedence is: explicit `project` -> explicit `cwd` -> server `-p` -> server `--cwd` (or process working directory).
- **Guardrails**: MCP runs with `--actor` (default `agent`) and enforces the exact same `for: user`, `needs_update`, composite-parent, blocked-dependency, and cycle guardrails as the CLI (returning `isError: true` with the structured `error.code` and `hint`).
- **Tools, resources & prompts**: All CLI workflows are available as `ptm_*` tools (`ptm_status`, `ptm_next`, `ptm_ready`, `ptm_context`, `ptm_add`, `ptm_start`, `ptm_done`, `ptm_resolve`, `ptm_flag_update`, etc.), alongside `ptm://guide`, `ptm://projects`, `ptm://schema`, `ptm://project/{key}`, and `ptm://task/{key}` resources, plus `ptm_session_start` and `ptm_guide` prompts.
- **Rebuilds**: After `make install`, refresh/restart `ptm` in your MCP host settings so the running `ptm mcp` process picks up the new binary.

Example MCP client configuration (e.g., Antigravity `~/.gemini/config/mcp_config.json`; use the full path to `~/.local/bin/ptm` so GUI hosts find it reliably):

```json
{
  "mcpServers": {
    "ptm": {
      "command": "/path/to/.local/bin/ptm",
      "args": ["mcp"]
    }
  }
}
```
