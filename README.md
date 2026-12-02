# `ptm` — Project Todo Manager

`ptm` is a local SQLite-backed task, dependency, and decision manager built for **AI agents** (primarily via its built-in **MCP stdio server** `ptm mcp`, plus a structured `--json` CLI) and the **human developer** (via a local pure HTML/CSS/JS Web UI and chat-driven workflows).

## Key Features

- **MCP Stdio Frontend (Primary Agent Interface)**: `ptm mcp` runs a zero-dependency Model Context Protocol (MCP) JSON-RPC 2.0 server over stdio, exposing 40 `ptm_*` tools (including atomic `ptm_batch_add` graph creation, `ptm_batch_done` / `ptm_batch_update` for many tasks at once, `ptm_why_blocked`, rich `ptm_split` subtasks, compact/depth-limited `ptm_tree`, and inline `refs`), resources, and prompts with full guardrails. Replies are kept small: write tools return a short summary plus side effects on other tasks (auto-completed or reopened parents, newly unblocked or blocked tasks), and list tools return compact, paged results (`verbose`, `compact: false`, `fields`, `limit`/`offset` when you need more). Running `ptm` as an MCP server lets agents in any workspace read and update `~/.local/share/ptm/ptm.db` without hitting terminal sandbox restrictions.
- **Multi-Project SQLite Backend (WAL + FTS5)**: Manage multiple projects in one database (`~/.local/share/ptm/ptm.db` by default, or `$PTM_DB`). Running `ptm` inside a registered project directory auto-detects the active project (or pass `project` / `cwd` on MCP calls).
- **Atomic Tasks & Composite Parents**: Tasks nest into arbitrary subtask trees, with optional `difficulty` (`trivial`, `easy`, `medium`, `hard`, `expert`) and `priority` (`0`–`3`) metadata. Only **leaf tasks** are directly actionable; internal parent nodes roll up progress, bubble `in_progress`, and auto-complete when all non-cancelled children finish.
- **Blocking Dependencies & Typed References**: Separate DAG dependencies (`depends_on` with combined parent/child deadlock & cycle detection) and non-blocking typed references (`related`, `see_also`, `supersedes`, `informed_by`, `duplicates`). Ancestor dependencies inherit top-down to subtasks; `ptm why-blocked <id>` explains inherited chains and their root blockers.
- **Deferral without a forgotten-tasks bin**: postpone work by depending on a milestone, or by blocking it with a review date (`ptm block <id> --reason "..." --review-after 2027-01-15`), after which it shows up in `ptm next` as due for review.
- **Recursive `needs_update` Staleness**: When code changes invalidate a planned approach, `ptm_flag_update` / `ptm flag-update <id> --reason "..."` flags the task and all non-terminal children recursively, holding them back from `ready`/`next` until refreshed.
- **Explicit `agent` vs `user` Ownership**: Tasks labeled `for: user` (decisions, questions, manual work) are protected by guardrails so agents present them to the user and record answers with `ptm_resolve` (`by_user: true`) / `ptm resolve <id> --by-user --resolution "..."` (or the user resolves them directly in the Web UI).
- **Extensively Documented for Agents**: Built-in `ptm_guide` / `ptm guide`, `ptm guide --topic ...`, `ptm schema`, `ptm init-agent-docs`, `ptm_context` / `ptm context <id> --json`, and deterministic CLI exit codes (`0`–`5`).
- **Zero-Build Local Web UI**: `ptm serve` serves an embedded pure HTML/CSS/JS interface with live SSE updates whenever the MCP server or CLI modifies SQLite.
- **Dependency Graph View**: the Web UI's graph lays out parent, dependency, and reference links per project, keeps your pan/zoom and filters across live updates, and shows tasks from other projects that a link points to as dashed "other project" nodes.

## Build & Install

```sh
make build       # Builds ./bin/ptm
make install     # Installs to ~/.local/bin/ptm
```

## MCP Server Setup (Recommended for Agents)

Add `ptm mcp` to your MCP client configuration (for Antigravity, `~/.gemini/config/mcp_config.json`). Using the full path to `~/.local/bin/ptm` avoids `PATH` issues in GUI apps:

```json
{
  "mcpServers": {
    "ptm": {
      "command": "/Users/your-username/.local/bin/ptm",
      "args": ["mcp"]
    }
  }
}
```

Because your AI host spawns `ptm mcp` outside per-command terminal sandboxes, agents working in any repository can call `ptm_*` tools (passing `cwd` or `project`, or configuring defaults via `ptm mcp --cwd /path/to/repo` / `ptm -p LOW mcp`) against the shared `~/.local/share/ptm/ptm.db` without needing terminal sandbox access to `~/.local/share/ptm`. After running `make install` to upgrade `ptm`, restart/refresh the `ptm` server in your MCP client so it picks up the new binary.

## CLI Quickstart & Web UI

```sh
# Register a project and bind it to its repo path for cwd auto-detection
ptm project create "Lowlight" --key LOW --path ~/Developer/Lowlight

# Add a user decision and dependent atomic agent tasks
ptm add "Choose concurrency model" --for user --kind decision --desc "1:1 OS threads vs M:N green threads"
ptm add "Implement ThreadPool" --depends-on LOW-1 --files std/sync/pool.ll --accept "ThreadPool tests pass"

# Break a larger task into sequential subtasks
ptm add "Port std/net"
ptm split LOW-3 --into "TCP sockets" --into "UDP sockets" --into "TLS wrapper" --chain

# CLI session workflow (when not using MCP)
ptm next --json
ptm context LOW-2 --json
ptm start LOW-2
ptm done LOW-2 --resolution "Implemented ThreadPool"
ptm done LOW-5 LOW-6 --resolution "Covered by the pool rewrite"   # several at once, atomically
ptm why-blocked LOW-7                                                 # explain inherited blocks
ptm search "pool" --match word                                        # word (default) | prefix | substring

# User answers decision in chat (or in Web UI); --by-user is required when an agent records it
ptm resolve LOW-1 --by-user --resolution "Use 1:1 OS threads"

# Mark a subtree stale when code changes
ptm flag-update LOW-3 --reason "Syscall signature changed; update socket bindings"
ptm clear-update LOW-3 --recursive --note "Updated specs"

# Launch the local Web UI (http://127.0.0.1:8787)
ptm serve --open
```

### Web UI security

`ptm serve` has no login, so it only accepts requests that come from the machine itself:

- The `Host` header must be a loopback name (`127.0.0.1`, `localhost`, `[::1]`), which blocks DNS-rebinding attacks.
- Cross-site requests (`Origin` or `Sec-Fetch-Site` from another site) are rejected.
- Writes must send `Content-Type: application/json`, so web pages can't forge them with simple form or `text/plain` posts.

Binding to another address (`--host 0.0.0.0`) disables the Host check and prints a warning: anyone on that network can then read and change your tasks.

API requests act as the **user** unless they send `X-PTM-Actor: agent`. Agents calling the API directly should always send that header so the for:user guardrails apply.

## Agent Integration

Drop MCP-first `ptm` instructions into any repository's `AGENTS.md` or skill file:

```sh
ptm init-agent-docs --format agents-md
ptm init-agent-docs --format skill
```

Run `ptm guide` (or call `ptm_guide` via MCP) or `ptm schema` anytime for the full contract and CLI exit codes (`0`=ok, `1`=error, `2`=validation, `3`=not found, `4`=conflict/cycle, `5`=workflow guardrail).
