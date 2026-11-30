# `ptm` — Project Todo Manager Agent Guide

`ptm` is the SQLite-backed source of truth for multi-project task tracking across AI agents and the human user.
Always pass `--json` when parsing output programmatically, or omit `--json` for compact human/agent-readable summaries.

---

## 1. Mental Model

1. **Projects & Short Keys**:
   - Each project has an uppercase key (e.g., `LOW`, `PTM`), a slug, and an optional `root_path`.
   - When you run `ptm` inside a registered project directory (or a directory with a `.ptm-project` file), `ptm` auto-detects the active project. Override anytime with `-p <KEY>` or query across everything with `--all-projects`.
   - Tasks have globally unique keys like `LOW-42`. Inside an active project, bare numbers like `42` also resolve to `LOW-42`.
2. **Subtasks (`--parent`) vs. Dependencies (`--depends-on`) vs. References (`ptm ref`)**:
   - **Subtasks (`parent_id`)**: Decompose broad goals into small, **atomic leaf tasks**.
     - **Leaf tasks** (no non-cancelled children) are the only directly actionable tasks.
     - **Composite parent tasks** (tasks with children) automatically track rollup progress (`children_done / children_total`), bubble `in_progress` up when a child starts, and auto-complete when the last open child finishes (unless flagged `needs_update`).
   - **Dependencies (`depends_on`)**: Blocking execution order (`B` cannot start until `A` is `done`).
     - Ancestor dependencies inherit top-down: if a parent depends on `A`, all of its subtasks are blocked until `A` is `done`.
     - Only `done` satisfies a dependency. If `A` is **cancelled**, `B` stays blocked until someone removes the dependency (`ptm dep rm B --on A`) or reopens `A`. `ptm cancel` lists the affected dependents, and `ptm lint` reports them as `DEPENDENCY_CANCELLED`.
     - Deleting a task removes its dependency edges, so its dependents may become ready. `ptm delete` lists them.
     - Deadlocks/cycles across both subtasks and dependencies are rejected automatically.
   - **References (`ptm ref add`)**: Non-blocking typed links (`related`, `see_also`, `supersedes`, `informed_by`, `duplicates`) with an optional note.
3. **Ownership (`for: agent` vs `for: user`)**:
   - Every task has `owner_role`: `agent` (default) or `user`.
   - **`for: user` tasks** (especially `decision` and `question` tasks) belong to the human user. **Never** implement or unilaterally close a `for: user` task. Present it to the user clearly and record their answer once they respond.
4. **Recursive Staleness (`needs_update`)**:
   - When code changes invalidate an existing plan or task spec, flag that task with `ptm flag-update <id> --reason "..."`.
   - Flagging a parent **recursively flags all non-terminal children** (`needs_update_source = propagated`), recording the originating ancestor so the whole affected subtree is held back until refreshed.

---

## 2. Recommended Agent Session Loop

1. **Orient yourself**:
   ```bash
   ptm status --json
   ptm next --json
   ```
2. **Check `blocking_user` and `needs_update` first**:
   - If `blocking_user` is non-empty, present those `for: user` questions/tasks to the user (include which downstream tasks they unblock and any options from `description`) and wait for their answer—or pick an unblocked `ready_agent` task in parallel if one exists.
   - If a task you are about to work on (or a parent area affected by recent edits) is flagged `needs_update`, inspect it with `ptm context <id>`, update its description/acceptance criteria/subtasks to match the new code, and clear the flag (`ptm update <id> --clear-update` or `ptm clear-update <id> --recursive`).
3. **Load full context in one call**:
   ```bash
   ptm context LOW-42 --json
   ```
   `context` returns the task, ancestor chain, direct subtasks, own + inherited dependencies (including the recorded `resolution` of completed prerequisites/decisions!), downstream dependents, references, and comments.
4. **Execute atomically**:
   ```bash
   ptm start LOW-42
   # ... implement and verify ...
   ptm done LOW-42 --resolution "Implemented X in foo.go; tests pass."
   ```
   `ptm done` refuses tasks that are already `done` or `cancelled`; use `ptm update <id> --resolution "..."` to amend a resolution, or `ptm reopen` first.
5. **Maintain the graph as you code**:
   - If your code change breaks assumptions in another planned task:
     ```bash
     ptm flag-update LOW-55 --reason "Parser AST node changed to SideTable; update lowering plan"
     ```
   - If you discover new bugs/follow-ups, add atomic tasks (`ptm add ...`) instead of burying them in comments.
   - If a task turns out to be too big, break it up immediately:
     ```bash
     ptm split LOW-42 --into "Step A" --into "Step B" --chain
     ```

---

## 3. Handling `for: user` Tasks & Decisions

- Create a user decision or manual user task:
  ```bash
  ptm add "Choose concurrency model" --for user --kind decision --desc "Options: 1) 1:1 OS threads 2) M:N green threads"
  ```
- Inspect all open user tasks sorted by downstream impact:
  ```bash
  ptm user-queue --json
  ```
- **Guardrail**: As `agent`, these fail with exit code `5` (`GUARDRAIL_USER_TASK`) on a `for: user` task: `ptm start`, `ptm done`, `ptm resolve` without `--by-user`, `ptm cancel`, `ptm delete`, reassigning it with `ptm update --for agent`, and `--complete-children` / `cancel` / `delete --cascade` on a parent whose subtree contains open user tasks.
- Only pass `--by-user` (or `--actor user`) after the user has actually answered. The activity log records `recorded_by: agent` when an agent resolves on the user's behalf.
- **When the user answers in conversation**, record their decision/completion immediately:
  ```bash
  ptm resolve LOW-12 --by-user --resolution "Use 1:1 OS threads with structured scope."
  ```
  `ptm resolve` marks the task `done`, saves `resolution`, auto-completes eligible parents, and outputs `newly_unblocked` tasks! (The user can also resolve items directly in the local Web UI via `ptm serve`.)

---

## 4. Handling `needs_update` Staleness

- **Flag a task + all non-terminal descendants recursively**:
  ```bash
  ptm flag-update LOW-30 --reason "Arena moved to std/core/arena.ll"
  ```
  Useful flags:
  - `--include-done`: also flag already-completed descendants that must be revisited.
  - `--cascade-dependents`: also flag downstream tasks that depend on this subtree.
- **View stale work grouped by originating ancestor**:
  ```bash
  ptm stale --json
  ```
- **Refresh and clear**:
  - Single task refresh:
    ```bash
    ptm update LOW-31 --desc "Updated implementation plan..." --files "std/core/arena.ll" --clear-update
    ```
  - Clear an entire refreshed subtree (automatically preserves independent `direct` flags on children unless `--force-all` is passed):
    ```bash
    ptm clear-update LOW-30 --recursive --note "Reviewed and aligned with new Arena API"
    ```

---

## 5. Atomicity Best Practices

Keep every leaf task **as atomic as possible**—ideally one focused change verifiable in a single pass:
- Write an imperative `title` ("Fix NaN != handling in emitBinaryOp", not "LLVM work").
- Fill `--accept` (`acceptance_criteria`) with the exact test or command proving completion.
- Attach exact file/symbol pointers with `--files "internal/codegen/llvmgen.go:emitBinaryOp"`.
- Optionally set `--difficulty trivial|easy|medium|hard|expert` when creating/updating tasks, and filter with `ptm ready --difficulty ...` or `ptm list --difficulty ...` to match tasks to the right effort level (pass `--difficulty none` on `update` to clear).
- If a leaf has >5 files or multiple independent deliverables, split it with `ptm split <id> --into ... [--chain]`.
- Run `ptm lint` periodically to catch oversized leaves, cancelled dependencies, and empty user decisions.

---

## 6. JSON Envelope & Exit Codes

Every `--json` command prints:
- Success: `{"ok": true, "data": ...}`
- Error: `{"ok": false, "error": {"code": "...", "message": "...", "hint": "..."}}`

Exit codes:
- `0`: Success
- `1`: General/internal error
- `2`: Invalid usage or validation error
- `3`: Not found (project or task key)
- `4`: Conflict (dependency cycle, duplicate key, or `--expected-version` mismatch). Reopening a cancelled task is also rejected if it would bring back a cycle.
- `5`: Workflow guardrail triggered (`GUARDRAIL_USER_TASK`, `GUARDRAIL_NEEDS_UPDATE`, `GUARDRAIL_COMPOSITE_TASK`, `GUARDRAIL_BLOCKED_TASK`)
