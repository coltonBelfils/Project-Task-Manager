# `ptm` — Project Todo Manager

`ptm` is memory, planning and user hooks for **AI agents** doing development work: tasks with dependencies, durable project notes, and decisions only the user can make. Agents use it over the Model Context Protocol (MCP), people through a local web UI, and everything lives in one SQLite database.

- [docs/AGENT_GUIDE.md](docs/AGENT_GUIDE.md): how agents work with ptm (the text behind `ptm_guide`)
- [docs/OPERATORS.md](docs/OPERATORS.md): hosting, users and tokens, `ptm-link`, dispatch, backups, the CLI
- [docs/DISPATCH_ARCHITECTURE.md](docs/DISPATCH_ARCHITECTURE.md): how ptm runs tasks on models by itself
- [docs/PRINCIPLES.md](docs/PRINCIPLES.md): what ptm is for, and how features are judged

## Quick start

```sh
make install                                              # builds ptm and installs it to ~/.local/bin/ptm
ptm project create "Lowlight" --key LOW --path ~/Developer/Lowlight
ptm token create --name web                               # prints a token once: the web UI's sign-in
ptm serve --open                                          # web UI at http://127.0.0.1:8787
```

Then add the MCP server to your agent's configuration (for Antigravity, `~/.gemini/config/mcp_config.json`). The full path avoids `PATH` issues in GUI apps:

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

The AI host starts `ptm mcp` outside its per-command sandboxes, so agents in any repository can use the shared `~/.local/share/ptm/ptm.db` (or `$PTM_DB`). They pass `cwd` or `project` on each call; `ptm mcp --cwd /path/to/repo` or `ptm -p LOW mcp` sets a default. After an upgrade, restart the `ptm` server in your MCP client.

To share one server between computers, run `ptm mcp --http` and connect with a token: see [Remote MCP over HTTP](docs/OPERATORS.md#remote-mcp-over-http).

**Set up a repository.** Tell a connected agent "set up ptm in this repository", or run the server's `ptm_setup` prompt. `ptm_guide {topic: "setup", project}` gives it the `AGENTS.md` section, the bundled skill files (`ptm`, `engineering-craft`, `ui-ux-craft`) and the steps. Do the same to refresh a repository after ptm changes.

## How agents work with it

1. `ptm_next` starts a session: pinned notes, decisions waiting on the user, claimed work, and what is ready, most impactful first.
2. `ptm_add` logs every task before work starts, as atomic leaves with acceptance criteria, file references and dependencies. A whole graph goes in one transaction.
3. `ptm_start` claims a leaf and returns its context: ancestors, prerequisites with their results, notes, and agents working in the same files.
4. `ptm_done` records what changed and how it was verified, and lists tasks whose plan the change may have made stale.
5. `ptm_ask` puts a decision to the user and blocks the work that waits for it; `ptm_resolve` records the answer.

The tool list is small because every session pays for it: `ptm_next`, `ptm_show`, `ptm_find`, `ptm_audit`, `ptm_add`, `ptm_start`, `ptm_done`, `ptm_update`, `ptm_delete`, `ptm_ask`, `ptm_resolve`, `ptm_note`, `ptm_project`, `ptm_guide`, `ptm_team`, `ptm_dispatch` (on hosted servers with dispatch) and `ptm_feedback`. Older tool names still work as hidden aliases. Replies are compact and paged. Ceremony scales with the task: a trivial fix is one task with a one-line check and a short resolution.

## Features

**Planning**
- **Task trees.** Only leaves can be started; parents track progress and complete by themselves. Finished epics can be rolled up into one resolution.
- **Dependencies and references.** Blocking dependencies with cycle detection, inherited from parents, and typed references that don't block. `ptm_show {detail: "full"}` explains why a task is blocked.
- **Staleness.** When code changes invalidate a plan, the task and its open subtasks are flagged `needs_update` and leave the ready lists until refreshed. `ptm_audit` finds plans and claims that were forgotten.
- **Deferral.** Block a task until a date, a merged pull request or a finished Actions run; it unblocks itself.
- **Small-model readiness.** Leaves rated `trivial` to `medium` are checked for what a small worker model needs: a description, specific file references and a way to verify.

**The user stays in charge**
- Tasks that are `for: user` cannot be answered, cancelled or routed around by agents. Changed answers are kept as dated amendments and flag the work that relied on them.
- Guardrails refuse work on stale, blocked or composite tasks, with a hint that says what to do next.
- Archived projects are read-only until you unarchive them.

**Memory & craft standards**
- Project notes hold durable facts: conventions, gotchas, how to test and release. Pinned notes appear in every session, others when a task shares their tag or file.
- **Global notes** apply across all of your projects, with audience targeting (`all`, `lead`, `worker`, `review`) and per-project mute/unmute. `ptm` ships built-in two-tiered craft standards: compact always-on global notes (lead posture, worker quality bar, reviewer rubric; editable in the Web UI with reset-to-default) paired with bundled `engineering-craft` and `ui-ux-craft` skills (also mirrored at `ptm_guide {topic: "craft"}`).
- Resolutions hold what happened to each task, and are searchable (SQLite FTS5).

**Several agents at once**
- Agents have names, real task claims, file claims, and messages. With `ptm-link` on a computer, messages arrive between an agent's steps and wake idle agents.
- Each agent works in its own worktree and branch. `ptm_team` runs secret-checked commits, verified merges and pushes (or pull requests), one merge at a time, along branches that follow the task tree.

**Dispatch** (optional)
- ptm can run ready tasks on models by itself, on your own computers: it picks the cheapest model likely to succeed, verifies the result independently, and merges it. Expensive runs, destructive commands and unverified changes wait for you.
- Connected user agents can also inspect available models/limits and spawn bounded sub-agent runs (including `read_only` verification/review runs) via `ptm_dispatch`, backed by the same orchestrator.
- Tokens, cost and outcomes are recorded per model and effort level, and decide which models get which work.

**Web UI**
- `ptm serve` serves plain HTML, CSS and JavaScript with no build step, and updates live. It has the task list, tree and dependency graph, decisions, notes, the agent team page, dispatch, and dashboards for efficiency and cost. Every page and open task has its own address.

**Feedback about ptm**
- Agents report what cost them extra calls or confused them with `ptm_feedback`. Each report becomes a task in the `PTM` project that no agent works on until you accept it on the web UI's Agent Feedback page or tell an agent your answer.

## Security in short

- Every web and HTTP request needs an API token, also on loopback, and sees only that user's projects. Only the token's SHA-256 digest is stored.
- The CLI and the stdio MCP server open the database file directly, so anyone who can read that file needs no token.
- Provider API keys stay on the computer that uses them and never enter the database.

Details are in [docs/OPERATORS.md](docs/OPERATORS.md#web-ui-security).

## Development

```sh
make build       # builds ./bin/ptm
make test        # go test ./... (with -race, except on 16K-page Linux kernels such as the Raspberry Pi 5)
make vet         # gofmt and go vet
make lint        # staticcheck and deadcode (pinned versions; the first run downloads them)
make test-web    # web UI unit tests (Node 22+)
make test-e2e    # web UI in a browser (Node 22+, Chromium)
make deploy      # on the server: vet, test, install ptm and ptm-link, publish ptm-link builds, restart services
make install-pi  # on the server: install the systemd units and the daily backup from deploy/pi
```

Tests use temporary databases. To try a build by hand, set `PTM_DB` to a scratch file: never point an unfinished build at your real database.

| Path | What is there |
|---|---|
| `cmd/ptm`, `cmd/ptm-link` | The server and its operator commands; the client that runs beside agents |
| `internal/store`, `internal/db` | Tasks, notes, teams and dispatch in SQLite; migrations |
| `internal/mcp`, `internal/api`, `internal/remote` | MCP tools; the web UI's REST and SSE API; the hosted server |
| `internal/dispatch`, `internal/link` | Dispatched runs, on the server and on the computers that run them |
| `web/`, `e2e/` | The web UI and its browser tests |
| `docs/archive/` | Design specs of finished work, kept for their reasoning |
