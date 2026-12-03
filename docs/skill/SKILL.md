---
name: ptm
description: Use when working in a project tracked by ptm (the ptm_* MCP tools): at session start, before and after a task, when you need a decision from the user, when a code change invalidates planned work, or when you learn something about the project that the next session should know.
---

# ptm: memory, planning and user hooks

ptm remembers across sessions what was planned, what was done and why, and what is true about the project. Use the `ptm_*` MCP tools and pass `project` or `cwd`. Use the `ptm` CLI with `--json` only if MCP is unavailable.

1. **Orient:** `ptm_next`.
   - Follow its pinned `notes`.
   - Raise `blocking_user` decisions with the user, with their options.
   - Refresh `needs_update` tasks before working on them.
   - Pick from `ready_agent`.
2. **Claim:** `ptm_start {task}`. Read the returned context before changing code: prerequisites and their resolutions, and relevant notes.
3. **Finish:** `ptm_done {task, resolution, file_refs}`. The resolution is what the next session relies on. Check any `possibly_stale` tasks it lists, and flag those whose plan no longer holds: `ptm_update {task, flag_stale: "..."}`.
4. **Unplanned work:** `ptm_done {title, resolution}` logs it in one call.
5. **Multi-step work:** `ptm_add {tasks: [...]}`. Plan in detail only for the next week or two, and keep later work as coarse epics.
6. **Need the user:** `ptm_ask {question, context, options, blocks}`, then ask them. When they answer, `ptm_resolve {task, resolution, by_user: true}`. Never answer, cancel, or route around a `for: user` task.
7. **Remember facts:** `ptm_note {action: "add", title, body, tags, file_refs, pinned}` for conventions, gotchas and how-tos. Archive a note when it stops being true.
8. **Improve ptm:** if ptm cost you extra calls, confused you or lacked something, send one `ptm_feedback {category, summary, tool, suggestion}`. It never changes your tasks.

`ptm_guide` is the full guide. `ptm_guide {topic: "reference"}` covers every parameter, reply field and error code.
