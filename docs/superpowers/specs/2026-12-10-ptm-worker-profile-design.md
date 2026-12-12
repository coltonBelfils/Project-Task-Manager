# Worker profile for single-leaf execution (PTM-255)

## Intent
A small model doing one leaf task should load only that task and the two tools it needs to
end its turn, not 16 management tools and the planning and team docs.

**Non-goals:** the dispatcher (PTM-297), tier bumping and the general escalate action
(PTM-256), running `verify_cmds` from the server.
**Anti-goal:** a worker that can wander into other tasks, or completes its own dispatched run.

## Approaches
- **A. Worker profile on the existing server (chosen by the user).** One connection, one task,
  two tools. Costs one more server mode.
- **B. Packet in the prompt, no MCP tools.** Cheapest, but no way to escalate, and nothing
  completes the task until PTM-297 exists.
- **C. Hide most of the normal tools.** Less code, but the remaining schemas (`ptm_update`
  above all) lose most of the saving.

## Design

### Turning it on
- stdio: `ptm mcp --worker PTM-255`, with the existing `--actor-name` or `$PTM_WORKER_AGENT`
  for the agent name.
- HTTP: `POST /mcp?worker=PTM-255&agent=cedar`. Authentication is unchanged.

The task key fixes the project. A bad or unknown key is an error on `initialize`, never a
silent fall back to the full server. This narrows what a worker sees; it is not a security
boundary, since the same token can still open the full server.

### What the worker sees
- Instructions of a few lines: call `ptm_task`, stay within the file refs, run the verify
  commands, call `ptm_finish` once, stop.
- `tools/list`: `ptm_task` and `ptm_finish` only. Every other name, hidden aliases included,
  is refused. No resources or prompts. No `ptm_next` data, pinned notes or setup notices.
- Unread team messages still arrive with replies, so a harness can reach the worker.

### `ptm_task` (no arguments)
Claims the task if it is `todo` and returns the packet. Refuses a task that is blocked,
needs_update, a parent, `for: user`, closed, or held by another agent.

### The packet
One Markdown text built from the compact dossier (PTM-246): key and title, description,
acceptance criteria, file refs, verify commands, file-scope policy, finished prerequisite
resolutions (clipped), notes sharing a file or tag (pinned or not), the last comments, and
the stop instruction. No ancestors, unblocks or references. The same exported builder gives
the dispatcher its launch prompt (`runner.LaunchSpec.Prompt`).

### `ptm_finish {outcome, report, file_refs?, evidence?}`
`outcome` is `done` or `escalate`; `report` is required. `evidence` is the failing command
and output, kept to 4 KiB and redacted.

| | Task has an open dispatch run | No dispatch run |
|---|---|---|
| `done` | Comment with the report; task stays claimed and in progress for the harness to verify and complete | Completes the task as `ptm_done` does |
| `escalate` | Comment with reason and evidence, escalation telemetry; claim kept for the orchestrator | Same record, then releases the task to `todo` |

A call on a task the agent no longer holds is refused. A dispatched run accepts further reports,
since the harness sends verify failures back to the same worker to fix.

## Later
- A real security boundary for workers: done in PTM-335 (worker tokens, `2026-12-12-ptm-worker-token-design.md`).
- A summary of all project notes in about 2 KB for the packet (PTM-336).

## Tests and docs
Tests with temp databases: tool list and refusals, packet content, all four finish cases,
HTTP query selection, and a byte budget (instructions plus tool list under 2 KB).
`docs/AGENT_GUIDE.md` and `README.md` gain a short "worker mode" section.
`make vet && make test` pass.

## Left to the builder
File layout, exact wording of instructions and packet.
