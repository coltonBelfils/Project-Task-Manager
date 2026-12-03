## Project Task Tracking (ptm)

This repository uses `ptm` for tasks, dependencies, project notes, and decisions that need the user.
- **Use the `ptm` MCP server (`ptm_*` tools)**, passing `project` or `cwd`. Fall back to the `ptm` CLI with `--json` only if no MCP server is configured.
- Start every session with `ptm_next`. Follow its pinned notes, and raise `blocking_user` decisions with the user early. If you have not read it yet, read `ptm_guide`; it is short.
- Planned work: `ptm_start` (read the context it returns) → work → `ptm_done` with a `resolution` the next session can rely on (what changed, where, how verified) and `file_refs`.
- Small unplanned work: `ptm_done {title, resolution}` logs it in one call. Don't plan what you are about to finish in minutes.
- Need the user to decide something? `ptm_ask {question, context, options, blocks}`, then ask them, and record their answer with `ptm_resolve {by_user: true}`. Never answer, cancel or route around a `for: user` task yourself.
- When code changes invalidate planned tasks, `ptm_update {task, flag_stale: "what changed"}`, and check the `possibly_stale` tasks that `ptm_done` reports.
- Record durable project facts that are not tasks (conventions, gotchas, how to test or release) with `ptm_note`.
- If ptm itself got in your way (extra calls, a confusing parameter or error, something missing), send one `ptm_feedback {category, summary, tool, suggestion}`.
