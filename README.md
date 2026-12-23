# `ptm` — Project Todo Manager

`ptm` is memory, planning and user hooks for **AI agents** doing development work: tasks with dependencies, durable project notes, and decisions only the user can make. It is a local SQLite-backed manager built for agents (primarily via its built-in **MCP stdio server** `ptm mcp`, plus a structured `--json` CLI) and the **human developer** (via a local pure HTML/CSS/JS Web UI and chat-driven workflows).

## Key Features

- **A small MCP surface for agents**: `ptm mcp` runs a zero-dependency Model Context Protocol (MCP) JSON-RPC 2.0 server over stdio. It lists 16 tools, each covering one job:
  - Orient and read: `ptm_next`, `ptm_show`, `ptm_find`.
  - Plan and ask: `ptm_add`, `ptm_ask`.
  - Work: `ptm_start`, `ptm_done`, `ptm_update`, `ptm_resolve`, `ptm_delete`.
  - Remember: `ptm_note`.
  - Manage and check: `ptm_project`, `ptm_audit`, `ptm_guide`.
  - Work with other agents: `ptm_team`.
  - Improve ptm: `ptm_feedback`.

  It also provides resources and prompts, with full guardrails. The older tool names (`ptm_context`, `ptm_batch_add`, `ptm_flag_update`, …) still work as hidden aliases. Replies are small: write tools return a short summary plus side effects on other tasks (auto-completed parents, newly unblocked tasks, `possibly_stale` tasks touching the same files), and list tools return compact, paged results. Running `ptm` as an MCP server lets agents in any workspace use `~/.local/share/ptm/ptm.db` without hitting terminal sandbox restrictions.
- **Agents log every task before starting it**, even quick ones:
  - Add the request as atomic tasks with acceptance criteria, file refs, parents and dependencies (`ptm_add {tasks: [...]}`, one transaction).
  - Claim and finish each one (`ptm_start` → `ptm_done`). Starting a task returns its full context (`compact: true` for a token-budgeted dossier).
  - Work that was finished without a task can still be recorded in one call (`ptm_done {title, resolution}` / `ptm done --title ... --resolution ...`).
  - Ceremony scales with the task ([docs/PRINCIPLES.md](docs/PRINCIPLES.md)): a trivial fix is one task with a one-line acceptance check and a short resolution; large or risky work gets leaves, dependencies, `verify_cmds` and user decisions. Tests are kept at every size.
- **Archived projects are read-only**: `ptm project archive KEY` freezes a project. Writes to its tasks, dependencies, references, comments and notes fail with `PROJECT_ARCHIVED` (exit 5, HTTP 422), and a new dependency on one of its tasks is refused too. Reads, export and edits to the project's own metadata still work. `ptm project archive KEY --unarchive` makes it writable again.
- **Project notes**: durable facts that are not tasks, such as conventions, gotchas and how to test or release (`ptm_note` / `ptm note add|list|show|edit|archive`). Pinned notes appear in every `ptm next`. Notes that share a tag or file with a task appear in that task's context. An optional one-line `summary` (at most 160 characters) is what a worker packet shows for every other note.
- **Notes in the Web UI**: the Notes page lists the selected project's notes, pinned first, with a filter and an option to show archived ones. You can add, edit and archive notes there. If an agent changes a note while you have it open, your text is kept and nothing is saved until you choose to keep or discard your edits. The page uses `GET`/`POST /api/v1/projects/{key}/notes`, `PATCH .../notes/{id}` and `POST .../notes/{id}/archive`; the last two take an optional `expected_updated_at` and answer 409 if the note has changed since.
- **Agent feedback about ptm itself**: agents call `ptm_feedback {category, summary, tool, suggestion}` when ptm cost them extra calls, confused them, or lacked something. ptm also asks after repeated argument errors on one tool and once near the end of a session. Entries go to a separate SQLite file (`ptm-feedback.db` beside the main database, or `$PTM_FEEDBACK_DB`), never to your projects. Each entry carries the client name and the shape of its recent calls (tool, error code, timing, reply size; never arguments). Identical reports within 24 hours are merged, and limits apply (10 per session, 50 per user per day). Triage with `ptm feedback list|show|set-status|promote`, or in the Web UI's Agent Feedback view. `promote` turns entries into a task, and finishing that task closes them.
- **Several agents at once**: agents in one project have names, real task claims, and messages (`ptm_team`).
  - `ptm_start` refuses a task another agent holds and lists agents working in the same files.
  - An agent that started a task it should not finish now hands it back with `ptm_update {task, action: "release", reason}` (`ptm release <id> --agent NAME`): it returns to `todo`, unclaimed. Only the agent holding a task, or the user, can finish, cancel, block, split or delete it, or add subtasks to it.
  - An agent that cannot finish a task and needs a stronger model uses `ptm_update {task, action: "escalate", reason, evidence?, difficulty?}`: the reason and failure evidence are saved on the task, the escalation is counted, the team is told, and the task returns to `todo` (a dispatched run keeps its claim).
  - Messages arrive with ptm replies. With [`ptm-link`](#ptm-link-team-messages-on-your-machine) they also arrive between an agent's steps, wake idle agents, and surface provider token/rate-limit interruptions (`rate_limited` with best-effort `resume_at`) so peers know why an agent stopped and wakes pause until reset.
  - The Web UI's Agent Team page shows who is doing what, every message, and whose turn it is to merge. You can write to agents there, pause waking, and release tasks.
  - A per-project git workflow (on by default, with an opt-out toggle) gives each agent its own worktree and branch, and one merge turn at a time; with `ptm-link`, `ptm_team` runs `git_branch`, `git_commit`, `git_merge`, and `git_resume` programmatically against the task's recorded parent branch.
- **User hooks**: `ptm_ask` creates a `for: user` decision and blocks the work that waits on it, in one call. The answer is recorded with `ptm_resolve` (`by_user: true`), and the reply lists the work that became unblocked. If the user later changes their answer, the same call appends a dated amendment (the original stays) and flags every open task that depends on the decision `needs_update`. Decisions should be atomic, one question each: `ptm_ask`/`ptm_add` warn when one looks bundled, and a decision split into sub-decisions resolves itself once the user has answered every part.
- **Multi-user remote MCP over HTTP**: `ptm mcp --http ADDR` serves the same tools over MCP Streamable HTTP. Each user authenticates with their own API token and sees only their own projects.
- **Multi-Project SQLite Backend (WAL + FTS5)**: Manage multiple projects in one database (`~/.local/share/ptm/ptm.db` by default, or `$PTM_DB`). Running `ptm` inside a registered project directory auto-detects the active project (or pass `project` / `cwd` on MCP calls).
- **Atomic Tasks & Composite Parents**: Tasks nest into arbitrary subtask trees, with optional `difficulty` (`trivial`, `easy`, `medium`, `hard`, `expert`), `priority` (`0`–`3`), `verify_cmds` (ordered executable shell verification commands), and `file_scope_policy` (`off`, `warn`, `strict`) metadata. Only **leaf tasks** are directly actionable; internal parent nodes roll up progress, bubble `in_progress`, and auto-complete when all non-cancelled children finish. Finished epics can be rolled up (`ptm rollup <id>` / `ptm_update {action: "rollup"}`) to summarize subtasks into the epic's resolution and hide leaves from default listings (`--include-rolled-up` / `include_rolled_up: true`).
- **Token usage per model and effort**: `ptm-link` reads each model call's input, output, cache-read and cache-write tokens from the records Claude Code and Antigravity keep locally (only counts, model names and effort levels leave the machine), and ptm totals them by provider, model and effort (`usage` in the efficiency report). Antigravity records effort only sometimes.
- **Cost per model and attempt**: input, output, cache-write and cache-read tokens are priced from a table kept in the database (shipped list prices, `"*"` for every model of a provider, e.g. free ones at 0). A charge reported by a paid API is used as is; everything else is marked `list_price_estimate`, which on a subscription is not money you pay, and a model without a price is `unpriced`, never 0. The cost report lists those models with their tokens. With a daily budget set, a paid run also asks you when some of today's usage has no price, since what was spent is then unknown; models in expense tier 0 (free) don't count. Refresh prices with `GET`/`PUT`/`DELETE /api/v1/model-prices` (your own prices override the defaults).
- **Expense tiers follow observed cost**: each model profile's expense tier (which decides whether a dispatched run needs your approval) is seeded from list price. Once a model has enough finished attempts, the tier moves (the MCP server checks every 5 minutes) to match what it actually cost per attempt, compared with other models on tasks of the same difficulty. Every move is logged with its evidence (`GET /api/v1/expense-tier-changes`). A move that would stop a model needing your approval waits for you: `ptm_next` lists it under `pending_tier_changes` with its evidence (moves of global profiles show in every project), and you approve or reject it on the Web UI dashboard (Expense Tier Changes Waiting for You), by telling your agent (it records your answer with `ptm_resolve {tier_change, approve, by_user: true}`; an agent cannot decide one alone), or with `POST /api/v1/expense-tier-changes/{id}/decision` and `{"approve": true|false}`.
- **Bands follow dispatch outcomes**: a model profile that keeps failing at its band (40% or more of 10+ dispatched attempts escalated or failed verification) moves down a band, and one that passes 90% or more first time moves up one. Each project also learns a starting band per difficulty: the lowest band whose first-pass rate meets its `start_band_target` (default 0.5; `ptm dispatch settings --start-band-target`), which the router uses in place of the difficulty default. So that a learned band can also fall, the router explores: a deterministic share of first dispatches (`explore_rate`, default 0.1, at most 0.5) starts one band below the starting band, at most `explore_daily_cap` a day (default 3), and only when the lower band has a candidate that is not cooling with at least 25% quota headroom (what is left of the daily `rpd`/`tpd` in its profiles' quota envelopes after your usage today, summed across your projects; pools with no daily limit count as 50%, and candidates in a band are also ranked by it); the plan's reasons and the run's `explore_from_band` record it (`ptm dispatch settings --explore-rate --explore-cap`; 0 turns it off). Changes apply automatically and are logged with their evidence (`GET /api/v1/band-changes`, `POST /api/v1/band-changes/recalibrate`). Profiles you created yourself are never moved; their moves are logged as suggestions. When a new ptm version ships a changed default ladder, your default profiles follow it: new models are added, removed ones disabled, and anything you or recalibration changed is kept (`GET /api/v1/ladder-changes` lists what moved).
- **Per-Task Execution Telemetry**: Tracks attempt counts, retries, releases, escalations, provider/model, duration, tokens, and verification outcomes per task across lifecycle transitions, `ptm_done`/`ptm_update` `telemetry` inputs, `ptm-link verify` runs, and `ptm-link` session hooks (privacy-safe metadata only), surfaced as a `telemetry` summary on `ptm_show`, and aggregated by difficulty, provider/model, effort and dispatch band (dispatched attempts record their run's band, effort and run id) (first-pass verification rate, done rate, retries, escalations, tokens per finished task) in `ptm_audit {include: ["efficiency"]}`, `GET /api/v1/efficiency[?project=KEY]` and the Web UI dashboard's Execution Efficiency panel.
- **Cost per model and effort**: `ptm_audit {include: ["cost"]}`, `GET /api/v1/cost[?project=KEY]`, `ptm cost` and the Web UI dashboard's Cost by Model & Effort panel total attempts per provider, model and effort level: tokens by class, cost the provider charged versus the list-price estimate (on a subscription, a measure of quota use rather than money spent), unpriced attempts, models without a price and their tokens, cost per finished task, each model's current expense tier with any pending move, and the expense tier history.
- **Blocking Dependencies & Typed References**: Separate DAG dependencies (`depends_on` with combined parent/child deadlock & cycle detection) and non-blocking typed references (`related`, `see_also`, `supersedes`, `informed_by`, `duplicates`, `discovered_from`). Ancestor dependencies inherit top-down to subtasks; `ptm why-blocked <id>` explains inherited chains and their root blockers.
- **Deferral & self-clearing waits**: postpone work by depending on a milestone, blocking with a review date (`ptm block <id> --reason "..." --review-after 2027-01-15`), or attaching a self-clearing wait (`--wait-date YYYY-MM-DD`, `--wait-pr <num>`, `--wait-run <id>`) that unblocks the task automatically on `ptm_next` / `ptm_find` once the date arrives, the PR merges, or CI passes via `gh` (closed-unmerged PRs and non-success Actions runs stay blocked, record the outcome once, and surface in `due_for_review`). A hosted server checks PR and CI waits through a connected `ptm-link` whose machine has `gh` installed and signed in (`wait.gh`); with none connected they stay blocked, and blocking with one warns.
- **Recursive `needs_update` Staleness**: When code changes invalidate a planned approach, `ptm_update {flag_stale: "..."}` / `ptm flag-update <id> --reason "..."` flags the task and all its open subtasks, holding them back from `ready`/`next` until refreshed. Tasks added under a stale parent inherit the flag. `ptm_done` reports open tasks whose file refs overlap the completed work, and `ptm_audit` reports ready tasks left untouched for 21 days (`STALE_READY`).
- **Small-Model Readiness Linting**: Agent leaves rated `trivial`/`easy`/`medium` are checked for worker scaffolding (description, specific file/symbol `file_refs`, `verify_cmds` or concrete `acceptance_criteria`): `ptm_add` warns, `ptm_audit` reports `NOT_WORKER_READY`, and compact tasks in `ptm_next`/`ptm_find` show `worker_ready: true` when complete.
- **Explicit `agent` vs `user` Ownership**: Tasks labeled `for: user` (decisions, questions, manual work) are protected by guardrails so agents present them to the user and record answers with `ptm_resolve` (`by_user: true`) / `ptm resolve <id> --by-user --resolution "..."` (or the user resolves them directly in the Web UI).
- **Workflow guardrails** (exit `5`): agents cannot act on `for: user` tasks; start/done/resolve refuse `needs_update` tasks unless `--ack-stale`; done refuses parents with open subtasks unless `--complete-children`, tasks with unfinished dependencies, and tasks blocked externally (or under a blocked ancestor). `ptm guide --topic reference` lists them all.
- **Extensively Documented for Agents**: Built-in `ptm_guide` / `ptm guide`: a short core guide, plus topics via `--topic` (`planning`, `user`, `notes`, `staleness`, `replanning`, `reference`, `cli`, `remote`, `team`, `feedback`, `setup`, `all`). Also `ptm schema`, `ptm init-agent-docs` (an AGENTS.md section or a SKILL.md), and deterministic CLI exit codes (`0`–`6`).
- **Zero-Build Local Web UI**: `ptm serve` serves an embedded pure HTML/CSS/JS interface with live SSE updates whenever the MCP server or CLI modifies SQLite. Every page and open task has its own address (`/projects/KEY/tree?task=KEY-12`), so links, Back and Forward work.
- **Dependency Graph View**: the Web UI's graph lays out parent, dependency, and reference links per project, keeps your pan/zoom and filters across live updates, and shows tasks from other projects that a link points to as dashed "other project" nodes.

## Build & Install

```sh
make build       # Builds ./bin/ptm
make install     # Installs to ~/.local/bin/ptm
make test        # All Go tests; make test-web and make test-e2e test the Web UI (Node 22+, Chromium)
make deploy      # On the server: vet, test, install ptm and ptm-link, publish ptm-link builds, restart services
make install-pi  # On the server: install the systemd units and daily backup from deploy/pi
```

`make install-pi` sets up the computer that hosts ptm (a Raspberry Pi, or any Linux with systemd): `ptm-mcp` (port 8788), `ptm-web` (port 8787) and `ptm-backup.timer` as user services. The first run writes `~/.config/ptm/server.env` and stops so you can fill in the listen address and public URL; run it again after that. It restarts nothing; `make deploy` does. Services of a user start at boot only after `loginctl enable-linger`. If the computer does not have the listen address yet, as with a Tailscale address right after boot, `ptm serve` and `ptm mcp --http` wait for it instead of exiting.

Every day `~/.local/bin/ptm-backup.py` copies the databases to `~/.local/share/ptm/backups`, checks each copy with SQLite's `integrity_check`, and deletes backups older than 14 days once there is a newer good one. A copy that fails the check is not kept, and `ptm-backup.service` fails (`systemctl --user status ptm-backup`). To see how old the last good backups are:

```sh
~/.local/bin/ptm-backup.py --status   # exits 1 if one is missing or older than 36 hours
```

To restore one, stop the services, move `ptm.db`, `ptm.db-wal` and `ptm.db-shm` out of `~/.local/share/ptm`, then `gunzip -c backups/ptm-<date>.db.gz > ptm.db` there and start the services. The backups are on the same disk as the database, so they do not protect against losing the disk.

Checks before merging:

```sh
make test        # go test ./... (with -race, except on 16K-page Linux kernels such as the Raspberry Pi 5)
make vet         # gofmt and go vet
make lint        # staticcheck and deadcode (pinned versions; first run downloads them)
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

### Remote MCP over HTTP (optional)

`ptm mcp --http 127.0.0.1:8788` serves the same tools over the MCP **Streamable HTTP** transport at `POST /mcp` (stateless, JSON responses), so clients on other machines or in cloud sessions can share one server.

**Users, ownership and tokens.** A ptm database can hold many users. Every project belongs to exactly one user, and a user can see and change only their own projects. Keys, slugs and root paths are unique per user, so two users can both have a `PTM` project. Another user's project or task looks exactly like one that does not exist (`NOT_FOUND`). The database itself enforces that tasks, dependencies and references never cross owners. Clients authenticate with `Authorization: Bearer ptm_...`, a per-user API token checked against the database; only its SHA-256 digest is stored. Each request then runs as that user, and activity and comments record who did what (the actor name defaults to the user's handle). The built-in **`local`** user (an admin) owns everything created by the local CLI and the stdio MCP server. The web UI acts as whoever signs in.

```sh
ptm user add alice --name "Alice"            # admins only
ptm token create --user alice --name laptop  # prints the token once; store it safely
ptm token create --name my-laptop            # a token for yourself ("local" on a local DB)
ptm token create --worker PTM-12             # a worker token: opens only /mcp?worker=PTM-12 (24h)
ptm token list --user alice
ptm token revoke ptm_1a2b3c4d --user alice   # by prefix or ID
ptm user update alice --disable              # rejects all of alice's tokens at once
```

`ptm user` and `ptm token` act on the local database as `local` by default. With `--remote URL` (or `$PTM_REMOTE_URL`) and a token in `--token-file`, `$PTM_REMOTE_TOKEN`, `$PTM_REMOTE_TOKEN_FILE` or `$PTM_TOKEN` (the first of these that is set), they manage a hosted server through its `/v1` API as that token's user. Admins can manage everyone. Other users can see themselves, rename themselves and manage their own tokens. Nobody can demote or disable themselves.

A server needs at least one token before anyone can connect: create one with `ptm token create`, or start it with `PTM_BOOTSTRAP_TOKEN_SHA256=<sha256 of a ptm_ token>` (and optionally `PTM_BOOTSTRAP_ADMIN=<handle>`, default `admin`) to create a first admin without storing a plaintext token on the server. `--no-auth` runs every request as `local` and is only accepted on loopback addresses. `--allow-origin` allowlists browser Origins (requests without an `Origin` header are always allowed). `--public-url URL` (`$PTM_PUBLIC_URL`) sets the canonical base URL (`http(s)://host[:port]`) embedded in `/link/install.sh`, the `ptm-link` install notice, and worker `mcp_url`s (overriding request headers); without it, `X-Forwarded-Host`, `X-Forwarded-Proto` and `X-Forwarded-For` are honored only from loopback proxies (such as local Tailscale Serve) unless `--trust-proxy` (`$PTM_TRUST_PROXY=1`) is set. The database must be on a local filesystem: ptm always uses SQLite's WAL mode, which does not work on network filesystems.

HTTP endpoints: `GET /healthz`; `POST /mcp`; `GET /v1/me`; `GET|POST /v1/users`; `GET|PATCH /v1/users/{user}`; `GET|POST /v1/users/{user}/tokens`; `DELETE /v1/users/{user}/tokens/{id-or-prefix}` (`me` works wherever a user is expected); `GET /v1/feedback` (agent feedback; admins see everyone's, others their own; `?status=all|open|...`, `category`, `tool`, `user`, `since`, `limit`); `GET|PATCH /v1/feedback/{id}` (triage); `GET /v1/projects/{project}/export`, `POST /v1/projects/import` and `POST /v1/projects/import/preview` (JSONL, your own projects); and, for admins only, `GET /v1/admin/feedback-db` (gzip snapshot of the separate feedback database), and `GET /v1/admin/db` (gzip snapshot of the whole database). To restore a backup, stop the server, gunzip the snapshot over the database file (removing any `-wal`/`-shm` files next to it), and start the server again. JSON responses use the CLI envelope `{"ok": ..., "data" | "error": ...}`.

```bash
claude mcp add --transport http ptm-remote https://<host>/mcp --header "Authorization: Bearer $(cat ~/.config/ptm/token)"
```

### Worker mode

For a small model doing one leaf task, the server can serve just that task: `POST /mcp?worker=PTM-12&agent=cedar` over HTTP, or `ptm mcp --worker PTM-12` over stdio (agent name from `$PTM_WORKER_AGENT` or `--actor-name`; without one it is `worker-<key>`). The connection lists two tools, with no notes list, planning tools or team docs:

- `ptm_task` claims the task and returns its packet: spec, file refs, verify commands, prerequisite results, notes sharing a file or tag in full, every other active note as one line (its `summary`, or its title; pinned first, then newest, within about 2 KB, `(+N more)` for the rest), and the stop instruction.
- `ptm_finish {outcome: "done"|"escalate", report, file_refs?, evidence?}` ends the work. While the task has an open dispatch run, the task stays claimed for the harness and `done` is recorded as a comment. Otherwise `done` completes the task and `escalate` returns it to `todo`. `escalate` does what `ptm_update {action: "escalate"}` does, with `evidence` as the failing output.

Worker mode on its own only narrows what a model sees: your own token still opens the full server. For a real boundary, give the worker a **worker token** (PTM-335) instead of your own. Mint one with `ptm_team {action: "worker_token", task, name?, ttl?}` (on the hosted server; `name` is the worker's agent name, default `worker-<key>`), or `ptm token create --worker PTM-12 [--agent cedar] [--ttl 2h]`, or `POST /v1/users/me/tokens {"worker_task": "PTM-12", "agent"?, "ttl"?}`. The task must be one of your leaf tasks that is not done or cancelled. The reply shows the `ptm_w_...` token once, with the `mcp_url` to connect to. A worker token:

- opens only `/mcp?worker=<its task>` (the key in any case), as its own agent: a different `?agent=`, another task, the full `/mcp` and every `/v1` route are refused with 403 `ACCESS_DENIED`, so it can never mint, list or revoke tokens;
- lasts 24h by default and 7d at most, and stops working (401) when it expires, is revoked, or its task is done, cancelled or deleted; one bound to a dispatch run also stops when that run ends;
- is listed with your tokens (`worker_task`, `worker_agent`) and revoked like any other: over MCP with `ptm_team {action: "tokens"}` and `ptm_team {action: "revoke_token", token: <id or prefix>}`, or `ptm token list`/`revoke`.

T3 Code workers are not covered: they use the machine's normal ptm MCP entry and have a shell that can read your own token from disk, and T3 has no per-thread MCP config yet. They stay under the server-side dispatch guards. openai_compat workers never talk to the server, so they need no token. A dispatch adapter that does connect to worker mode says so (`worker_mcp` in its ptm-link capabilities); its launch then gets a worker token minted for the run, acting as the run's agent and bound to the run, which ptm-link hands it with the `/mcp?worker=` URL and the server blanks from the stored launch command once it finishes (PTM-494). No adapter does yet.

### ptm-link: team messages on your machine

`ptm-link` connects the AI agents on one machine to the ptm server. It is only a client, with no database, so it can run on machines that must not run ptm itself.

On each computer where agents work, the user runs one command. It downloads `ptm-link` to `~/.local/bin`, finds their API token (in `~/.config/ptm/token`, `$PTM_REMOTE_TOKEN`, or the MCP settings of their agents for this server; otherwise it asks), starts it in the background (systemd `--user` on Linux, launchd on macOS), adds its hooks to Claude Code, Antigravity and Codex, and waits until it is connected. T3 Code runs Antigravity with a profile folder of its own (`~/.t3/userdata/providers/antigravity/<profile>/`, under `$T3CODE_HOME` when set), which reads that profile's `config/hooks.json` rather than `~/.gemini/config/hooks.json`, so `ptm-link` adds its hooks there too (on install and after each self-update):

```sh
curl -fsSL https://<host>/link/install.sh | sh     # the same address the MCP connection uses, without /mcp
ptm-link status
ptm-link uninstall                                  # stops it and removes its hooks
```

`ptm-link status` also checks each agent harness on the computer (Claude Code, Antigravity, Codex, Cursor, T3 Code), found by its program on `PATH` or its config folder. For each one it reads the ptm MCP entry and reports one of: `ok` (HTTP, pointing at this server), `missing`, `disabled`, `stale_url` (HTTP, pointing at another server), `local_stdio` (runs a local `ptm mcp` with its own database), or `inherited` (T3 Code, whose agents use each provider's own config). For Claude Code it follows that program's precedence for the current directory: local scope, then the project's `.mcp.json`, then user scope. It prints the file and the URL's scheme, host and path, never a header, token or query string. `ptm-link status --json` prints the link status and this scan as a single JSON object.

It keeps itself up to date: when it connects, and whenever the server publishes a new build (`make publish-link`), the server offers the build for its system with a SHA-256 hash. If that differs from the running program, `ptm-link` downloads it from the same server, checks the hash and that the new program starts, replaces itself, refreshes its hooks and restarts in place. A build that does not start is refused and logged, and the running one stays. The replaced program is kept as `ptm-link.previous` beside it. To go back to it, run `touch ~/.config/ptm/link-no-update` (or the server offers the new build again), `mv ~/.local/bin/ptm-link.previous ~/.local/bin/ptm-link`, then `~/.local/bin/ptm-link install`; delete `link-no-update` once a fixed build is published. Before restarting it finishes what a restart would lose: it refuses new dispatched scripts and launches (the server holds those runs and launches them afterwards) and waits for running link commands, scripts and API workers, and for the server to collect their results, for at most 35 minutes before cancelling what is left. `ptm-link status` shows its build. To keep a computer on its own build (a development build, say), create `~/.config/ptm/link-no-update` or set `$PTM_LINK_NO_UPDATE=1` (ptm's on/off variables take 1/0, true/false, yes/no or on/off). A `ptm-link` from before self-update cannot do this: agents on that computer are told, ahead of every `ptm_next`, to rerun the install command once.

It also runs work the server dispatches to the computer. When it connects, every 15 minutes, and on `runner.probe`, it reports a capability snapshot to `POST /v1/link/capabilities`: its OS and architecture, its runner adapters (`script` always; `t3` when the `t3` command is installed; `openai_compat` for the free and near-free OpenAI-compatible APIs, offering each provider whose key is set in the environment or in `~/.config/ptm/providers.env` (mode 0600, or `$PTM_PROVIDERS_ENV`), plus keyless ones such as OVHcloud, probed anonymously; each key is checked with `GET {base}/models`, which spends no chat quota, and only providers whose probe passes (`status: ok`, or `rate_limited` when the key works but is out of quota) are offered, with their live chat models (at most 50, `models_total` counting all) and `checked_at`; a passed probe is trusted for an hour, a transient failure is retried after five minutes, and a changed key re-probes at once) with the providers and models they offer, the checkouts of your projects it knows (from its agents' sessions and the projects' registered roots that exist there, with `origin/HEAD` as the default branch), its concurrency limit, and whether it takes dispatched work. The server then sends it `script.run` (argv in a checkout, never through a shell unless `shell` is given; the result is compact: `ok`, `exit_code`, and an output tail only on failure) and `runner.launch` / `runner.inspect` / `runner.deliver` / `runner.cancel` / `runner.probe` over the same command channel as the git commands. Long commands (`script.run`, `runner.launch`) run in their own four worker slots, so they never hold up a merge; `runner.cancel`, `runner.deliver` and `runner.inspect` take no slot, so neither those nor long verifications and merges hold them up. Destructive or deploy commands are refused unless the run was approved (`APPROVAL_REQUIRED`). An `openai_compat` run is a tool-calling loop over the prompt packet with tools that work only inside the run's checkout (read, list, search, write, edit, `run_command`, `finish`). `run_command` takes an argv, never a shell string, and is never destructive or deploy. It refuses network clients (`curl`, `wget`, `ssh`, ...), git remote, config and credential operations (`push`, `fetch`, `pull`, `remote`, `config`, `-c`, `-C`, `--git-dir`, ...) and paths outside the checkout (absolute, `~`, or through `..`). On Linux it runs in a bubblewrap (`bwrap`) sandbox: no network, a clean environment with a temporary `HOME`, read-only system and toolchain directories, read-only git directories, nothing of the user's home or `~/.config/ptm` but the toolchains and git directories just named (credentials in their config files, such as a token in a remote's URL or in Cargo's `config.toml`, are taken out of what the command sees, and Cargo's `credentials.toml` is hidden), and only the checkout, `/tmp` and a Go build cache kept apart from the user's (`~/.cache/ptm/sandbox/go-build`) writable. On macOS it runs under `sandbox-exec` with a generated Seatbelt profile that denies everything by default: no network but loopback (tests can serve on localhost, and, unlike on Linux, a command can also reach services listening on this Mac), nothing readable under `/Users`, `/Volumes`, the temporary folders or the system keychains except the checkout, toolchains, directories on `PATH` and git directories, only the checkout, the temporary `HOME` (which holds `TMPDIR`) and `~/Library/Caches/ptm/sandbox/go-build` writable, git directories read-only, cargo, Go and git config files that hold credentials unreadable (a clean copy is used instead), and no Mach services but the user database. A computer with neither (Linux without a working `bwrap`, user namespaces off, or another OS) offers the model no `run_command` at all; its work is still checked by the task's `verify_cmds`. When ptm's verification fails, `runner.deliver` resumes a run that ended with `finish` (outcome `done`): the model gets its conversation back with the failure as a new message, in the same checkout and under the same handle, so it gets the task's verify retries like any worker; a run that failed, escalated, timed out or was cancelled is not resumed. After every model turn the run's state (its conversation as of the last whole turn, usage, queued messages and call settings, never the API key) is kept in `~/.local/state/ptm/runs/<handle>.json` (mode 0600, under `$XDG_STATE_HOME` when set), so if `ptm-link` restarts or crashes mid-run, `runner.inspect` reports the run `missing` with `interrupted: true` and the usage it counted, and `runner.deliver` resumes it from that turn with the key looked up again; the file goes when the run fails, is cancelled or times out, and a run that finished `done` keeps it for an hour so a verify failure can still resume it. It reports exact token usage (its running total, across a resumed run's legs) with each `runner.inspect`, and the server, which has no hooks for such a run, records the growth since the last inspect on the run's task attempt (provider, model, effort, band, tokens) and in model usage (requests and tokens per provider, model and day), so polling a run again never counts it twice. It ends `rate_limited` with `resume_at` when the provider's limits or quota stop it, and is hard-cancelled. `runner.cancel` carries a `reason` (`user`, `rate_limit`, `provider_error`, `redirect`, `escalation` or `setup_failed`; empty means `user`), and a soft-stopped T3 thread, and its hooks' denials, are told that reason, so a worker ptm stopped for a failover is never told the user cancelled it. API keys stay on the computer and go only to their provider's own URL. When `runner.launch` names the agent the server pre-claimed for the run, the new thread's session (`t3:<threadId>`) is bound to that agent and the run records its thread; if the thread's first hook already joined under a name of its own, that name is retired, and `ptm-link` switches the session to the pre-claimed agent. The thread's agent is told its name and `Assigned KEY on branch B (parent: P); follow your prompt packet.` Its prompt packet's "When finished" section names only tools it has: a thread has the full ptm MCP and no `ptm_finish`, so it ends its turn to report (the Stop hook hands the run to verification, with the session's final message as its report: Claude's `last_assistant_message`, else the transcript's last assistant text; for Antigravity, the current turn's last reply in the hook's `transcriptPath` log, waiting up to a second for it to be written; redacted and cut to its last 16 KiB; a consult's advice JSON reaches the orchestrator this way) and escalates with `ptm_update {action: "escalate"}`, which the server passes to the run; an `openai_compat` run calls `finish`. While a run is open, nobody can complete, delete, release, cancel, block, unblock or reopen its task, through the MCP tools (including the hidden legacy ones) or the REST task endpoints and the team page's release: the agent name a caller passes proves nothing, so the refusal (`CONFLICT`, HTTP 409) does not depend on it. A cascading delete, a cancel or a `complete_children` done of a parent whose subtree holds such a task is refused too. Only the run's own agent's `escalate` goes through, to the run. To take the task back, cancel the run from the Dispatch tab; once it has ended, the task can be changed again. To refuse dispatched work on a computer while keeping messages and hooks, create `~/.config/ptm/link-no-dispatch` or set `$PTM_LINK_NO_DISPATCH=1`: it reports `dispatch_enabled: false`, the server refuses to queue dispatch commands for it, and `ptm-link` refuses any that arrive (`DISPATCH_DISABLED`).

When a dispatched run in a T3 Code thread is cancelled, `ptm-link` records the thread in `~/.local/state/ptm/link-cancelled.json` (or under `$XDG_STATE_HOME`). From then on the hooks refuse that thread's file edits and tell its agent to stop, even while the `ptm-link` daemon is not running. T3 Code has no command to interrupt a thread, so a step already running finishes; open the thread to abort it.

The hooks belong to the user, not to a repository, so they work in every repository and worktree. Each finds its project from the `project: "KEY"` in AGENTS.md, or from the project's registered path. Agents on a computer that has never run `ptm-link` are told the command ahead of every `ptm_next` reply (and the `ptm prime` session summary), and in the MCP server instructions, until it connects from there or the user declines it there.

The server hands out the programs in `link/` next to its database. `make publish-link` builds them for Linux and macOS (arm64 and amd64) and copies them there. Without them there is no installer and no notice. `/link/install.sh` uses `--public-url` (`$PTM_PUBLIC_URL`) when configured and otherwise honors `X-Forwarded-*` headers only from loopback proxies or with `--trust-proxy`.

| Agent | Between steps | Waking when idle | Edit checks |
|---|---|---|---|
| Claude Code | yes | in T3 Code | yes |
| Antigravity | yes | in T3 Code, or by resuming a closed `agy` conversation | yes |
| Codex | yes (untested) | in T3 Code (untested) | yes (untested) |

An agent is on the team only while it has work: a claimed task, files it claimed, a merge turn, a dispatch run, an unanswered `needs_reply` question, or an unread message from the user. When its turn ends holding none of these it leaves, and its name is freed; its next prompt brings it back, as the same agent if the name is still free. Agents cannot message an agent that left. The team page lists sessions that finished in the last day under **Finished sessions**, and a message from the user there brings one back and wakes it. An agent without hooks never reports the end of its turn, so once it holds nothing it leaves about 2 minutes after its last ptm call; passing its name again brings it back. When a T3 Code thread is archived or deleted, `ptm-link` ends its agent and puts its tasks back to `todo` with a comment.

An edit is blocked when another agent has claimed the file, or has edited it in the same checkout. In separate worktrees the agent only gets a warning. Edits made by shell commands are not checked. If `ptm-link` or the server is down, agents carry on without it.

#### Verifying a task without an LLM

`ptm-link providers` checks every provider's key on this computer now and prints one line per provider: its status (`ok`, `auth_failed`, `rate_limited`, `unreachable`, `error`, or `no_key`), its chat model count, and the key's variable name, never the key or the provider's reply. `--models` lists the models; `--json` prints the probes as JSON.

`ptm-link verify KEY` checks a task's work in the current checkout (`--dir` for another) and spends no LLM tokens:

- It runs the task's `verify_cmds` in order with `sh -c`, each in its own process group with a time limit and an allowlisted environment (`PATH`, locale, `TMPDIR`, compiler and Go/Rust toolchain settings; `HOME` is a fresh temporary directory, Go and Rust caches stay pointed at the real ones; nothing named like a key, token or secret, and no `PTM_*`), inside the same sandbox as `run_command` (bubblewrap or Seatbelt) where one works (no network, `GOPROXY=off` so a missing module fails at once, nothing of the user's home, only the checkout, `HOME`, the temporary directory and the sandbox's own Go build cache writable; on a computer without one the commands run unconfined and the report says so) (`--cmd-timeout`, default 10m; `--timeout` for the whole run, default 30m), and stops at the first failure unless `--keep-going`.
- It lists the files the checkout changed (commits since the branch left its parent branch, from the ptm-link worktree record or the default branch, or `--base REF`, plus staged, unstaged and untracked files) and compares them with the task's `file_refs` (paths, directories, globs; `:symbol` and `#anchor` suffixes are ignored). Under `file_scope_policy` `warn` (or unset) files outside them are listed; under `strict` they fail the run; `off` skips the check.
- It prints a compact report: one line per passing command, a redacted output excerpt (at most 4 KiB) for a failing one, and the out-of-scope files. `--json` prints it as JSON.
- It records the run as one verify attempt (`verify_attempts`, `verify_passed`) in the task's telemetry (`--no-report` skips this) and exits with status 1 when a check fails.
- The verification `git_merge` runs before it lands a branch is reported as a recheck: when it passes and the attempt's last verify run passed too, it is not counted again, so a dispatched run whose `verify.run` passed first time keeps `verify_attempts = 1` and counts as first-pass. A failed recheck counts as an attempt.

`--cmd`, `--ref` and `--policy` replace the task's values; with them and no task key it checks without the server.

#### Programmatic git lifecycle

When `ptm-link` is connected, `ptm_team` exposes four compact actions (`git_branch`, `git_commit`, `git_merge`, `git_resume`) that run git choreography deterministically on the agent's machine and always merge back into the task's recorded parent branch:

- `git_branch`: creates or adopts a task worktree/branch and records its starting parent branch (`main` or any feature/release branch). A task branch pushed from another machine is picked up from the remote instead of started again. A child task's parent branch is its parent task's integration branch (below).
- `git_commit`: runs secret-checked, scoped checkpoint commits (explicit `files` or session-edited files, defaulting the message to `<KEY>: <title>`). A made-up test value that looks like a secret can be marked with `ptm:allow-secret` in a comment on its line; binary files are not searched and are named in the reply (`not_scanned_for_secrets`). `git_resume` checks only the lines that neither side of the merge had. A git command that runs hooks (commit, merge) may take 4 minutes, or what `~/.config/ptm/link-git-hook-timeout` or `$PTM_LINK_GIT_HOOK_TIMEOUT` says (a duration such as `90s`; ptm waits 5 minutes for the whole operation).
- `git_merge`: acquires the serialized `merge_start` turn, fetches and merges the parent branch, halts on conflict with a redacted conflict packet + landed task resolutions, runs `verify_cmds` and `file_scope_policy` checks on the merged result, non-force pushes with retry if the remote moved, fast-forwards the local parent branch (when only that fails, the merge still counts and `cleanup_warning` gives the command to catch up), reports `merge_done`, and removes the worktree/branch if ptm made the worktree (one made by T3 Code or by hand stays, with its branch).
- `merge_strategy: pr` (a project setting: `ptm_team {action: "settings", merge_strategy: "pr"}` or the team page's Pull requests toggle; default `direct`) is for repositories whose parent branch is protected: `git_merge` takes no merge turn, merges the parent into the task branch and verifies it as usual, then non-force pushes the task branch and opens a pull request with `gh` (or reuses the open one), returning `status: "pr_opened"`. The task is blocked on a `gh_pr` wait and ptm completes it, with the resolution recorded meanwhile, when the PR merges; a closed PR surfaces it in `due_for_review`. Dispatch runs do the same and end as succeeded once the PR is open. The worktree is kept for review changes.
- `git_resume`: checks that conflict markers are resolved, commits the merge resolution, and completes the verify/push/cleanup pipeline (or aborts with `gave_up: true`).
- **Hierarchical task branches** (PTM-529): every task with children gets an integration branch (`ptm-<n>`), created on demand from its own parent's branch (the outermost from the main checkout's branch or an explicit `parent_branch`). Children branch from it and merge into it; before each child lands, the chain of parent branches first takes in their own parents (a sync conflict pauses in a sync worktree for `git_resume`). When a parent's last child is done (`ptm_done`, a dispatched run, or a merged PR), the server sends ptm-link `git.land`: the parent branch is synced, verified with the parent's and all its descendants' `verify_cmds`, landed in its own parent branch (or opened as a PR under `merge_strategy: pr`, the parent then waiting on it), deleted, and the next parent up is landed in turn. A conflict or failed check lands nothing and files a bug task under the parent, which reopens it; finishing that task lands it again. Dispatch runs use the same branches (`git.ensure_branches` creates them before T3 cuts its worktree). Landing takes no merge turn and posts a ptm event to the team instead of a merge notice.
- Every merge that lands (`git_merge`/`git_resume` reaching `merged`, or a manual `merge_done` with a commit) is announced to every other agent on the team in one broadcast naming the agent, task, target branch, commit and files, so they can merge the moved branch into theirs. It has no `needs_reply`, wakes no one and holds up nothing; a merge given up announces nothing.

## CLI Quickstart & Web UI

```sh
# Register a project and bind it to its repo path for cwd auto-detection
# (keys: 2-10 uppercase letters/digits starting with a letter; no - or _, since task keys are KEY-N)
ptm project create "Lowlight" --key LOW --path ~/Developer/Lowlight

# Add a user decision and dependent atomic agent tasks
ptm add "Choose concurrency model" --for user --kind decision --desc "1:1 OS threads vs M:N green threads"
ptm add "Implement ThreadPool" --depends-on LOW-1 --files std/sync/pool.ll --accept "ThreadPool tests pass" --verify-cmd "go test ./..." --file-scope-policy warn
# --files and --verify-cmd are repeatable, one entry per flag: commas are kept, so `--files "pool.ll:Spawn,Join"` is a single ref

# Break a larger task into sequential subtasks
ptm add "Port std/net"
ptm split LOW-3 --into "TCP sockets" --into "UDP sockets" --into "TLS wrapper" --chain

# CLI session workflow (when not using MCP)
ptm next --json
ptm context LOW-2 --json
ptm start LOW-2
ptm done LOW-2 --resolution "Implemented ThreadPool"
ptm done LOW-5 LOW-6 --resolution "Covered by the pool rewrite"   # several at once, atomically
ptm done --title "Fix README typo" --resolution "Corrected install path"   # record work already finished without a task
ptm why-blocked LOW-7                                                 # explain inherited blocks
ptm search "pool" --match word                                        # word (default) | prefix | substring

# User answers decision in chat (or in Web UI); --by-user is required when an agent records it
ptm resolve LOW-1 --by-user --resolution "Use 1:1 OS threads"

# Mark a subtree stale when code changes
ptm flag-update LOW-3 --reason "Syscall signature changed; update socket bindings"
ptm clear-update LOW-3 --recursive --note "Updated specs"
ptm stale-rule add LOW-9 --when LOW-3 --reason "Socket API will change"   # flag LOW-9 once LOW-3 is done
ptm project rename LOWTEMP LOW --renumber   # new key for the project and all its tasks
ptm project merge LOWTEMP LOW           # move every task and note into another project
ptm move TMP-3 --to-project LOW         # move one task with its subtasks (new keys, links kept)
ptm project reset LOWTEMP --dry-run     # reset: delete tasks and notes; delete: the project too (--yes to do it; an agent also needs --by-user)
ptm project removals                    # which projects were deleted, reset or replaced, and by whom
ptm activity --limit 100                # activity log, newest first

# Project notes: durable memory that is not a task
ptm note add "Tests use t.TempDir()" --body "Never point tests at the real DB." --tag testing --pin
ptm note list

# Portable JSONL backup / migration between local and hosted databases
ptm export                              # writes .ptm/ (project.json + sorted *.jsonl)
ptm import --dir .ptm                   # recreates project keeping keys (--force to overwrite)
ptm import --force --dry-run            # preview what --force would create and delete; writes nothing
# Not in an export: dispatch and team settings, agents, runs, task attempts, usage and the activity log (docs/AGENT_GUIDE.md)

# Dispatch: preview a route, then start it (the ptm MCP server carries out the request)
ptm dispatch plan LOW-2
ptm --actor user dispatch run LOW-2 --band 3
ptm dispatch runs --active

# Launch the local Web UI (http://127.0.0.1:8787)
ptm serve --open
```

Optional git pre-commit hook to keep `.ptm/` synced in git history:

```sh
# .git/hooks/pre-commit
ptm export --quiet && git add .ptm/
```

### Web UI security

Every `ptm serve` API request needs an API token, on every address including loopback. Create one with `ptm token create --name web` and paste it into the sign-in dialog. The login cookie is marked `Secure` when the page came over HTTPS; behind an HTTPS proxy on another computer, set `$PTM_TRUST_PROXY=1` so that `ptm serve` believes its `X-Forwarded-Proto` header (a proxy on the same computer needs nothing). Scripts send `Authorization: Bearer ptm_...` instead.

- Each request runs as the token's user and sees only that user's projects.
- The browser keeps the token in an `HttpOnly`, `SameSite=Strict` cookie for 90 days (`Secure` behind HTTPS). **Sign out** clears it, and `ptm token revoke` ends the session everywhere.
- On a loopback bind the `Host` header must be a loopback name, which blocks DNS-rebinding attacks. Other binds (`--host`) skip this check. Use HTTPS or a private network such as Tailscale for them, because plain HTTP sends the token unencrypted.
- Cross-site requests (`Origin` or `Sec-Fetch-Site` from another site) are rejected.
- Writes must send `Content-Type: application/json`, so web pages can't forge them with simple form or `text/plain` posts.

Tokens protect the HTTP servers. The CLI and the stdio MCP server open the database file directly as `local`, so anyone who can read that file does not need a token.

API requests act as the **user** unless they send `X-PTM-Actor: agent`. Agents calling the API directly should always send that header so the for:user guardrails apply.

### Dispatch: web, API and CLI

The **Dispatch** tab hands ready tasks to agents or scripts on your `ptm-link` machines and shows what they are doing. It opens with a summary (mode, active runs, what waits on you, machines available, providers rate limited) and one **Waiting on you** card for run approvals, merge reviews and failed requests. **How dispatch works**, at the bottom, explains bands, cost tiers, risk levels, worker-ready and the modes.

- **Active runs** shows one card per live run: the task and its title, the state with a sentence on what it means, model, effort, band and machine, how long it has run, the latest status note, verify attempts, task branch and a link to the T3 thread. **Cancel** asks inline for an optional reason, then stops the worker and keeps its work committed on the task branch. **Change model** moves the run to another band (same machine and worktree, so the work carries over). Runs waiting for your approval come first and link to their approval decision: resolve it to launch, cancel it to drop the run.
- **Start a run.** Type a task key, or pick one of the project's ready tasks by title. ptm previews the route as soon as you choose it: in a sentence, what would run, on which machine and model, the band and cost tier, whether it needs your approval (R3), and, when it cannot go yet, why and what to do (no machine, its machine offline and since when, every pool cooling, no model in the band, file overlap, waiting on dependencies, readiness gaps). The full candidate list is under a disclosure, and **Advanced** lets you pick a band or a model instead of the router. **Start** (or **Ask for approval**) starts it.
- **Finished** (collapsed) lists the latest 30 ended runs with their result, model, duration and summary; failed and cancelled runs can be **retried**. A run whose task has no `verify_cmds` never merges unchecked. Once its file-scope check passes, a read-only **reviewer** model reads `git diff parent...branch` against the task's description and acceptance criteria first (phase `reviewing`; the run table marks it `reviewer`). The reviewer runs `review_band_offset` bands above the worker (default 2, 0–8, capped at band 9; `ptm dispatch settings --review-band-offset`), goes up a band at a time when nothing is available there, and prefers another model company. It never waits for launch approval: a band whose only models need approval is skipped. An OpenAI-compatible reviewer gives its verdict as `verdict`, `reasons` and `changes` arguments of its `finish` tool; a session reviewer ends its report with a JSON verdict object; and a plain `Verdict: approve` line at the end of a report counts too. Its verdict: **approve** merges the change, and the task's resolution names the reviewer; **request_changes** sends the changes back to the worker like a verify failure (counting against verify retries), and the next finish is reviewed again; No verdict, or a reviewer that fails, escalates or is rate limited, hands the change to another reviewer one band higher, whose brief carries what the earlier ones found (up to 3 reviewers per finish of the worker). Review decisions go to a higher-level model before they reach you. **defer**, a reviewer you cancelled, no reviewer left up to band 9, or 3 reviewers without a verdict brings the change to you (phase `awaiting_review`), behind a decision that names the branch, the `git diff` to read and every reviewer's notes. Completing that decision as an agent does not merge it: the run's note says it needs your approval. Resolve it to merge the change and complete the task; cancel it to stop the run (the branch is kept) and choose what happens next. Cancelling the run withdraws its reviewer and your review.
- **Settings** (collapsed, each field with a one-line explanation): mode (`manual`, `supervised`, `auto`; see **Auto-dispatch** below), pause, and whether models that train on the code they are sent may run this project's tasks; the parallel caps and the approval tier; retry, escalation and failover limits and the diagnosis (consult) band; the reviewer offset and starting-band learning. **Machines and models** (collapsed) shows what each `ptm-link` last reported and which are offline (only connected machines count as available), providers in cooldown, and the model ladder, where profiles can be enabled or disabled. Per-model cost is on the All Projects page.

**Auto-dispatch.** In mode `auto` (off by default; every project starts in `manual`), the MCP server's dispatch tick (every 15 seconds) also starts ready work by itself: unblocked, unclaimed agent leaves that pass the readiness check (`trivial`, `easy` or `medium`, with a description, a specific file_ref and a way to verify), with `verify_cmds` first since they merge without your review. It routes them as a first dispatch would (starting-band exploration included) but only to free (expense tier E0) models on machines whose `ptm-link` is connected. It never asks you anything: a task whose run would need approval (the policy's R3 gate, an approval-tier model), has no free candidate, overlaps the files of another run or agent, or would pass `max_parallel_runs` is left for a later tick or for you. It starts only a task's first run; a task that already had one (cancelled, rejected or failed) waits for you. After a run fails to launch, the project gets no new auto-dispatched run for 10 minutes. `dispatch_paused` stops it. Auto mode also lets R2 steps (such as starting a run on a task without `verify_cmds`) through without a confirmation.

`ptm serve` cannot reach `ptm-link`; only the MCP server (`ptm mcp --http`) can. So starting, cancelling, retrying and redirecting a run records a **dispatch request**. The MCP server picks it up within about two seconds, carries it out, and records the run it made or why it failed. The page updates live. A retry with no band or model keeps the failed run's model and effort (or its band, if that model is gone), and answers that run's open "how should it continue?" decision, which would otherwise keep the task blocked.

The same operations as REST (`ptm serve`, token required):

| Method and path | What it does |
|---|---|
| `GET /api/v1/projects/{key}/dispatch/plan?task=KEY[&band=&provider=&model=&effort=&script=1]` | Route preview; nothing starts |
| `GET /api/v1/projects/{key}/dispatch/runs[?active=1&task=]`, `GET /api/v1/dispatch/runs` | Runs, newest first |
| `POST /api/v1/projects/{key}/dispatch/runs` | `{task` or `tasks[], band?, provider?, model?, effort?, parent_branch?, script?}`: 202 with the requests |
| `GET /api/v1/projects/{key}/dispatch/requests[?open=1]` | Requests and their outcomes |
| `GET`/`PATCH /api/v1/projects/{key}/dispatch/settings` | Dispatch settings |
| `GET /api/v1/dispatch/runs/{id}` | One run |
| `POST /api/v1/dispatch/runs/{id}/cancel`, `retry`, `redirect` | `{reason?}` / `{band?, provider?, model?, effort?}`: 202 with the request |
| `GET /api/v1/dispatch/machines` | What each `ptm-link` machine reported |
| `GET /api/v1/dispatch/models[?project=&band=]`, `PUT /api/v1/dispatch/models`, `DELETE /api/v1/dispatch/models/{id}` | Model ladder and provider cooldowns; save or delete a profile |

Every write is the user's: a request with `X-PTM-Actor: agent` gets `403 FORBIDDEN`, so an agent cannot raise its own autonomy, budget or model. Pausing and resuming a single run is not available yet; pause the whole project with `dispatch_paused`. No MCP tool was added for dispatch.

On the machine with the database, `ptm dispatch` does the same: `plan`, `run`, `runs`, `requests`, `cancel`, `retry`, `redirect`, `settings`, `machines` and `models`. Writes need `--actor user`.

## Agent Integration

**Over MCP (no `ptm` command needed).** Once an agent is connected to a ptm server, tell it "set up ptm in this repository", or run the server's `ptm_setup` prompt. `ptm_guide {topic: "setup", project}` returns the `AGENTS.md` section, the skill file and the steps, and the agent writes them. Do the same to refresh a repository after ptm changes. On a hosted server the steps also remove `ptm prime` hooks and MCP entries that would need a local `ptm`.

**With the CLI,** on a machine that runs `ptm` itself: configure Antigravity, Claude Code, or Codex in one command (idempotent; re-running updates the marked `AGENTS.md` section and hook/MCP config without clobbering existing settings):

```sh
ptm setup all                           # configure Antigravity, Claude Code, and Codex together
ptm setup antigravity                   # .agents/hooks.json, .agents/skills/ptm/SKILL.md, AGENTS.md, ~/.gemini/config/mcp_config.json
ptm setup claude                        # .mcp.json, SessionStart/PreCompact `ptm prime` hooks, AGENTS.md
ptm setup codex                         # .codex/skills/ptm/SKILL.md, .codex/config.toml, AGENTS.md
ptm setup claude --remote https://<host>  # hosted MCP + remote `ptm prime` hook (reads $PTM_REMOTE_TOKEN)
# Re-running setup without -p keeps the -p pin already in the ptm prime hooks; a different -p replaces it (both are reported).
ptm prime                               # compact <= 40-line orientation (--format antigravity for SessionStart JSON)
```

Session hooks run outside the per-command agent sandbox, so local `ptm prime` can read `~/.local/share/ptm/ptm.db` directly.

Or output the raw snippets manually for any repository's `AGENTS.md` or skill file:

```sh
ptm init-agent-docs --format agents-md
ptm init-agent-docs --format skill
```

Run `ptm guide` (or call `ptm_guide` via MCP) for the core agent guide, `ptm guide --topic reference` for every parameter, reply field and the old→new tool-name mapping, or `ptm schema` for the CLI contract and CLI exit codes (`0`=ok, `1`=error, `2`=validation, `3`=not found, `4`=conflict/cycle, `5`=workflow guardrail, `6`=authentication or permission: `UNAUTHORIZED` / `ACCESS_DENIED`).
