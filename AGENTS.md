## Project Task Tracking (ptm)

This repository uses `ptm` (project `PTM`) as its task & dependency source of truth — the same tool this repository builds.
- Run `ptm guide` for the full CLI manual and `ptm next --json` at the start of each session.
- Always load `ptm context <KEY> --json` before working on a task.
- Never execute or close `for: user` tasks yourself: present them clearly to the user and record answers via `ptm resolve <KEY> --by-user --resolution "..."` (`ptm user-queue` lists them).
- When code changes invalidate planned tasks, run `ptm flag-update <KEY> --reason "..."` (recursively flags all subtasks).
- The `ptm` on your PATH is the installed build, not necessarily this working tree; use it to track tasks, and run `go run ./cmd/ptm` or `make build` (→ `bin/ptm`) to exercise in-progress changes.

### Working on ptm with ptm
- Track tasks with the installed `ptm` on your PATH, which uses the real task database. Don't point a freshly built `bin/ptm` or `go run ./cmd/ptm` at that database until the change is done and tested: a buggy build or a schema migration could damage the `PTM` task graph and every other project's tasks. Set `PTM_DB` to a scratch file when trying out in-progress changes.
- `make test` and `make vet` must pass before you `ptm done` a task. Tests use temp databases (`t.TempDir()`); keep it that way, and never point a test at the real database.
- `ptm guide` prints the embedded `docs/AGENT_GUIDE.md`. When you change CLI behavior, update that guide (and `README.md`) in the same task.
- When you finish work that changes ptm (code, embedded docs, or migrations) and `make test` passes, offer to run `make install` so the installed `ptm` picks up the change. Run it only after the user says yes; it replaces the binary that every project's agents use.
