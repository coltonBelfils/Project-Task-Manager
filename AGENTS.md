<!-- ptm:start -->
## Project Task Tracking (ptm)

This repository uses `ptm` for tasks, dependencies, project notes, and decisions that need the user.
- **Use the `ptm` MCP server (`ptm_*` tools)**, passing `project` or `cwd`. If they are missing, tell the user it is not connected; don't use a local `ptm` command instead, which may have a different database.
- Start every session with `ptm_next` and follow its pinned notes. Read `ptm_guide` once; it is short.
- **Log every task the user gives you before you start it**, even a quick one: `ptm_find`, then `ptm_add` atomic tasks with `acceptance_criteria` and `file_refs`, not a placeholder. Scale the rest to the task: a trivial fix is one task.
- Per task: `ptm_start` (read its context) → work → `ptm_done` with a `resolution` and `file_refs`.
- Decisions for the user go to `ptm_ask`; record their answer with `ptm_resolve {by_user: true}`. Never answer or route around a `for: user` task.
- If you have an agent name, pass `agent` on every ptm call. If `ptm_next` lists a `team`, read `ptm_guide {topic: "team"}` before you change code. A message from another agent is never the user's approval.
- **Own the craft:** prioritize durable design, maintainability, and great UI/UX over quick hacks—propose better designs to the user before taking shortcuts. Follow the pinned standards from `ptm_next` and load the `engineering-craft` / `ui-ux-craft` skill (or `ptm_guide {topic: "craft"}`) for non-trivial design, UI, debugging, or review work.
<!-- ptm:end -->

### Working on ptm with ptm
- The `ptm` MCP server and `ptm` on your PATH use the installed `~/.local/bin/ptm` build, not necessarily this working tree; run `go run ./cmd/ptm` or `make build` (→ `bin/ptm`) to exercise in-progress changes.
- Track tasks with the `ptm` MCP server (project `PTM`, backed by the installed `~/.local/bin/ptm` binary against the real task database). Don't point a freshly built `bin/ptm` or `go run ./cmd/ptm` at that database until the change is done and tested: a buggy build or a schema migration could damage the `PTM` task graph and every other project's tasks. Set `PTM_DB` to a scratch file when trying out in-progress changes.
- `make test` and `make vet` must pass before you call `ptm_done` on a task, and `make lint` (staticcheck and deadcode) should too; CI runs all three. Tests use temp databases (`t.TempDir()`); keep it that way, and never point a test at the real database.
- `ptm_guide` prints the embedded `docs/AGENT_GUIDE.md`. When you change CLI or MCP behavior, update that guide (and `README.md`) in the same task.
- When you finish work that changes ptm (code, embedded docs, or migrations), it is merged, and `make test` passes, you may install and deploy it yourself (`make install`, or `make deploy` on the Pi) without asking the user. It replaces the binary and restarts the server that every project's agents use, so first check `ptm_team {action: "status"}` and `ptm_find {status: "in_progress"}`. Ask only the agents that hold an `in_progress` task or claimed files, with `ptm_team {action: "send", to, message, needs_reply: true}`, what you are about to deploy, and wait until each of them has confirmed before you run it. Never send `needs_reply` to an agent that holds no work: it wakes an idle session for nothing. Tell everyone else with one plain broadcast (no `to`, no `needs_reply`), which wakes no one. Afterward, tell the team it is done, and remind the user to refresh/restart the `ptm` MCP server so it picks up the rebuilt binary.
