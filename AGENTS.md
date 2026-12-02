## Project Task Tracking (ptm)

This repository uses `ptm` (project `PTM`) as its task & dependency source of truth — the same tool this repository builds.
- **Always use the `ptm` MCP server (`ptm_*` tools)** with `project: "PTM"` (or `cwd`) instead of running `ptm` in the shell (workspace sandboxes block direct CLI access to `~/.local/share/ptm/ptm.db`). Fall back to the CLI (`--json`) only if no MCP server is configured.
- Start each session with `ptm_next` (`project: "PTM"`). Follow its pinned notes. Read `ptm_guide` if you have not yet.
- Planned work: `ptm_start` (read the context it returns) → work → `ptm_done` with a `resolution` and `file_refs`. Log small unplanned fixes with `ptm_done {title, resolution}`.
- Never execute or close `for: user` tasks yourself: present them clearly to the user and record answers via `ptm_resolve` (`by_user: true`, `resolution: "..."`; `ptm_next {section: "user"}` lists them). Use `ptm_ask` when you need a new decision from the user.
- When code changes invalidate planned tasks, call `ptm_update {task, flag_stale: "reason"}` (flags all open subtasks), and check the `possibly_stale` tasks `ptm_done` reports.
- Record durable facts about this repo that are not tasks with `ptm_note`.
- The `ptm` MCP server and `ptm` on your PATH use the installed `~/.local/bin/ptm` build, not necessarily this working tree; run `go run ./cmd/ptm` or `make build` (→ `bin/ptm`) to exercise in-progress changes.

### Working on ptm with ptm
- Track tasks with the `ptm` MCP server (backed by the installed `~/.local/bin/ptm` binary against the real task database). Don't point a freshly built `bin/ptm` or `go run ./cmd/ptm` at that database until the change is done and tested: a buggy build or a schema migration could damage the `PTM` task graph and every other project's tasks. Set `PTM_DB` to a scratch file when trying out in-progress changes.
- `make test` and `make vet` must pass before you call `ptm_done` on a task. Tests use temp databases (`t.TempDir()`); keep it that way, and never point a test at the real database.
- `ptm_guide` (and `ptm guide`) print the embedded `docs/AGENT_GUIDE.md`. When you change CLI or MCP behavior, update that guide (and `README.md`) in the same task.
- When you finish work that changes ptm (code, embedded docs, or migrations) and `make test` passes, offer to run `make install` so the installed `ptm` picks up the change (and remind the user to refresh/restart the `ptm` MCP server afterward so it picks up the rebuilt binary). Run `make install` only after the user says yes; it replaces the binary that every project's agents use.
