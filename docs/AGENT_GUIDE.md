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
     - **Composite parent tasks** (tasks with children) automatically track rollup progress (`children_done / children_total`), bubble `in_progress` up when a child starts, and auto-complete when the last open child finishes (unless flagged `needs_update`, externally blocked, or owned by the user). Adding a child to a `done` parent reopens it. Write replies report both under `auto_completed` and `reopened`.
   - **Dependencies (`depends_on`)**: Blocking execution order (`B` cannot start until `A` is `done`).
     - Ancestor dependencies inherit top-down: if a parent depends on `A`, all of its subtasks are blocked until `A` is `done`. Placing a task under a parent therefore also gives it the parent's blockers. And a dependency **on** a composite task means waiting for everything under it. `ptm_why_blocked` explains the chain (see §9).
     - Only `done` satisfies a dependency. If `A` is **cancelled**, `B` stays blocked until someone removes the dependency (`ptm_dep_remove` / `ptm dep rm B --on A`) or reopens `A`. `ptm_cancel` (`ptm cancel`) lists affected dependents, and `ptm_lint` (`ptm lint`) reports them as `DEPENDENCY_CANCELLED`.
     - Deleting a task removes its dependency edges, so its dependents may become ready. `ptm_delete` (`ptm delete`) lists them.
     - Deadlocks/cycles across both subtasks and dependencies are rejected automatically.
   - **References (`ptm_ref_add` / `ptm ref add` or inline `refs`)**: Non-blocking typed links (`related`, `see_also`, `supersedes`, `informed_by`, `duplicates`) with an optional `note`. You can also pass `refs: [{to, relation_type?, note?}]` inline on `ptm_add`, `ptm_update`, `ptm_batch_add`, and rich `ptm_split` subtasks.
3. **Ownership (`for: agent` vs `for: user`)**:
   - Every task has `owner_role`: `agent` (default) or `user`.
   - **`for: user` tasks** (especially `decision` and `question` tasks) belong to the human user. **Never** implement or unilaterally close a `for: user` task. Present it to the user clearly and record their answer once they respond.
4. **Recursive Staleness (`needs_update`)**:
   - When code changes invalidate an existing plan or task spec, flag that task with `ptm_flag_update` (or CLI `ptm flag-update <id> --reason "..."`).
   - Flagging a parent **recursively flags all non-terminal children** (`needs_update_source = propagated`), recording the originating ancestor so the whole affected subtree is held back until refreshed.

---

## 2. Recommended Agent Session Loop

1. **Orient yourself**:
   - MCP: call `ptm_status` and `ptm_next` (passing `project` or `cwd`). `ptm_status` and `ptm_project_list` include both overall counts (`total_tasks`, `open_tasks`) and leaf-only actionability counts (`total_leaves`, `open_leaves`, `ready_leaves`, `done_leaves`, `composite_tasks`, `due_for_review`).
   - `ptm_next` returns compact tasks. Its `due_for_review` section lists blocked tasks whose review date has passed. For each one, unblock it, push the date, or cancel it (see §10).
   - For an overview of the hierarchy, call `ptm_tree` (compact by default; add `max_depth` / `status` filters).
   - CLI fallback: `ptm status --json && ptm next --json` (and `ptm tree --compact --max-depth 2 --json`).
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
   - `start` is recommended because it shows other agents and the user what is in progress, but it is not required. `done` works straight from `todo` and enforces the same checks either way: unfinished dependencies (own or inherited), external blocks on the task or an ancestor, `needs_update` (unless `ack_stale`), open children (unless `complete_children`), and `for: user` ownership.
   - If the code landed somewhere other than the task's `file_refs`, pass the real paths with `file_refs` on `ptm_done` (CLI `--file-ref`). When the project has a `root_path`, `done` warns about listed files that do not exist.
   - To close many finished tasks, use `ptm_batch_done` (CLI `ptm done A B C`), not one call per task.
   - `done` refuses tasks that are already `done` or `cancelled`; use `ptm_update` (`resolution`) to amend a resolution, or `ptm_reopen` first.
5. **Maintain the graph as you code**:
   - If your code change breaks assumptions in another planned task, flag it with `ptm_flag_update` (`{"task": "LOW-55", "reason": "Parser AST node changed to SideTable; update lowering plan"}`).
   - If you discover new bugs/follow-ups, add atomic tasks (`ptm_add`) instead of burying them in comments. When creating a multi-task plan or epic graph at once, use `ptm_batch_add` with symbolic `tmp_id` values (`parent: "@epic"`, `depends_on: ["@step1"]`, `refs: [{to: "@spec"}]`) to create and wire the entire graph in one atomic transaction.
   - If a task turns out to be too big, break it up immediately with `ptm_split` (`{"task": "LOW-42", "subtasks": ["Step A", "Step B"], "chain": true}` or rich objects `{"title": "Step A", "description": "...", "acceptance_criteria": "...", "difficulty": "easy", "file_refs": [...], "tags": [...], "depends_on": [...], "refs": [...]}`).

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
- **Partial answers**: there is no partial resolution. If the user answers only part of a decision, split it with `ptm_split` (or add children under it), resolve the parts that were answered with `ptm_resolve` (`by_user: true`), and leave the rest open. A `for: user` parent is never auto-completed when its children finish. It shows up in `ptm_user_queue` until the user resolves it.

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
- Run `ptm_lint` (`ptm lint`) periodically to catch oversized leaves, cancelled dependencies, empty user decisions, leaves blocked only by where they sit (`INHERITED_BLOCK`), and blocks with no review date (`BLOCKED_NO_REVIEW_DATE`) or a passed one (`BLOCK_DUE_FOR_REVIEW`).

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
- `6`: Authentication or permission (`UNAUTHORIZED`: missing, invalid, revoked or expired API token, or a disabled user; `ACCESS_DENIED`: an admin-only action), from `ptm user` / `ptm token` and the HTTP server

---

## 7. MCP Server Mode

`ptm mcp` is the **primary agent interface** to `ptm`, exposing a Model Context Protocol (MCP) JSON-RPC 2.0 server over stdio. Because the host application launches the MCP server outside per-command workspace sandboxes, agents in any workspace can read and update `~/.local/share/ptm/ptm.db` via structured MCP tools without needing filesystem access to `~/.local/share/ptm`.

- **Project resolution**: Pass `project` (key/slug) or `cwd` (workspace path) on tool calls, or start the server with `-p <KEY>` / `--cwd <PATH>`. Precedence is: explicit `project` -> explicit `cwd` -> server `-p` -> server `--cwd` (or process working directory).
- **Guardrails**: MCP runs with `--actor` (default `agent`) and enforces the exact same `for: user`, `needs_update`, composite-parent, blocked-dependency, and cycle guardrails as the CLI (returning `isError: true` with the structured `error.code` and `hint`).
- **Tools, resources & prompts**: All CLI workflows are available as `ptm_*` tools (`ptm_status`, `ptm_next`, `ptm_ready`, `ptm_tree` with `compact`/`max_depth`/`status`, `ptm_context`, `ptm_why_blocked`, `ptm_add`, `ptm_batch_add`, `ptm_split`, `ptm_start`, `ptm_done`, `ptm_batch_done`, `ptm_update`, `ptm_batch_update`, `ptm_resolve`, `ptm_flag_update`, etc.), alongside `ptm://guide`, `ptm://projects`, `ptm://schema`, `ptm://project/{key}`, and `ptm://task/{key}` resources, plus `ptm_session_start` and `ptm_guide` prompts.
- **Reply sizes**: write tools reply with a short summary and side effects, and list tools return compact, paged results. See §8.
- **Rebuilds**: After `make install`, refresh/restart `ptm` in your MCP host settings so the running `ptm mcp` process picks up the new binary.
- **Remote (HTTP) servers**: `ptm mcp --http ADDR` (or the AWS Lambda deployment in `deploy/aws`) serves the same tools over MCP Streamable HTTP at `POST /mcp`. The tools, guardrails and replies are identical. The server cannot see your filesystem, so `cwd` only resolves when it exactly matches a registered project path: on a hosted server, prefer passing `project`.
- **Users and isolation**: every project belongs to one user, and a server shows each caller only their own projects. Remote requests authenticate with a per-user API token (`Authorization: Bearer ptm_...`; a bad token gets HTTP 401 `UNAUTHORIZED`). Another user's project or task is reported as `NOT_FOUND`, exactly like one that does not exist, and `all_projects` covers only your own. Two users can use the same project key, so a key names *your* project. Your actions are attributed to your user, and the actor name defaults to your handle. Locally, everything runs as the built-in `local` user. People (not agents) manage accounts with `ptm user` and `ptm token` (`--remote URL` for a hosted server). If a tool says a project you expect does not exist on a remote server, check which user your token belongs to (`ptm user me --remote URL`) rather than creating a duplicate.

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

Remote HTTP client configuration (a per-user token: `ptm token create`, or ask the server's admin):

```json
{
  "mcpServers": {
    "ptm-remote": {
      "type": "http",
      "url": "https://<host>/mcp",
      "headers": { "Authorization": "Bearer <token>" }
    }
  }
}
```

---

## 8. Keeping Replies Small

MCP replies cost context, so ptm returns as little as it can by default:
- **Write tools** (`ptm_add`, `ptm_update`, `ptm_start`, `ptm_done`, `ptm_resolve`, `ptm_block`, `ptm_unblock`, `ptm_cancel`, `ptm_reopen`, `ptm_move`, `ptm_split`, `ptm_batch_*`) return `{key, title, status, effective_state, blocked_by, version}` plus **side effects** on other tasks: `auto_completed`, `reopened`, `cancelled`, `newly_unblocked`, `newly_blocked`, `flagged_stale`, and `warnings`. They do not echo back the text you just sent. Pass `verbose: true` to get the full task as well.
- **List tools** (`ptm_list`, `ptm_ready`, `ptm_search`) return compact tasks in `{tasks, total, returned, truncated}`. Page with `limit`/`offset`, pick fields with `fields: ["description", "acceptance_criteria"]` (`key` is always included), or pass `compact: false` for full tasks.
- `ptm_tree`, `ptm_next` and `ptm_stale` are compact by default (`compact: false` for full tasks). `ptm_next` keeps `description` on user items so you can present the options.
- `ptm_search` matches whole words by default, so `go` will not match `good` or every `*.go` path. Use `match: "prefix"` or `match: "substring"` when you need looser matching.
- Use `ptm_context` when you need everything about one task. Don't use list calls for that.

---

## 9. Inherited Blocks & `ptm_why_blocked`

A task can be blocked without any dependency of its own:
- **Inherited from an ancestor**: a parent's `depends_on` applies to every task under it, and so does an external block on the parent. Moving or adding a task under such a parent blocks it; the reply says so in `newly_blocked` and in `warnings`.
- **Dependency on a composite**: depending on an epic means waiting for all of its open descendants, including any deferred or unrelated work under it.

`ptm_why_blocked` (`ptm why-blocked <id>`) lists the direct reasons (`dependency`, `inherited_dependency` with `via`, `external_block`, `ancestor_external_block`, `needs_update`). It also lists the **root blockers** at the bottom of each chain (kind `ready`, `in_progress`, `for_user`, `external_block`, `needs_update` or `cancelled`), with the path from the task to each. `only_inherited: true` means the task is blocked only because of where it sits in the tree. If that wasn't intended, move it (`ptm_move`), or move the dependency down to the specific subtasks that need it. `ptm_lint` reports such cases once per ancestor dependency as `INHERITED_BLOCK`. `blocked_by` in compact tasks shows inherited blockers as `KEY (via ANCESTOR)`.

---

## 10. Deferring Work & Partial Decisions

ptm has no "deferred" status, because deferred work tends to be forgotten. Postponed tasks stay open and visible, and something brings them back:
- **Deferred until other work is done**: add a dependency on that work (`ptm_dep_add`), for example a milestone or "after launch" task or epic. The task shows as blocked and becomes ready on its own when the milestone is done.
- **Deferred until a date**: block it with a reason and a review date: `ptm_block` `{"task": "NG-47", "reason": "Postponed until v2 planning", "review_after": "2027-01-15"}` (CLI `ptm block NG-47 --reason "..." --review-after 2027-01-15`). After that date it appears in `ptm_next`'s `due_for_review`. Then unblock it, push the date (`ptm_update` `review_after`), or cancel it. Unblocking clears the date.
- **Partially answered decisions**: split the decision and resolve the answered part (see §3).
- `ptm_lint` flags blocks with no review date (`BLOCKED_NO_REVIEW_DATE`) and passed review dates (`BLOCK_DUE_FOR_REVIEW`).

---

## 11. Replanning Many Tasks

When a plan changes broadly (a stack switch, a redesign):
1. Flag the affected subtrees: `ptm_flag_update` `{"task": "NG-10", "reason": "Moving from Go to Workers"}` (add `cascade_dependents: true` to reach dependents). Flagged tasks drop out of `ready` until refreshed.
2. Rewrite them in one call with `ptm_batch_update`: `{"items": [{"task": "NG-11", "title": "...", "description": "...", "file_refs": [...], "clear_update": true}, ...]}`. The whole batch is atomic, and an error names the failing item (`item 3 (NG-14): ...`).
3. Restructure with `ptm_move` / `ptm_split`, and add new work with `ptm_batch_add`. Cancel obsolete tasks with `ptm_cancel`, then check `ptm_lint` for `DEPENDENCY_CANCELLED` and `INHERITED_BLOCK`.
4. Close work that is already finished with `ptm_batch_done` `{"items": [{"task": "NG-20", "resolution": "..."}, ...]}`. Items apply in order, so put a dependency before the tasks that depend on it.
