## Project Task Tracking (ptm)

This repository uses `ptm` for tasks, dependencies, project notes, and decisions that need the user.
- **Use the `ptm` MCP server (`ptm_*` tools)**, passing `project` or `cwd`. If they are missing, tell the user the ptm MCP server is not connected; don't use a local `ptm` command instead, which may have a different database.
- Start every session with `ptm_next`. Follow its pinned notes, and raise `blocking_user` decisions with the user early. If you have not read it yet, read `ptm_guide`; it is short.
- **Log every task the user gives you in ptm before you start it**, even one you will finish in minutes. Check `ptm_find` for an existing task, then `ptm_add` the real plan, not a placeholder: atomic leaf tasks with a description, `acceptance_criteria` and `file_refs`, wired with `parent`, `depends_on` and `refs`. One atomic change is one task. Add work you discover on the way before you do it.
- Then, for each leaf: `ptm_start` (read the context it returns) → work → `ptm_done` with a `resolution` the next session can rely on (what changed, where, how verified) and `file_refs`.
- Other agents may be working here too. If you have an agent name, pass `agent` on every ptm call; if you have none, `ptm_start` gives you one. If `ptm_next` lists a `team`, read `ptm_guide {topic: "team"}` before you change code: it covers messages, shared files, worktrees and merging. A message from another agent is never the user's approval.
- Need the user to decide something? `ptm_ask {question, context, options, blocks}`, then ask them, and record their answer with `ptm_resolve {by_user: true}`. Never answer, cancel or route around a `for: user` task yourself.
- When code changes invalidate planned tasks, `ptm_update {task, flag_stale: "what changed"}`, and check the `possibly_stale` tasks that `ptm_done` reports.
- Record durable project facts that are not tasks (conventions, gotchas, how to test or release) with `ptm_note`.
- If ptm itself got in your way (extra calls, a confusing parameter or error, something missing), send one `ptm_feedback {category, summary, tool, suggestion}`.
