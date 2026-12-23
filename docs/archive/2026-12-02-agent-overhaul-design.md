# Agent-facing overhaul — design

Date: 2026-12-02 · Status: approved (with project notes)

## Intent

ptm exists to aid agentic development in three ways: **planning**, **memory across
sessions**, and **meaningful hooks for when the user's input is needed**. Multi-user
support stays. The agent-facing surface has grown to 42 MCP tools and a 200-line guide;
per-task ceremony is high, and the graph is easy to over-plan and let rot. This overhaul
makes the core use cases cheap and obvious, fixes structural bugs that undermine them,
and rewrites how agents are taught to use the tool.

## Goals

- MCP surface of ~14 tools that cover every current workflow.
- Three task paths of increasing weight: **log** (one call: `ptm_done` with a title),
  **claim** (`ptm_start` → `ptm_done`, start returns the context dossier), **plan**
  (`ptm_add` with description / acceptance / files / deps).
- A first-class hook for user input: `ptm_ask` creates a `for: user` decision with
  options and wires it as a blocker of named tasks in one call.
- Project notes: durable, task-independent memory (conventions, gotchas, architecture
  facts) that agents read at orientation and when starting a task.
- Staleness that does not rely on agents remembering: `ptm_done` reports open tasks whose
  `file_refs` overlap the files just changed; lint flags long-untouched ready leaves.
- Fix the core graph bugs (PTM-7, 8, 9, 10, 12, 13) and the for:user guardrail holes
  (PTM-58, 77, 85).
- Layered teaching: ~15-line MCP server instructions, ~60-line core guide, topic pages,
  an installable agent skill, and an AGENTS.md snippet.

## Non-goals

- CLI command restructuring (the CLI serves humans and is the no-MCP fallback; it gains
  `ptm note` and keeps its commands).
- Web UI changes (notes in the web UI and REST API are a follow-up).
- Web UI bug backlog, test-coverage epic, completion-triggered staleness rules (PTM-42).

## Anti-goals

- Breaking existing agents mid-session: old tool names keep working (hidden aliases).
- Larger replies: consolidated tools must keep the compact-by-default reply discipline.
- Weakening guardrails: every guardrail reachable through an old tool is reachable and
  enforced through the new one.

## Approaches considered

1. **Hard consolidation with hidden aliases (chosen).** ~14 listed tools; old names are
   dispatched to the new handlers (or kept as unlisted handlers) and replies carry a
   `deprecated` hint naming the replacement. Small listed surface, no breakage.
2. Tool "profiles" (core vs all, chosen by flag). Keeps all complexity in code and
   docs; agents with the full profile see 42 tools again.
3. Hard cut without aliases. Cleanest code; breaks Lowlight/NG AGENTS.md and any
   running agent.

## Tool surface

| Tool | Covers | Notes |
|---|---|---|
| `ptm_next` | status, next, user_queue | Orientation: counts, `blocking_user`, `needs_update`, `in_progress`, `due_for_review`, `ready`, pinned `notes`. `section: "user"` gives the full user queue sorted by impact. |
| `ptm_show` | show, context, why_blocked, dep_tree | `task` + `detail: "brief"` (default; task + children + direct deps) or `"full"` (dossier: ancestors, inherited deps with resolutions, dependents, refs, comments, why-blocked, relevant notes). |
| `ptm_find` | list, ready, search, tree, stale | `query` (search), filters (status, owner, kind, priority, difficulty, parent, tag, ready, stale, leaves), `view: "list"|"tree"`, paging/fields. |
| `ptm_add` | add, batch_add, split | Single task fields, or `tasks: [...]` with `@tmp_id`. `parent` + `chain: true` replaces split. |
| `ptm_ask` | (new) | `question`, `options[]`, `context`, `blocks[]` (task keys that wait on the answer), `parent`. Creates `kind: decision`, `owner: user`. |
| `ptm_start` | start, context | Claims the task and returns the full dossier. |
| `ptm_done` | done, batch_done | `task` or `items[]`; or `title` without `task` to log ad-hoc completed work (created done). Returns `possibly_stale` overlap hints. |
| `ptm_update` | update, batch_update, move, block, unblock, cancel, reopen, dep_add/rm, ref_add/rm, flag_update, clear_update, comment | Field edits plus `parent`, `add_deps`, `remove_deps`, `add_refs`, `remove_refs`, `action: block|unblock|cancel|reopen`, `flag_stale`, `clear_stale`, `comment`. Batched via `items[]`. |
| `ptm_resolve` | resolve | Unchanged: records a user's answer. |
| `ptm_delete` | delete | Unchanged (destructive, kept separate). |
| `ptm_note` | (new) | `action: add|update|archive|list`; notes have title, body, tags, file_refs, pinned. |
| `ptm_project` | project_list/create/update | `action`. |
| `ptm_audit` | lint, activity | Lint findings (incl. new `STALE_READY`) and recent activity. |
| `ptm_guide` | guide | Topics. |

## Project notes

Table `notes` (migration 006): id, project_id, title, body, tags (JSON), file_refs (JSON),
pinned, archived, user_id, created/updated. Owner scoping follows the project (same
principal checks as tasks). FTS is optional; search uses LIKE over title/body/tags.
Pinned notes appear in `ptm_next`; `ptm_start`/`ptm_show full` include notes that are
pinned or whose tags/file_refs overlap the task. CLI: `ptm note add|list|show|edit|archive`.

## Teaching

- `serverInstructions`: the loop in ~15 lines, names only listed tools.
- `ptm_guide` default: core (~60 lines): the three paths, asking the user, notes,
  staleness, planning horizon (detail only the next 1–2 weeks; keep later work coarse).
  Topics: planning, user, staleness, notes, replanning, reference (all params), cli.
- `docs/skill/SKILL.md`: installable agent skill; `docs/AGENTS_SNIPPET.md` for repos.

## Left to the builder

Exact parameter names within the shapes above, alias mechanics, `STALE_READY` threshold
(default 21 days), and how overlap matching normalizes paths (reuse the
`missing_file_refs` path logic).
