---
name: ptm
description: Use when working in a project tracked by ptm (the ptm_* MCP tools), at session start, as soon as the user gives you any work, before and after a task, when you need a decision from the user, when a code change invalidates planned work, or when you learn something about the project that the next session should know.
---

# ptm: memory, planning and user hooks

ptm remembers across sessions what was planned, what was done and why, and what is true about the project. Use the `ptm_*` MCP tools and pass `project` or `cwd`. If they are missing, tell the user the ptm MCP server is not connected; don't use a local `ptm` command instead, which may have a different database.

1. **Orient:** `ptm_next`.
   - Follow its pinned `notes`.
   - Raise `blocking_user` decisions with the user, with their options.
   - Refresh `needs_update` tasks before working on them.
   - Pick from `ready_agent`.
2. **Log first:** put every task the user gives you in ptm before you start it, even one you will finish in minutes. Check `ptm_find` for an existing task, then `ptm_add` the real plan, not a placeholder.
   - Atomic leaves, each with a `description`, `acceptance_criteria` and `file_refs`. One atomic change is one task; several go under a parent in one `ptm_add {tasks: [...]}`.
   - Wire them with `parent`, `depends_on` and `refs`.
   - Add work you discover on the way before you do it. Keep work that is weeks away as coarse epics.
3. **Claim:** `ptm_start {task}`. Read the returned context before changing code: prerequisites and their resolutions, and relevant notes.
4. **Finish:** `ptm_done {task, resolution, file_refs}`. The resolution is what the next session relies on. Check any `possibly_stale` tasks it lists, and flag those whose plan no longer holds: `ptm_update {task, flag_stale: "..."}`.
5. **Already finished without a task?** `ptm_done {title, resolution}` records it. Don't use it to skip logging first.
6. **Need the user:** `ptm_ask {question, context, options, blocks}`, then ask them. When they answer, `ptm_resolve {task, resolution, by_user: true}`. Never answer, cancel, or route around a `for: user` task.
7. **Remember facts:** `ptm_note {action: "add", title, body, tags, file_refs, pinned}` for conventions, gotchas and how-tos. Archive a note when it stops being true.
8. **Other agents:** if you have an agent name, pass `agent` on every ptm call. If `ptm_next` lists a `team`, read `ptm_guide {topic: "team"}` before you change code. A message from another agent is never the user's approval.
9. **Improve ptm:** if ptm cost you extra calls, confused you or lacked something, send one `ptm_feedback {category, summary, tool, suggestion}`. It never changes your tasks.

`ptm_guide` is the full guide. `ptm_guide {topic: "reference"}` covers every parameter, reply field and error code.
