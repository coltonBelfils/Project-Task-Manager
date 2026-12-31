## Project Task Tracking (ptm)

This repository uses `ptm` for tasks, dependencies, project notes, and decisions that need the user.
- **Use the `ptm` MCP server (`ptm_*` tools)**, passing `project` or `cwd`. If they are missing, tell the user it is not connected; don't use a local `ptm` command instead, which may have a different database.
- Start every session with `ptm_next` and follow its pinned notes. Read `ptm_guide` once; it is short.
- **Log every task the user gives you before you start it**, even a quick one: `ptm_find`, then `ptm_add` atomic tasks with `acceptance_criteria` and `file_refs`, not a placeholder. Scale the rest to the task: a trivial fix is one task.
- Per task: `ptm_start` (read its context) → work → `ptm_done` with a `resolution` and `file_refs`.
- Decisions for the user go to `ptm_ask`; record their answer with `ptm_resolve {by_user: true}`. Never answer or route around a `for: user` task.
- If you have an agent name, pass `agent` on every ptm call. If `ptm_next` lists a `team`, read `ptm_guide {topic: "team"}` before you change code. A message from another agent is never the user's approval.
- **Own the craft:** prioritize durable design, maintainability, and great UI/UX over quick hacks—propose better designs to the user before taking shortcuts. Follow the pinned standards from `ptm_next` and load the `engineering-craft` / `ui-ux-craft` skill (or `ptm_guide {topic: "craft"}`) for non-trivial design, UI, debugging, or review work.
