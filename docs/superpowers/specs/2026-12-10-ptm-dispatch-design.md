# Active dispatch, runner adapters, model routing, and failover: design

Date: 2026-12-10 · Status: approved by user 2026-12-10 (PTM-300, with clarifications) · Task: PTM-258 · Epic: PTM-257

Informed by resolved user decisions **PTM-261**, **PTM-262**, **PTM-263**, **PTM-264** (including its 2026-12-09 amendment), and the approval **PTM-300** (2026-12-10) and evaluated against [`docs/PRINCIPLES.md`](../../PRINCIPLES.md).

---

## Intent & What the User Decided

`ptm` currently provides cross-session task memory and multi-agent team coordination (`PTM-191` / `docs/superpowers/specs/2026-12-09-agent-team-design.md`): agents claim tasks, receive pushed messages via `ptm-link`, avoid file collisions, and coordinate merges. However, the user still has to pick which model or harness to start, open each session manually, wire branches/worktrees, monitor rate limits, and manually re-dispatch work when a session hits quota or gets stuck.

This design turns `ptm` into an **active dispatch and execution layer** spanning the Pi server (control plane) and `ptm-link` (execution plane): `ptm` selects the cheapest reliable execution path (a deterministic zero-token script, a cloud small/fast model, a strong model, or bounded parallel workers), launches and monitors runs behind swappable harness adapters, verifies outputs independently before marking tasks done, and recovers cleanly from verify failures, rate limits, and machine disconnects.

What the user decided:

- **PTM-262 (Launcher & live visibility):** Launch agents inside **T3 Code** first so all activity remains live and inspectable in T3 threads, strictly behind a swappable `Runner` / launcher adapter. Once `ptm`'s own Web UI (`PTM-259`) and native apps (`PTM-267`) are rich enough to replace T3, launching and live visibility move there cleanly without changing `ptm` orchestration.
- **PTM-263 (Model routing):** Route to **cloud small/fast tiers across existing providers first** (e.g., Claude Haiku/Sonnet-low, Gemini Flash/Flash-Lite/Carbon-low, Codex mini), while keeping the model/capability registry provider-agnostic and open so local models (Ollama, llama.cpp, MLX over Tailscale in `PTM-266`) plug into the same registry later.
- **PTM-264 + 2026-12-09 amendment (Gradient autonomy):** Model autonomy as a **configurable risk gradient**, not a binary toggle, refined iteratively over time. Nondestructive git operations (**worktrees, edits, checkpoint commits, tested merges to the parent branch, and non-force pushes**) run autonomously with live visibility. **Deploys** require user approval right now (configurable/revisable later). **Destructive operations** (force-pushes, hard resets, branch/file/database deletions outside a task worktree) and **high-cost runs** remain behind hard `for: user` approval gates (`ptm_ask`).
- **PTM-261 (Interface trajectory):** Build a shared `ptm` backend dispatch & live-operations API powering `ptm`'s Web UI first, a thin T3 Code chat client (`PTM-259`), and eventually native platform apps (`PTM-267`) sharing the same controls, hooks, and live visibility.
- **PTM-300 approval clarifications (2026-12-10):**
  1. *MCP surface:* the MCP interface is not frozen and may change as needed, but it must not become bloated: a tool is added or reshaped only when it earns its prompt-token cost. Operator/dispatch controls still live primarily in the REST/SSE API, Web UI, and CLI.
  2. *T3 Code:* modifying T3 Code itself (for example, adding a native thread cancel/interrupt) is acceptable when necessary or useful. `ptm` may move away from T3 Code, so it must not become over-reliant on it: all T3-specific behavior stays behind the swappable `Runner` adapter, unless some form of T3 Code becomes the foundation of the `ptm` apps.
- **Branch model (`PTM-270`, user 2026-12-10):** Every task branches from whatever branch work was started in (its *parent branch* — `main` or any feature/release branch), records that parent branch at creation, makes as many checkpoint commits as sensible, and merges back into that exact parent branch. Never hard-code `main`.

---

## Goals, Non-goals, and Anti-goals

### Goals

- **Zero-token deterministic execution first:** Run scripts, verification commands (`PTM-250`), diff-scope checks, and git lifecycle (`PTM-271`/`PTM-273`) directly in `ptm-link` without waking an LLM.
- **Live-visible T3 dispatch behind a swappable `Runner` contract:** Start and steer T3 threads via `t3` CLI today while keeping the orchestrator independent of T3.
- **Provider-agnostic tier routing:** Map task `difficulty` (`trivial`/`easy`/`medium`/`hard`/`expert`) and readiness (`PTM-254`) onto a 9-band capability ladder of provider/model/effort candidates (band `0` = script), resolved dynamically against available providers, models and quota (§5.4, amended by `PTM-319`). Learning starting bands from attempt telemetry (`PTM-251`) is a separate recalibration step (`PTM-320`), not part of the router (`PTM-328`).
- **Automatic rate-limit failover without losing work:** Capture a safe WIP checkpoint commit on the task branch and hand off cleanly to another healthy provider or pause until `resume_at`.
- **Bounded escalation on failure (`PTM-256`, `PTM-318`):** Capture exact failing verify excerpts, triage the failure, consult a band-6 model for a diagnosis and plan, retry on the original band, then jump to the recommended band or move laterally to another company's model, rather than burning tokens looping or climbing one rung at a time.
- **Configurable risk-gradient autonomy (`R0`–`R3`) enforced in code:** Guarantee destructive/deploy/high-cost invariants in `ptm` and `ptm-link` rather than relying on agent prompt compliance.
- **Harness-driven verification and completion:** Mark dispatched tasks `done` only after deterministic verification (`PTM-250`) and merge (`PTM-273`) succeed.
- **No MCP `tools/list` bloat:** The MCP surface may evolve when a change earns its token cost (PTM-300), but this design adds no dispatch tools to it in Phase 1, so agents pay no extra tool-definition token tax for dispatch.

### Non-goals

- Implementing local model backends (`Ollama`, `llama.cpp`, `MLX`) — deferred to `PTM-266` using the registry defined here.
- Building the conversational natural-language intent planner/chat UI (`PTM-259`) or native platform apps (`PTM-267`) — this spec provides the backend dispatch & operations API they consume.
- Adding a database or MCP server inside `ptm-link` — the Raspberry Pi remains the single canonical SQLite database and server.
- Depending on changes to T3 Code. Upstream or local T3 Code changes (e.g., a native cancel/interrupt) are allowed when necessary or useful (PTM-300), but the design must work with stock `t3` and keep T3 knowledge inside `internal/link/t3`.

### Anti-goals

- Silently launching paid LLM sessions unprompted (`manual` dispatch mode is the safe project default).
- Letting a worker agent self-certify `ptm_done` without independent harness verification on dispatched runs.
- Infinite retry, failover, or escalation loops when a task or environment is broken.
- Hard-coding fast-moving vendor model slugs inside Go switch statements.
- Letting agent-to-agent messages or prompt injections bypass `R3` user approval gates or execute destructive git operations.

---

## Approaches Considered

### 1. Control Plane vs. Execution Plane

| Approach | Trade-off |
|---|---|
| **Pi SQLite control plane + stateless `ptm-link` execution plane over `/v1/team/stream` (Chosen)** | Matches existing architecture (`PTM-191`): Pi owns state, routing, and policy; each developer/runner machine initiates an outbound authenticated stream so NAT/Tailscale topologies need no inbound ports or SSH keys on the Pi. |
| Pi SSHs into worker machines to launch `t3` / scripts | Requires inbound SSH access and credentials on the Pi, breaks behind NAT, and duplicates `ptm-link`'s already-running daemon and local socket. |
| Put a local scheduler + SQLite DB inside `ptm-link` | Violates single-canonical-DB invariant, creates split-brain state across Mac/Pi, and prevents Web UI control from other devices. |

### 2. Cross-Process Coordination on the Pi (`ptm-web` and `ptm-mcp`)

On the Pi, `ptm-web.service` (REST API / Web UI / SSE) and `ptm-mcp.service` (MCP `/mcp` + `ptm-link` `/v1/team/stream`) run as **two separate OS processes** sharing `~/.local/share/ptm/ptm.db` in WAL mode.

| Approach | Trade-off |
|---|---|
| **Persist `dispatch_runs` & `link_commands` in SQLite, reusing `TeamHead` / `data_version` 400 ms polling (Chosen)** | Zero inter-process RPC or extra sockets; survives restarts of either service; every state change written by Web UI, CLI, or MCP is immediately visible to `/v1/team/stream` and SSE. |
| In-memory command queues inside `ptm-mcp` | Broken whenever the user clicks Launch/Pause/Cancel in the Web UI (`ptm-web` cannot reach `ptm-mcp` memory). |
| Merge `ptm-web` and `ptm-mcp` into one process | Unnecessary coupling; breaks existing deployment layout and independent service restarts. |

### 3. Agent Launch Path

| Approach | Trade-off |
|---|---|
| **T3 Code first via documented `t3 thread start` CLI behind swappable `Runner` interface (Chosen, PTM-262)** | Every agent runs inside a live, inspectable T3 thread with built-in worktree/provider/model flags, while `Runner` keeps all T3 knowledge isolated to `internal/link/t3` so `ptm`'s own Web UI/CLI/native runners can drop in later. |
| Headless provider CLIs (`claude -p`, `agy -p`) immediately | Lower per-launch overhead, but hides active agent streams from T3 Code until `ptm`'s own rich live operations UI (`PTM-259`) is ready. |
| Hard-code T3 thread IDs and CLI calls in `store` / `dispatch` | Locks `ptm` to T3 and violates Principle 6 (Cross-harness portability). |

### 4. Completion Certification

| Approach | Trade-off |
|---|---|
| **Harness-driven checkpoint, verify (`PTM-250`), and merge (`PTM-273`) before `ptm_done` (Chosen)** | Guarantees ground truth independently of whether a small or large model claims success; prevents untested or out-of-scope edits from landing on the parent branch. |
| Trust worker calling `ptm_done` | Fails Principle 4; small models frequently misread partial test output or edit unintended files. |

---

## Architecture & Component Integration

```
┌─────────────────────────────────────────────────────────────────────────┐
│ Interfaces (all talk to one shared backend API)                         │
│  Web UI (web/)   CLI (ptm dispatch)   Future T3 thin chat & Native Apps │
└───────────────────────────────┬─────────────────────────────────────────┘
                                │ REST + SSE (/api/v1/...)
┌───────────────────────────────▼─────────────────────────────────────────┐
│ Pi Server (ptm-web.service & ptm-mcp.service sharing SQLite WAL)        │
│                                                                         │
│  ┌─────────────────────┐  ┌──────────────────┐  ┌────────────────────┐  │
│  │ Dispatch Orchestrator│  │ Model Router     │  │ Risk Policy Engine │  │
│  │ & State Machine     │◄─┤ (tier/health/    │◄─┤ (R0..R3 gradient   │  │
│  │ (internal/dispatch) │  │  telemetry/deps) │  │  + ptm_ask gates)  │  │
│  └──────────┬──────────┘  └──────────────────┘  └────────────────────┘  │
│             │ SQLite: dispatch_runs, link_commands, model_profiles,     │
│             │         machine_capabilities, provider_health             │
│             ▼                                                           │
│  ┌───────────────────────────────────────────────────────────────────┐  │
│  │ Remote Team Stream & Dispatch Endpoints (internal/remote)         │  │
│  │  GET /v1/team/stream (400ms poll -> StreamLine{command})          │  │
│  │  POST /v1/link/command-result, POST /v1/link/capabilities         │  │
│  └──────────────────────────┬────────────────────────────────────────┘  │
└─────────────────────────────┼───────────────────────────────────────────┘
                              │ HTTPS NDJSON stream + POST callbacks (per-user Bearer token)
┌─────────────────────────────▼───────────────────────────────────────────┐
│ Developer / Runner Machine: ptm-link daemon (internal/link)             │
│                                                                         │
│  ┌──────────────┐  ┌───────────────────┐  ┌──────────────────────────┐  │
│  │ Hook Server  │  │ Command Dispatcher│  │ Capability Probe         │  │
│  │ (link.sock)  │  │ (idempotent by ID)│  │ (PATH, CLIs, repos, OS)  │  │
│  └──────┬───────┘  └───────┬───────────┘  └──────────────────────────┘  │
│         │                  │                                            │
│         │     ┌────────────┼────────────┬─────────────────┐             │
│         ▼     ▼            ▼            ▼                 ▼             │
│  ┌──────────────┐  ┌──────────────┐  ┌──────────────┐  ┌─────────────┐  │
│  │ T3Runner     │  │ ScriptRunner │  │ VerifyRunner │  │ Git Engine  │  │
│  │ (internal/   │  │ (zero-token  │  │ (PTM-250:    │  │ (PTM-271 /  │  │
│  │  link/t3)    │  │  process)    │  │  cmds+scope) │  │  PTM-273)   │  │
│  └──────┬───────┘  └──────────────┘  └──────────────┘  └─────────────┘  │
│         │ t3 thread start/show/send                                     │
│         ▼                                                               │
│  ┌───────────────────────────────────────────────────────────────────┐  │
│  │ T3 Code Server -> Claude Code / Antigravity / Codex threads       │  │
│  │ (hooks call `ptm-link hook` -> correlated via T3CODE_THREAD_ID)   │  │
│  └───────────────────────────────────────────────────────────────────┘  │
└─────────────────────────────────────────────────────────────────────────┘
```

### Integration Boundaries with Sibling Epics

`PTM-257` orchestrates existing and planned epics rather than reimplementing them:

- **`PTM-243` (Token overhead & compact dossiers):** Compact dossier mode (`PTM-246`) and token budget tests (`PTM-244`) keep launched prompt contexts and MCP schemas tiny.
- **`PTM-248` (`PTM-249`, `PTM-250`, `PTM-251`, `PTM-252`):** Tasks supply `verify_cmds` and `file_scope_policy` (`PTM-249`); `ptm-link` executes verification and diff-scope checks deterministically (`PTM-250`); every dispatch attempt records `PTM-251` telemetry (provider, model, duration, tokens, verify attempts, escalations), which `PTM-320` uses to recalibrate starting bands; the router itself does not read telemetry (`PTM-328`).
- **`PTM-253` (`PTM-254`, `PTM-255`, `PTM-256`):** Readiness linting (`PTM-254`) gates whether a leaf can route to bands 1–2; `PTM-255` builds the self-contained worker packet and narrow MCP profile for dispatched leaves; `PTM-256` (`ptm_update {action: "escalate"}`) provides the clean worker-initiated escalation signal consumed by the orchestrator.
- **`PTM-270` (`PTM-271`, `PTM-272`, `PTM-273`):** `PTM-272` and this design share one unified Pi-to-`ptm-link` `link_commands` queue and stream command protocol; `PTM-271` provides branch/worktree/checkpoint commits anchored on the recorded *parent branch*; `PTM-273` executes the full merge, conflict-packet assembly, verify gate, fast-forward, non-force push, and worktree cleanup pipeline.
- **`PTM-275` (`PTM-276`, `PTM-277`):** `ptm-link`'s harness scanner detects installed CLIs, T3 availability, and MCP configuration health so the Pi knows which machines and providers can accept dispatch before launching.

---

## Detailed Design

### 5.1 Unified Pi-to-`ptm-link` Command Channel (Shared with `PTM-272`)

Today `GET /v1/team/stream` sends `StreamLine` objects of `type`: `"agents"`, `"message"`, `"ping"`, and `"update"`. Rather than inventing a second stream or separate protocol for git (`PTM-272`), verification (`PTM-250`), and active dispatch (`PTM-257`), we add **one** command envelope to `model.StreamLine`:

```go
type StreamLine struct {
    Type    string       `json:"type"` // agents, message, ping, update, command
    Update  *LinkBuild   `json:"update,omitempty"`
    Agents  []Agent      `json:"agents,omitempty"`
    Agent   string       `json:"agent,omitempty"`
    Message *TeamMessage `json:"message,omitempty"`
    Command *LinkCommand `json:"command,omitempty"`
}

type LinkCommand struct {
    ID         string          `json:"id"`
    Kind       string          `json:"kind"` // git.*, verify.run, script.run, runner.launch, runner.inspect, runner.deliver, runner.cancel, runner.probe
    ProjectKey string          `json:"project_key,omitempty"`
    TaskKey    string          `json:"task_key,omitempty"`
    RunID      int64           `json:"run_id,omitempty"`
    TimeoutSec int             `json:"timeout_sec,omitempty"`
    Payload    json.RawMessage `json:"payload"`
}
```

**Flow & Delivery Guarantees:**

1. Any Pi process (`ptm-web` or `ptm-mcp`) inserts a row into `link_commands` with `status = 'queued'`, scoped by `(owner_id, machine)`.
2. `serveTeamStream`'s 400 ms `collect` tick queries queued commands for that authenticated `user` and `machine`, atomically transitions them to `dispatched` (`dispatched_at = now`), and emits `{"type":"command","command":{...}}` down the NDJSON stream. A command that timed out, or whose caller went away, is followed by `{"type":"command_stop","command":{"id":...}}`; git commands whose caller only went away finish, and their result becomes a comment on the task (PTM-918).
3. On stream reconnect, any command stuck in `dispatched` older than `30s` (or not yet acknowledged locally by `ptm-link`) is re-sent or reconciled; `ptm-link` deduplicates executed `command.ID`s in memory (bounded LRU) and re-posts cached results if needed, making dispatch **at-least-once delivery with idempotent execution**.
4. `ptm-link` executes each command asynchronously in a bounded worker goroutine (so a 10-minute `go test` or `t3 thread start` never stalls the stream reader or 45 s keep-alive) and posts compact output to `POST /v1/link/command-result`:
   ```json
   {
     "command_id": "cmd_01J...",
     "ok": true,
     "result": { "...": "..." },
     "error": "",
     "duration_ms": 1420
   }
   ```
5. Results write to `link_commands` (`status = 'succeeded' | 'failed' | 'timed_out' | 'cancelled'`), wake any waiting orchestrator coroutine / `ptm_team` call, and emit an SSE `ChangeEvent` for UI subscribers.
6. **Machine opt-out:** Mirroring `~/.config/ptm/link-no-update` / `$PTM_LINK_NO_UPDATE`, `~/.config/ptm/link-no-dispatch` or `$PTM_LINK_NO_DISPATCH=1` causes `ptm-link` to advertise `dispatch_enabled: false` in its capabilities snapshot and reject remote `script.*` / `runner.*` commands while keeping team messaging and hooks active.

### 5.2 Swappable `Runner` Adapter Interface (`internal/link/runner`)

`internal/link/connector.go` defines `Connector` (`State`, `Deliver`, `Open`) for waking *existing* agent sessions. Active dispatch adds `internal/link/runner` alongside it (and adapters that launch threads can satisfy both):

```go
package runner

type Capabilities struct {
    Adapter         string             `json:"adapter"` // "t3", "script", "claude_cli", "agy_cli", "codex_cli", "local_llm", "ptm_native"
    Available       bool               `json:"available"`
    Version         string             `json:"version,omitempty"`
    SupportsLaunch  bool               `json:"supports_launch"`
    SupportsCancel  bool               `json:"supports_cancel"`  // true only for hard process/API abort
    CancelMode      string             `json:"cancel_mode"`      // "hard_kill", "soft_hook_stop"
    SupportsWorktree bool              `json:"supports_worktree"`
    LiveUI          bool               `json:"live_ui"`
    Providers       []ProviderOffering `json:"providers,omitempty"`
}

type ProviderOffering struct {
    Provider string   `json:"provider"` // e.g. "claude", "antigravity", "codex", "ollama"
    Models   []string `json:"models,omitempty"`
}

type LaunchSpec struct {
    RunID        int64             `json:"run_id"`
    ProjectKey   string            `json:"project_key"`
    TaskKey      string            `json:"task_key"`
    Title        string            `json:"title"`
    RepoPath     string            `json:"repo_path"`     // main repo checkout on this machine
    WorktreePath string            `json:"worktree_path"` // populated if git worktree already exists
    ParentBranch string            `json:"parent_branch"`
    TaskBranch   string            `json:"task_branch"`
    Provider     string            `json:"provider"`
    Model        string            `json:"model"`
    Options      map[string]string `json:"options,omitempty"` // e.g. effort=medium, reasoningEffort=low
    Prompt       string            `json:"prompt"`            // compact worker packet (PTM-255)
    Command      []string          `json:"command,omitempty"` // populated for ScriptRunner
    Env          map[string]string `json:"env,omitempty"`     // e.g. PTM_WORKER_MODE, PTM_DISPATCH_RUN_ID
    TimeoutSec   int               `json:"timeout_sec,omitempty"`
}

type Handle struct {
    Adapter      string `json:"adapter"`
    ExternalID   string `json:"external_id"` // T3 threadId, OS PID, or process UUID
    ThreadURL    string `json:"thread_url,omitempty"`
    WorktreePath string `json:"worktree_path,omitempty"`
    Branch       string `json:"branch,omitempty"`
    SessionKey   string `json:"session_key,omitempty"` // e.g. "t3:<threadId>"
    CancelMode   string `json:"cancel_mode"`
}

type RunStatus struct {
    State       string `json:"state"` // launching, running, idle, failed, rate_limited, cancelled, missing
    ActiveRunID string `json:"active_run_id,omitempty"`
    Archived    bool   `json:"archived,omitempty"`
    ExitCode    *int   `json:"exit_code,omitempty"`
    Error       string `json:"error,omitempty"` // sanitized
    Excerpt     string `json:"excerpt,omitempty"` // tail output on failure (script runners)
}

type Runner interface {
    Capabilities(ctx context.Context) Capabilities
    Launch(ctx context.Context, spec LaunchSpec) (Handle, error)
    Inspect(ctx context.Context, h Handle) (RunStatus, error)
    Deliver(ctx context.Context, h Handle, text string) error
    Cancel(ctx context.Context, h Handle) error
}
```

#### Concrete Phase 1 Adapters

1. **`ScriptRunner` (`adapter: "script"`):**
   - Runs zero-token deterministic commands (`verify_cmds`, `git` recipes, `make test`, `make vet`) directly inside `spec.WorktreePath` (or `spec.RepoPath` for read-only jobs) without invoking any LLM or shell interpolation unless explicitly configured.
   - Assigns a dedicated process group (`SysProcAttr{Setpgid: true}` on Unix) so timeouts or `Cancel` cleanly terminate child trees (`SIGKILL` after `3s` `SIGTERM` grace).
   - Captures stdout/stderr into a bounded tail buffer (e.g., 32 KiB raw, truncated to <= 4 KiB sanitized failing excerpt on non-zero exit; 1-line summary on success).

2. **`T3Runner` (`adapter: "t3"` — Phase 1 Primary Agent Launcher):**
   - Wraps the documented `t3` CLI (verified against `t3@0.1.15`):
     - **Probe:** Verifies `t3` binary exists and `t3 status` reports the local service active.
     - **Launch:** Invokes:
       ```text
       t3 thread start <spec.RepoPath> - \
         --title "<TaskKey>: <Title>" \
         --provider <spec.Provider> \
         --model <spec.Model> \
         [--option k=v ...] \
         [--worktree <spec.ParentBranch> --branch <spec.TaskBranch>] \
         --json
       ```
       passing `spec.Prompt` via **stdin (`-`)** so large packets never hit `ARG_MAX` or leak into `ps` command lines.
     - **Hydrate Handle:** Immediately calls `t3 thread show --messages 1 --json <threadId>` to read `thread.link`, `thread.worktreePath`, `thread.branch`, `thread.status`, and `thread.activeRunId`, then binds `SessionKey = "t3:" + threadId` and returns `Handle` so `ptm-link` and Pi correlate future hooks instantly.
     - **Inspect:** Runs `t3 thread show --messages 1 --json <threadId>`, mapping `activeRunId != null` -> `running`, `archived` -> `missing`, `"interrupt"`/`"cancel"` status -> `cancelled`, `error != null` -> `failed`, otherwise `idle`.
     - **Deliver:** Pipes follow-up instructions (verification failures, conflict packets, escalation notices) via `t3 thread send <threadId> -`.
     - **Honest `Cancel` behavior & limitation:** In `t3@0.1.15`, `t3 thread` exposes `list`, `start`, `send`, and `show`, with **no CLI `cancel` or `interrupt` subcommand**. `T3Runner` therefore reports `SupportsCancel: true, CancelMode: "soft_hook_stop"`. When cancelled:
       1. Pi marks the run `cancelling` / `cancelled`, invalidates its merge eligibility, and releases/guards the task claim.
       2. `ptm-link`'s `PreToolUse` hook immediately denies any new file edits in that `SessionKey` (`"Dispatch run cancelled by user — stop work immediately."`), and `PostToolUse` / `PreInvocation` injects a stop directive.
       3. If `t3` gains `t3 thread cancel|interrupt` (from upstream, or from a T3 Code change we make ourselves when soft-stop proves insufficient, per PTM-300), `T3Runner.Cancel` calls it and reports `CancelMode: "hard_kill"`; until then, the UI displays `cancel_mode: "soft_hook_stop"` with a direct click-through `thread_url` so the user can hard-abort a long-running shell step in T3 if needed.
   - **Pre-claim & Hook Correlation:** Before issuing `runner.launch`, the Pi pre-claims the task for a pre-allocated agent identity (e.g., `cedar`) and writes `dispatch_runs.agent_name`. Once `T3Runner.Launch` returns `threadId`, Pi binds `agents.session_key = "t3:" + threadId` and `agents.thread = threadId`. When the T3 thread runs its `SessionStart` hook, `ptm-link` resolves that exact pre-joined agent name (`cedar`) and delivers zero-bloat orientation (`"Assigned PTM-250 on branch ptm-250 (parent: main); follow your prompt packet."`).

#### Future Swappable Adapters (Phase 2+, Enabled by the Same Contract)

- **`ClaudeCLIRunner` / `AgyCLIRunner` / `CodexCLIRunner`:** Headless CLI execution (`claude -p --model ... --output-format stream-json --max-budget-usd ...`, `agy -p --model ... --effort ... --output-format stream-json`) with `CancelMode: "hard_kill"` and structured JSON usage/token extraction directly into `PTM-251`.
- **`LocalModelRunner` (`PTM-266`):** OpenAI-compatible HTTP client targeting Ollama / `llama.cpp` / MLX over Tailscale with deterministic tool-loop sandbox.
- **`PTMNativeRunner` (`PTM-259` / `PTM-267`):** Launches and streams runs directly inside `ptm`'s own rich Web UI and native platform apps once they replace T3 Code. Switching a project from `t3` to `ptm_native` requires changing only `dispatch_settings.preferred_adapter`.

### 5.3 Data Model & Storage (SQLite Migration on Pi)

All dispatch state lives in `ptm.db` (new SQLite migration following `013_agent_rate_limit.sql`), strictly scoped by `owner_id`:

| Table | Key Columns | Purpose |
|---|---|---|
| `dispatch_runs` | `id`, `owner_id`, `project_id`, `task_id`, `parent_run_id`, `failover_from_run_id`, `attempt_num`, `execution_mode` (`script`\|`single_agent`; `multi_agent` is reserved and refused, PTM-467), `machine`, `adapter`, `provider`, `model`, `band` (`0` script, `1`..`9`), `effort`, `options_json`, `parent_branch`, `task_branch`, `worktree_path`, `thread_id`, `thread_url`, `agent_name`, `role` (`worker`\|`consult`), `move`, `purpose` (`''`\|`review`, a consult's purpose, `PTM-428`), `state`, `phase` (what the run waits for within its state, `PTM-865`: `''`\|`link_updating`\|`reviewing`\|`awaiting_review`\|`merge_queued`), `meta_json` (`model.RunMeta`: what the orchestrator remembers about the run), `risk_level` (`R0`..`R3`), `approval_task_id`, `review_task_id`, `give_up_task_id` (FKs to `tasks.id`: the launch, review and "how should it continue?" decisions), `verify_attempts`, `status_note`, `summary`, `error_code`, `created_at`, `started_at`, `finished_at` | Durable lifecycle of every dispatched attempt, parent/failover chain, git branch provenance, and UI inspection link. |
| `link_commands` | `id` (TEXT PK), `owner_id`, `machine`, `run_id`, `kind`, `payload_json`, `timeout_sec`, `status` (`queued`\|`dispatched`\|`succeeded`\|`failed`\|`timed_out`\|`cancelled`), `result_json`, `error`, `created_at`, `dispatched_at`, `finished_at` | Persistent cross-process queue (`ptm-web` <-> `ptm-mcp` <-> `ptm-link`) shared by `PTM-272` git ops, `PTM-250` verification, and dispatch runners. |
| `machine_capabilities` | `(owner_id, machine)` PK, `os`, `arch`, `adapters_json`, `providers_json`, `repos_json` (`root_path` -> local checkout paths + default branch), `max_concurrency`, `dispatch_enabled`, `updated_at` | Live inventory reported on connect and periodic probe by `ptm-link`, informing router placement without hard-coding machine setups. |
| `model_profiles` | `id`, `owner_id`, `project_id` (nullable global default), `band` (`1`..`9`), `expense_tier` (`0`..`5`, nullable), `provider`, `model_slug`, `effort`, `options_json`, `locality` (`cloud`\|`local`), `priority`, `cost_weight`, `capabilities_json`, `machine_filter`, `enabled`, `trains_on_data`, `non_commercial_only`, `zero_data_retention`, `updated_at` | Declarative user/default capability registry placing provider/model/effort candidates on the capability ladder (ready for local models in `PTM-266`). |
| `provider_health` | `(owner_id, provider, scope)` PK (`scope`: `global` or machine), `state` (`healthy`\|`rate_limited`\|`degraded`), `status_note`, `cooldown_until`, `consecutive_failures`, `updated_at` | Cross-run provider cooldown tracker fed by `internal/link/failure.go` rate-limit hooks and runner errors so new dispatches automatically route around throttled providers. |
| `dispatch_settings` | `project_id` PK, `mode` (`manual`\|`supervised`\|`auto`), `preferred_adapter`, `dispatch_paused`, `max_parallel_runs`, `soft_parallel_runs`, `max_verify_retries`, `max_escalations`, `max_failovers`, `autonomy_policy_json`, `daily_budget_usd`, `approve_from_expense` (default `5`), `consult_band` (default `6`), `review_band_offset` (default `2`, `0`..`8`, `PTM-428`), `allow_training_free_tiers` (default on), `start_band_target` (default `0.5`, `PTM-320`), `explore_rate` (default `0.1`, max `0.5`) and `explore_daily_cap` (default `3`) (`PTM-407`) | Per-project autonomy boundaries, concurrency guardrails, and adapter selection. |

### 5.4 Model Capability Registry, Execution Mode Selection & Router

Model slugs change quickly across Anthropic, Google, and OpenAI (and between T3 provider IDs and standalone CLIs). Therefore **Go code routes over an abstract capability ladder**, while `model_profiles` holds the concrete provider/slug/effort placements (seeded with defaults and editable via API/Web UI without recompiling `ptm`).

**Capability ladder (`PTM-315`, approved in `PTM-319`, superseding the `fast`/`standard`/`strong` tiers).** A profile is one provider/model/effort candidate placed in a band from `1` (cheapest useful agent) to `9` (strongest); band `0` is `ScriptRunner` with no model. Candidates in one band are **equal choices** across providers: the router orders them by `priority` (all seeds share one), then by **quota headroom** of their quota pool (more first), then `cost_weight`. Every model is seeded at every effort level it offers. Seeded ladder (Claude via Claude Code | Gemini via Antigravity):

| Band | Claude | Gemini | Approval |
|---|---|---|---|
| 1 | haiku low, medium | – | |
| 2 | haiku high, xhigh | hydrogen low | |
| 3 | sonnet low | hydrogen medium | |
| 4 | sonnet medium | hydrogen high | |
| 5 | sonnet high, opus low | hydrogen xhigh, neon low | |
| 6 | sonnet xhigh, opus medium | neon medium | |
| 7 | opus high | neon high | user approves first |
| 8 | opus xhigh | neon xhigh, carbon low, medium | user approves first |
| 9 | – | carbon high | user approves first |

- Sonnet and Opus are also seeded through Antigravity in the same bands (at low/medium/high), drawing on Antigravity's separate partner-model quota.
- Claude Fable is excluded (not in the user's plan), as are Claude `max`/`ultracode`. Codex is not seeded (not installed); Antigravity Orchestrator is not a default candidate because it re-plans what `ptm` already planned (research: notes 27–28).
- **Quota pools** (`model.QuotaPool`) key `provider_health` cooldowns: `claude`, `antigravity:gemini`, `antigravity:partner`, `codex`. A Gemini rate limit does not stop Claude-through-Antigravity.
- **Approval line:** bands rank **quality** only and no longer decide approval; the expense ladder below does.
- `cost_weight` is the list output price per million tokens scaled by effort (low 0.5, medium 1, high 1.5, xhigh 2.5): a relative quota-burn estimate, not a bill.
- **Recalibration (`PTM-320`, as built):** band placements and starting bands follow the outcomes of dispatched attempts (`task_attempts` with a `band`, `PTM-329`). Bands no longer gate approval, so every change applies automatically and is logged in `band_changes` with its evidence (`GET /api/v1/band-changes?kind=&status=`).
  - Outcomes (`dispatch.AttemptOutcome`): *first pass* = done, not escalated, verification not failed, at most one verify run (ptm-link's merge-time re-verify reports as a recheck, which does not add a second run when it passes, `PTM-439`); *failed* = escalated, or done after a failed verification or an escalation. Released, blocked, taken-over and cancelled attempts are left out (a rate-limit failover releases; a worker asking the user blocks).
  - **Placement** (`dispatch.ProposeBandMoves`): once a profile has 10 attempts at its current band since its last move, a failure rate ≥ 0.4 moves it **down** one band (easier work) and a first-pass rate ≥ 0.9 moves it **up** one band (harder work); the direction is the user's (`PTM-403`). Older evidence and other bands do not count, so it needs fresh evidence after a move and does not flap. Free profiles (tier 0) stay at band 3 or below; band 1 never goes lower. A user-made profile (`source = 'user'`) is not moved: its move is logged as `suggested`.
  - **Starting bands** (`dispatch.LearnStartBands`): for each difficulty, from each task's first dispatched attempt across the user's projects, the **lowest band** with at least 10 started tasks whose first-pass rate meets the project's `dispatch_settings.start_band_target` (default 0.5: a failed first run gets a consult and a same-band retry before anything climbs, so half passing first time can still be cheaper than starting higher). Not a +1 step: it can land below the default or several bands above it. With no qualifying band the default holds. Learned bands that differ from the default are stored per project in `start_bands` and reach the router as `DispatchSettings.StartBands`.
  - **Exploration** (`PTM-407`): starting bands only learn from bands tasks start at, so without help a learned band could rise but never fall. On a task's first dispatch (and its preview), never on a retry, move or failover, the router starts a deterministic share of tasks (`dispatch.ExploreSampled`: an FNV hash of the task key against `explore_rate`) one band below the difficulty's starting band. It skips a band raised for readiness or by an escalation floor, a band 1-2 the task is not worker-ready for, a day on which the project already started `explore_daily_cap` exploring runs (UTC), and a lower band whose candidates are all cooling or whose best candidate has under 25% quota headroom (`ExploreMinHeadroom`); each skip after sampling adds a plan reason. An exploring plan says so in its reasons and carries `explored_from`; the run stores it as `dispatch_runs.explore_from_band`, which the daily cap counts.
  - The MCP server re-runs it once 5 more dispatched attempts have finished (it looks every 5 minutes, `Config.RecalibrateEvery`; finishing a task only records the evidence, PTM-862); `POST /api/v1/band-changes/recalibrate` runs it now and returns each project's starting-band evidence. Lower bands only gain evidence when tasks start there, so starting bands below the default need exploration runs, which do not exist yet. Quota usage is not an input yet.

#### Expense ladder (user decision, 2026-12-10; `PTM-334`, `PTM-330`–`PTM-333`)

**Data terms (PTM-306).** A profile tagged `trains_on_data` (free tiers that may train on prompts: Google AI Studio free, Mistral Experiment, OpenRouter `:free` hosts, OpenAI data sharing) runs a project's tasks only if that project's `dispatch_settings.allow_training_free_tiers` is on (default on since PTM-351: the New Project dialog asks, checked by default, and migration 022 turned it on for every existing project; only the user can turn it off afterward). The router drops such profiles otherwise, and `CreateDispatchRun` refuses them even with approval. `non_commercial_only` and `zero_data_retention` are informational tags. Provider API keys never enter `ptm.db`: `SaveModelProfile` refuses options, capabilities or machine filters that look like a key, and ptm-link reads keys from the environment or `~/.config/ptm/providers.env` (mode `0600`, `$PTM_PROVIDERS_ENV` overrides) via `internal/link/providerkeys`, which also holds the provider presets (base URL, key variable, data terms).

**Free tier (PTM-308, as built).** `store.DefaultFreeProfiles` seeds free API models next to the paid ladder: expense tier 0 (never approval), `cost_weight` 0, effort "" and priority 5, so they rank before the paid profiles (priority 10) of their band; they sit in bands 1-3 only. Band 1: Groq `openai/gpt-oss-20b`, NVIDIA `nvidia/nemotron-3.5-lightning-30b-a3b`, Z.ai `glm-4.5-flash`, `openrouter/free`. Band 2: Gemini `gemini-3.5-flash-lite`, NVIDIA `z-ai/glm-5.3-flash`, Z.ai `glm-4.7-flash`, SambaNova `gemma-4-31B-it`. Band 3: Gemini `gemini-3.5-flash`, NVIDIA `mistralai/mistral-large-4-1t-a52b`, SambaNova `gpt-oss-120b`, and OpenAI `gpt-6-luna` seeded disabled (data-sharing tokens need the program, not just a key). Data terms are copied from `providerkeys.Presets`. Retired or paid endpoints (`DeniedFreeEndpoints`), trial-credit providers, Pollinations, OpenCode Zen (runtime discovery) and OVHcloud (anonymous use is 1 request per model per IP per year; a key is billed per token; left out by PTM-394) are not seeded. A profile is offered only where ptm-link's `openai_compat` adapter offers its provider (key present; with PTM-371 probing, the live slug too), whatever `preferred_adapter` says.
- Quota envelope: `capabilities_json.quota` = `{rpm, rpd, tpm, tpd, reset: UTC|America/Los_Angeles, cooldown_scope: per_model|per_org}` (0 = unknown). OpenRouter's rpd is 50; edit it to 1000 after the $10 credit.
- Pools: `model.QuotaPool` returns `provider:slug` for `PerModelQuotaProviders` (groq, ovh, zai), else the provider. A 429 cools only that pool: until the hint, else for a daily limit (`IsDailyLimitError`) until the envelope's next reset midnight, else 15 minutes.
- TPM pre-flight: the orchestrator passes `RouteInput.PacketTokens` (`EstimateTokens` of the worker packet); the router skips a profile whose tpm is below that plus `ReservedOutputTokens` (its `max_tokens` option, default 2048). A skip is recorded in `Plan.Reasons`, cools nothing and is not a failover.
- A 413 / `request_too_large` mid-run fails over without cooling the pool; the run gets `REQUEST_TOO_LARGE` and later failovers of that attempt exclude that model. It counts against `max_failovers`, like every switch.
- A provider-side API error from the OpenAI-compatible runner (`bad_request`, `server_error`, `overloaded`, `model_not_found`, `auth_error`, `network_error`, `bad_response`, `timeout`, `provider_error`, `billing_error`; i.e. a 4xx other than 429/413, a 5xx, or a transport failure) says nothing about the task's difficulty (`PTM-411`). It is not an escalation and spends no consult: the run gets `PROVIDER_ERROR`, its pool cools for `ProviderErrorCooldown` (10 minutes), it fails over in the same band (counting against `max_failovers`), and later failovers of that attempt exclude that model.
- `ALL_COOLING` considers only profiles some eligible machine can launch, so a provider with no key anywhere does not turn a cooled band into `NO_MACHINE`. A cooldown may hold globally or on one machine; the band pauses when every (profile, machine) pair is cooling, until the first pair is free (`PTM-842`).
- **Offline machines (`PTM-912`).** No plan uses a machine whose `ptm-link` is not connected. When only that keeps a task from running, the plan defers with `MACHINE_OFFLINE` and names the machines and since when they are away; nothing starts, so nothing fails or asks the user. `ptm serve` has no connections of its own and goes by `machine_capabilities.disconnected_at`, which a starting server also sets for machines the last one lost in a crash.

Each profile also has an expense tier, independent of its band. **Only tier E5 needs the user's approval** (`dispatch_settings.approve_from_expense`, default `5`, `6` = never); the store forces such a run to `R3`. `model_profiles.expense_tier` holds it (`0` free to `5`, empty = unknown). A run with no matching profile (same provider, model and effort; the project's own wins) or a profile with no tier asks; script runs use no model and never ask. Seeds (L/M/H/XH = effort):

| Tier | Models |
|---|---|
| free | free-provider presets (below E1) |
| E1 | haiku, all levels |
| E2 | hydrogen L, M; sonnet L; neon L |
| E3 | hydrogen H; sonnet M, H; opus L; neon M; carbon L |
| E4 | hydrogen XH; sonnet XH; opus M; neon H; carbon M |
| E5 | opus H, XH; neon XH; carbon H |

- Seeds come from list output price scaled by effort (`cost_weight`). Boundaries on that scale (`dispatch.ExpenseBounds`: 2, 9, 17.5, 27.5) reproduce every seeded tier. Observed cost per attempt (`PTM-330` tokens, `PTM-331` money), compared within task difficulty, replaces that estimate once there is enough data (`PTM-332`, `dispatch.ProposeTierMoves`):
  - Within each difficulty, the median ratio of a model's mean cost per attempt to its `cost_weight` converts dollars back to the `cost_weight` scale. A difficulty counts only once at least 2 models with a list weight have priced attempts in it. A model's observed weight is its cost on that scale, averaged over difficulties and weighted by attempts. A model that costs what list price predicts keeps its tier, and a model given harder work is not penalised for it.
  - A profile moves only once its slot (provider, model, effort; context-window, date and effort suffixes on reported model names are folded in) has at least 8 priced, finished attempts. Its observed weight must also lie outside its current tier by the hysteresis factor 1.25, so a model near a boundary does not flap. An unknown tier takes a tier as soon as it has enough samples.
  - The MCP server re-runs the recalibration once 5 more attempts have finished since the last run (it looks every 5 minutes, `Config.RecalibrateEvery`). `POST /api/v1/expense-tier-changes/recalibrate` runs it now.
- Tier changes apply automatically with an audit trail (`expense_tier_changes`, with the evidence: samples by difficulty, mean cost, observed and list weight; `GET /api/v1/expense-tier-changes`), **except one that would stop a model needing approval, which waits for the user's OK**. Such a change is one taking a tier from at or above an approval line to below it: any active project's line for a global profile, the project's own line for its profile. It waits as `pending`, and `POST /api/v1/expense-tier-changes/{id}/decision {approve}` (user only) applies or rejects it. Pending changes the evidence no longer supports are `superseded`. A rejected move is proposed again only once there are twice as many samples.

*(When launching via `T3Runner`, the adapter maps the logical provider to T3's provider instance id (`claude` → `claudeAgent`) and effort to that provider's option: `effort` (Claude), `thought_level` (Antigravity), `reasoningEffort` (Codex).)*

#### `Router.Select(task)` Decision Pipeline

1. **Deterministic script check (band `0`):** If the task or recipe specifies an executable `script` mode (no code authoring required — e.g., build/test/lint/chore script), route directly to `ScriptRunner` (`execution_mode = "script"`). Zero LLM tokens spent.
2. **Starting band from difficulty & escalation state:** `trivial` -> 1, `easy` -> 2, `medium` or unset -> 4, `hard` -> 5, `expert` -> 6. A prior escalation sets the floor to the band the consult recommended. The router does not read telemetry: a project's learned starting band for a difficulty (`PTM-320`, `DispatchSettings.StartBands`) replaces this default when there is one (`PTM-328`).
3. **Readiness gate (`PTM-254`):** If a candidate leaf for bands 1–2 lacks concrete `file_refs` or machine-checkable verification (`verify_cmds`, or `acceptance_criteria` of at least 20 characters; `model.WorkerReady`), raise it to band 4 (or hold for planning/enrichment if `supervised` readiness enforcement is enabled) so small models are never sent in blind.
4. **Candidate filtering:** Select enabled `model_profiles` in the band (`dispatch.BandCandidates`; a `project_id` override hides the global profile for the same provider/model/effort) paired with online `machine_capabilities` where:
   - `dispatch_enabled == true`,
   - the machine holds a local checkout matching `project.RootPath`,
   - running jobs on that machine `< max_concurrency`,
   - `provider_health` for the candidate's quota pool is `healthy` (or `cooldown_until <= now`), and
   - the requested `adapter` (`preferred_adapter`, default `t3`) reports that provider/model available.
5. **Deterministic ranking:** Score valid `(machine, profile)` candidates by:
   1. Explicit `model_profiles.priority` (seeds share one, so providers are equals),
   2. Quota headroom of the candidate's pool (more remaining first),
   3. Cost weight (lower `cost_weight` breaks ties),
   4. Machine load balance (fewest active runs).
6. **File-overlap deferral (parallel safety):** Before launching multiple leaves concurrently, run `store.Overlaps` against all active agents and `running` `dispatch_runs`. If a candidate leaf's `file_refs` overlap an active run's `file_refs` or edited files, defer it in `queued` (rather than racing to a guaranteed merge conflict) until the active run merges.

### 5.5 End-to-End Dispatched Run State Machine & Worktree Lifecycle

```
                (R3 gate)
  queued ──────────────────────► awaiting_approval ──(user rejects)──► cancelled
    │                                   │
    │ (R0..R2 allowed)                  │ (user approves via ptm_ask/resolve)
    ▼                                   ▼
 launching ──(launch err)──────► failing_over / failed
    │
    │ (handle bound)
    ▼
 running ◄────(Deliver retry / conflict packet)───┐
    │                                             │
    ├──(rate_limited hook / err)──► failing_over ─┼──(all cooled)──► paused_rate_limit
    │                                             │                        │
    ├──(worker calls escalate)────────────────────┼──► escalating ─────────┘
    │                                             │    (consult, retry, jump/lateral)
    ▼ (worker turn finishes / submits)            │
 verifying (PTM-250: zero-token cmds + diff scope)│
    ├──(fail, retries left)───────────────────────┘
    ├──(fail, retries exhausted)──► escalating ──(moves spent)─► failed (ptm_ask user)
    │
    ├──(pass, task has no verify_cmds)──► reviewing (verifying, phase reviewing: reviewer consult, worker band + review_band_offset)
    │                                        ├──(request_changes)──► running (counts as a verify failure)
    │                                        ├──(no verdict / reviewer fails: next reviewer a band up, ≤3 per round)
    │                                        ├──(defer / user cancel / none available / round used up)
    │                                        │      ▼
    │                                        │   awaiting review (verifying, phase awaiting_review, for:user decision)
    │                                        │      ├──(user cancels the review)──► failed (ptm_ask user)
    │                                        │      ▼ (user resolves the review)
    │                                        ▼ (approve) ◄─┘
    ▼ (verify pass, verify_cmds ran) ◄───────┘
 merging (PTM-273: turn -> fetch -> merge parent_branch -> verify -> ff -> non-force push -> cleanup)
    ├──(real git conflict)────────► resolving_conflict ──► running (or escalate if band ≤ 2)
    ├──(verify on merged fails)───► running (retry / escalate)
    ▼ (merge + non-force push + cleanup pass)
 succeeded ──► record PTM-251 telemetry ──► ptm_done(task)
```

Also reachable from any active state:
- `cancelling -> cancelled` (user cancel / `R3` abort)
- `orphaned` (`ptm-link` disconnected beyond orphan threshold)

#### Transitions, Phases & Task Locks (`PTM-865`)

- **One way to change a run.** `internal/dispatch/fsm.go` holds the table of allowed moves between steps (a state and its phase). Every change goes through `transition`, which refuses a move the table lacks and compares-and-sets on both the state and the phase, so of two handlers that saw the same run only one moves it.
- **One way out of a step.** When a run leaves a step, `leave` cleans up after it: it withdraws the approval or review decision that nobody needs any more (which then stops blocking the task; one the user cancelled themselves keeps blocking it, `PTM-945`), stops the reviewers and consults that worked for the run, and aborts a merge that stopped on conflicts. A cleanup that fails is commented on the task.
- **Status notes and error codes are for people.** What the engine must remember is in `phase` and `meta_json`; an error code only says why a run failed.
- **One lock per task.** Everything that acts on a task's runs holds that task's lock (`Locks`), shared by all of a server's orchestrators. `Tick` and auto-dispatch skip a task that is busy and come back at the next tick; controls, hooks and reconnects wait for it. So a cancel sent while a launch is under way takes effect when the launch command returns.

#### Worktree Lifecycle Integration (`PTM-270`)

- **T3-bound worktrees (PTM-413):** `t3@0.1.15` cannot start a thread in an existing worktree: given a worktree path, it resolves it to its project and runs in the project root on the parent branch. So for T3 the orchestrator skips `git.branch`, and `T3Runner` launches with `--worktree <start point> --branch <task branch>`. T3 creates the worktree (under `~/.t3/worktrees/<repo>/`). `T3Runner` then reads the thread back and fails the launch, soft-stopping the thread, unless it reports a worktree other than the main checkout on the requested task branch. `ptm-link` adopts the worktree into `internal/link/git` (`git.branch` with `bind_existing`, recording the parent branch), so checkpoint commits, verify and merge work on it unchanged. The Pi never records the main checkout or the parent branch as a run's own.
- **T3 successor runs:** A branch can be checked out in only one worktree, and T3 cannot reuse one, so each later run of a task (failover, retry, redirect, resume, consult) gets its own branch `<task>-r<run id>`. Its worktree starts from the branch of the latest earlier non-consult run on that machine that had a worktree and did not merge. That run's WIP was checkpointed before the successor launched. The latest run's branch is what merges. Merge removes its T3-made worktree (`remove_unmanaged`), and the orchestrator then tears down the earlier runs' worktrees and branches. Teardown refuses dirty worktrees and unmerged branches.
- **Non-T3 runners (future CLI/local runners):** `ptm-link` invokes `internal/link/git` to create the task worktree from `parent_branch` *before* `Runner.Launch`.
- **Proportionality (`ScriptRunner` / read-only tasks):** Deterministic script runs and read-only investigations skip worktree creation unless they declare write scope.

#### Harness-Driven Completion

1. Dispatched worker agents receive the compact `PTM-255` packet containing **only** the task spec, exact `file_refs`, relevant notes, prerequisite resolutions, `verify_cmds`, and one clear stop instruction (using the narrow worker profile when available).
2. When the worker finishes its turn (via `Stop` hook or explicit submit), the worker **does not** run manual git merge choreography or mark the task `done`. Instead, `ptm-link` deterministically:
   - creates a scoped checkpoint commit via `PTM-271` (rejecting secrets/untracked junk),
   - runs `PTM-250` `verify_cmds` and `file_scope_policy` diff checks in the worktree (`0` LLM tokens),
   - if verification fails and `verify_attempts < max_verify_retries` (default `2`), builds a compact `<= 4 KiB` failure excerpt and delivers it back via `Runner.Deliver` to fix in place,
   - if verification passes but the task has no `verify_cmds` (so only the file scope was checked), it does not merge: the run waits for the user's review of the diff (`PTM-420`, below),
   - if verification passes, triggers `PTM-273` (`merge_start` -> fetch `parent_branch` -> merge `parent_branch` into `task_branch` -> re-run verification on merged result -> fast-forward `parent_branch` -> non-force `git push` -> `merge_done` -> worktree/branch teardown).
3. If `PTM-273` hits a real merge conflict, it builds the compact conflict packet (conflicting hunks + `ptm` resolutions of commits landed since branch base) and delivers it to the running worker (or escalates if the worker was on band 1–2).
4. Only after `merge_done` succeeds does the Pi record `PTM-251` telemetry and transition the task to `done` (clearing the claim and triggering `possibly_stale` checks).

### 5.6 Escalation, Rate-Limit Failover & Crash Recovery

#### Rate-Limit Failover

1. **Detection:** `ptm-link` already captures Claude `StopFailure` and Antigravity `ERROR` / `MAX_TOKEN_BUDGET_EXCEEDED` `Stop` hooks via `internal/link/failure.go` (`classifyFailure`), producing `rate_limited`, `status_note`, and optional `resume_at`. Runners also inspect CLI exit stderr for quota/429 failures.
2. **Cooldown update:** `ptm-link` / orchestrator updates `provider_health` (`state = 'rate_limited'`, `cooldown_until = resume_at` or `now + 15m` conservative fallback if unknown).
3. **Preserve WIP before switching:** `ptm-link` runs `PTM-271` to create a safe checkpoint commit on `task_branch` (`wip(<KEY>): checkpoint before rate-limit failover`). Zero code changes are lost.
4. **Reroute or pause:**
   - The orchestrator releases/transfers the claim and re-runs `Router.Select` excluding the cooled provider.
   - If a healthy fallback provider is available (same band, same `task_branch`, same `worktree_path`) and `failovers < max_failovers` (default `5`, `PTM-325`; free-to-free switches count too), it creates a successor `dispatch_run` (`failover_from_run_id`) and launches a new worker thread on that **existing worktree/branch** (for T3, a new worktree and branch started from it; see "T3 successor runs") with a compact handoff summary (`git diff --stat <parent_branch>..HEAD` + remaining steps).
   - If *all* eligible providers are in cooldown, the run transitions to `paused_rate_limit` showing the earliest `resume_at` countdown in the Web UI; an automatic timer/ticker wakes and resumes once `now >= resume_at`.
   - If `failovers >= max_failovers`, pause and notify the user to prevent cross-provider thrashing.

#### Capability Escalation (`PTM-256`)

- **Triggers:**
  1. Worker explicitly calls `ptm_update {action: "escalate", reason, ...}` (`PTM-256`).
  2. `verify_attempts` exceeds `max_verify_retries` (default `2`).
  3. Out-of-scope file modifications trigger an unrecoverable `file_scope_policy: "strict"` rejection.
- **Behavior:**
  1. Checkpoint WIP commits and attach exact structured evidence (failing verify command, sanitized stderr excerpt, out-of-scope paths, worker escalation reason).
  2. **Triage without a model:** environment or flaky failures retry on the same band; an unclear spec goes to the user (`ptm_ask`) or task refinement; a too-large task is split; only a capability gap continues.
  3. **Consult:** one bounded, read-only run at `dispatch_settings.consult_band` (default `6`) receives the task, diff and failure evidence and returns a diagnosis, a fix plan and a recommended band.
  4. **Retry once on the original band** with that plan (same model by default; another company's model if the failure looks model-specific), on the **same branch/worktree** (for T3, a successor branch started from it) (unless the diff was strictly out-of-scope and policy requires a clean branch reset within the task worktree). Stop the earlier worker cleanly and increment escalation telemetry (`PTM-251`).
  5. **Move** if the retry fails: jump to the recommended band, or go lateral. Capped at `max_escalations` per attempt. Candidates at or above `approve_from_expense` need the user's approval first.
  6. If the run still fails or hits ambiguity, stop automated retries and call `ptm_ask` (`for: user`) with the exact failure summary so the user decides the next move.

- **Lateral moves (`PTM-318` amendment, 2026-12-10):** retry on a different model in the same band or ±1, especially a comparable one from another company (e.g. Opus ↔ Neon, Sonnet ↔ Hydrogen).
  - Use them when the failure looks model-specific (same wrong approach repeated, a loop, a refusal) rather than a capability gap. The consult returns this alongside the recommended band, and itself prefers a different company from the failed worker.
  - "Company" is the model's maker (from the model slug), not the logical provider or quota pool, since Antigravity also serves Claude models. With no other company available, use the best remaining candidate in the band.
  - Rate-limit failover is separate: quota-triggered, bounded by `max_failovers`, and not counted as an escalation.
  - Each retry or move is a run with `parent_run_id`, so `PTM-320` can compare lateral and vertical outcomes.

#### Crash & Offline Recovery (`ptm-link` or T3 Service Restart)

- **Grace period (`90s`):** Brief stream drops (including `ptm-link`'s `syscall.Exec` self-update restart!) do **not** fail active runs. T3 threads keep running (`KillMode=process`).
- **Reconnect reconciliation:** As soon as `ptm-link` reconnects `/v1/team/stream`, the Pi pushes any active `dispatch_runs` assigned to that machine. `ptm-link` calls `Runner.Inspect` for each handle:
  - If `running` or `idle`, re-sync state and resume normal verify/merge monitoring.
  - If `missing` / crashed, preserve any WIP commits in the local worktree and retry or escalate once.
- **Prolonged offline (`10m` default):** Transition the run to `orphaned` and alert the user. Fail over automatically to another online machine **only** if no unpushed local commits exist on the offline machine; otherwise wait for recovery so local WIP is never silently forked.

#### As built (`PTM-297`, 2026-12-10)

The orchestrator is `internal/dispatch` (`orchestrator.go`, `escalation.go`, `recovery.go`), and `store.Orchestration` is its store. It is event driven: `Dispatch`, `WorkerFinished`, `RateLimited`, `Reconnected` and `Tick`. The server wires those events in (`PTM-370`, below).

- **Run roles and moves (migration 024).**
  - `dispatch_runs.role` is `worker` or `consult`.
  - `move` is one of `''`, `triage_retry`, `consult`, `plan_retry`, `jump`, `lateral`, `failover`, `resume`.
  - Escalation moves (`jump`, `lateral`) count against `max_escalations`; `failover` counts against `max_failovers`. `resume` (the same model after a cooldown, or relaunching a lost thread) counts against neither. Budgets, excluded models and consult advice belong to one attempt: the runs since the user (or auto-dispatch) last dispatched or retried the task (`sinceDispatched`, `PTM-841`).
  - A failover or resume run continues the escalation step of the run it took over.
- **Worktree.** For every adapter except T3, the orchestrator runs `git.branch` before `runner.launch`, then passes `worktree_path`. Later runs reuse that worktree on the same machine. T3 makes its own worktree per run instead (see "T3-bound worktrees" above). Checkpoints commit exactly the paths `git.status` reports; the engine never runs a blind `git add -A`.
- **Consult.** A consult is read-only and does not claim the task. Its report ends with a JSON object: `{"diagnosis", "plan", "band", "lateral", "model_specific"}`. A consult that fails or escalates leads straight to the move, without advice.
- **Max failovers.** Reaching `max_failovers` fails the run behind a `for:user` ask instead of pausing it. Pausing (`paused_rate_limit`) is only for "every candidate is cooling" and for a machine that is offline when its run must move on, and `Tick` resumes it.
- **Orphans.** An orphaned run is never moved to another machine; `Reconnected` brings it back. After 24 h away (`AskAfter`, `PTM-948`) one `for:user` decision per absence asks whether to keep waiting (resolve it) or give the run up (cancel it); it is withdrawn when the machine reconnects or the run ends. The same holds for a run that is verifying, merging, queued or paused. A lost thread is relaunched in place once, then the user is asked.
- **Review before an unverified merge (`PTM-420`).** No run merges with nothing checked. When a worker's run passes verification on a task without `verify_cmds`, only its file scope was checked, so `WorkerFinished` does not merge. The run stays `verifying` in phase `awaiting_review`, with `review_task` set to a `for:user` decision ("Review run N's change to KEY before it merges?"). The decision blocks the task and carries the model, the branch and worktree, the `git diff <parent>...<branch>` to read, the worker's report and the acceptance criteria. `Tick` merges the run once the user resolves the decision, through the usual merge path (turn, re-verify, push, cleanup, `ptm_done`). If the user cancels it, the run fails with `review_rejected`; the branch is kept, the task goes back to `todo`, and the usual "how should it continue?" decision is raised with the user's reason. Cancelling the run withdraws the review. (Until `PTM-865` an error code marked the wait and `approval_task` held the decision.) Tasks whose `verify_cmds` pass merge as before. A reviewer model goes first since `PTM-428`, below.
- **A step the server's stop interrupted (`PTM-911`).** A verify, merge or delivery runs on the run's machine while the server waits. When the server stops, the command stays open in `link_commands` (`model.RunStepCommands`), and ptm-link still reports its result. `Tick` continues a `verifying` or `merging` run with no error code, which nobody can be handling since `Tick` holds the run's lock. It looks at the run's last step command: an open one is waited for (status note "waiting for M to finish git.merge"; past its timeout + 2 min with the machine online, the usual "how should it continue?" decision), a finished one's result is used, and a lost, failed or earlier one means the step is repeated. While the machine is offline the run waits. A repeated `git.merge` that finds its paused merge is resumed. One whose worktree is gone counts as `merged` if `head`, the commit of the last checkpoint, is in the parent branch (the remote one if there is a remote). A run that ends cancels its open step commands. A merge whose checks failed goes back to `verifying` before the worker is told, so it continues like any failed verification (`PTM-840`).
- **A launch the server's stop interrupted (`PTM-975`).** The launch commands (`model.RunLaunchCommands`) stay open in the same way. `Tick` launches a `queued` run once its machine is online, and settles a `launching` one from its last launch command (`settleLaunch`): it waits for an open command, so no second worker starts beside the first, takes the worker of a `runner.launch` that succeeded, treats a failed one as a failed launch, and repeats a launch that never got to `runner.launch`. A launch that succeeds after its command timed out or its run ended has its worker stopped (`stopStrayWorker`).
- **What survives a restart (`PTM-883`).** Migration `036` stores two facts the server kept in memory. `dispatch_runs.turn_finished_at` is set in the same update that moves a run on after `ptm_finish`, and cleared when that turn ends or the run does, so the turn's end is not taken for a second report. A `ptm_finish` the server lost before acting on it leaves it empty, and the turn's end then counts. `machine_capabilities.disconnected_at` is when the machine's last stream closed ("" while connected), so `OrphanAfter` counts from there and not from the restart.
- **Reviewer model before the user (`PTM-428`).** Before raising that decision, `WorkerFinished` starts a read-only reviewer: a consult run (`role` consult, `move` consult) with `purpose` `review` and the worker as its `parent_run_id`, on the worker's machine, in a worktree on the worker's branch. Its band is the worker's + `dispatch_settings.review_band_offset` (default `2`, capped at `9`); with no candidate there it tries each band up to `9`, preferring another model company in each. It never asks for launch approval: candidates that need it (`approve_from_expense`, or a supervised-mode confirmation) are skipped, since the user's review is the fallback and asking twice gains nothing. Meanwhile the worker stays `verifying` in phase `reviewing`. The reviewer's brief gives the worker's report and `git diff <parent>...<branch>` and asks for a final JSON object `{"verdict": "approve"|"request_changes"|"defer", "reasons", "changes"}` (`ParseVerdict`; a T3 reviewer's final message carries it since `PTM-423`). **approve:** the worker merges through the usual path and its resolution says "Reviewed and approved by reviewer run N (model, band)" with the reasons. **request_changes:** the changes are delivered to the worker as a verify failure (counting against `max_verify_retries`, so exhausting them escalates), and its next finish is reviewed again by a new reviewer. **No verdict** (an unparseable or unknown verdict, a reviewer that escalates, fails, is rate limited or is lost): since `PTM-521`, review decisions go to a higher-level model before the user. A new reviewer starts one band above the last, with the same candidate rules, and its brief carries what the earlier reviewers found. One finish of the worker gets at most `MaxReviewersPerRound` (3) reviewers; a reviewer's verdict (`approve`, `request_changes`, `defer`) ends the round, so a worker that resubmits after requested changes gets a new round. An openai_compat reviewer gives its verdict as `finish` arguments (`PTM-519`), and a final `Verdict: approve` line also counts. **defer** (the user's choice: a deferral goes straight to them), a reviewer the user cancelled, a reviewer that fails to launch, no reviewer up to band `9`, or a used-up round: the `PTM-420` user review, with every reviewer's notes under "Automated review". `Tick` is the safety net: a worker in phase `reviewing` with no active reviewer moves on as if its last reviewer gave no verdict. A review decision completed by an agent rather than the user (the user can hand one to agents) merges nothing: the run's status note says so until the user approves it as theirs or cancels it. Cancelling the worker stops and withdraws its reviewer; a late verdict is then ignored. Migration `031` adds `review_band_offset` and `dispatch_runs.purpose` (a column, since `role` and `move` carry CHECK constraints SQLite cannot widen without rebuilding the table).

#### Driven by the server (`PTM-370`, 2026-12-10)

`internal/remote/orchestrator.go` drives the orchestrator from the `ptm mcp --http` server. That process serves both `/mcp` and the ptm-link team stream, so worker calls, ptm-link hooks and `RunLinkCommand` all land in one place. `ptm serve` (the web UI) drives nothing; what it writes, such as a resolved approval, reaches the orchestrator through the database on the next tick.

- **Orchestrator.** One is built per user and per event: `store.Orchestration` over `store.ForUser`, `RunLinkCommand` as its `Link`, `mcp.WorkerPacket` of the task's dossier as its `Packet`. `Online` comes from the open ptm-link streams. A machine that has not connected since the server started counts as gone since the start.
- **Events.**
  - A dispatched worker's `ptm_finish` calls `WorkerFinished`, through `mcp.Options.WorkerFinished`.
  - A `rate_limited` team event for a dispatched agent (ptm-link's failure hooks) calls `RateLimited` with its note and `resume_at`.
  - An `idle` team event (the turn ended) for a running, launched run with no `ptm_finish` in that turn calls `WorkerFinished` with outcome `done`. Verification is independent, so the verify commands and file scope decide whether the work lands, not the worker's say-so. A worker that stopped early is caught only as far as those checks catch it; the run then goes back to it with the failure.
  - A machine's first ptm-link stream opening calls `Reconnected`.
  - `App.RunDispatch` ticks every `Config.DispatchTick` (15 s by default) and runs `Tick` for each user with an active run.
  - Scripts and OpenAI-compatible workers run inside ptm-link, so no agent hook reports when they stop. On each `Tick`, a `running` run on those adapters whose machine is online gets a `runner.inspect` (`PTM-405`). `succeeded` goes to `WorkerFinished` (a script completes the task; a model's work is checkpointed, verified and merged). `rate_limited` goes to `RateLimited`. `failed` or `timed_out` sends a script to the user (`script_failed`, with its exit status and output) and a model to escalation. `missing` relaunches once, as on reconnect. `Reconnected` applies the same rules, so a script that finished while its machine was away completes instead of being relaunched.
- **Concurrency.** Events run in the background, so the hook or tool call that reported them returns at once. Events for one run are handled one at a time. `Tick` and `Reconnected` run one at a time per user, and a tick that finds one already running is skipped.
- **Starting runs.** `App.Dispatch(ctx, user, dispatch.Request)` is the entry point for the dispatch API (`PTM-298`).

### 5.7 Configurable Risk-Gradient Autonomy (`PTM-264` + Amendment)

Autonomy is implemented as a discrete configurable policy engine (`internal/dispatch/policy.go`) classifying every dispatched action into `R0`–`R3`. Over time, per-project `autonomy_policy_json` allows moving individual action classes up or down the gradient without code changes, **except** for a hard-coded safety floor that prompt injections or agent messages can never override.

| Level | Policy Semantics | Default Action Classes (`PTM-264` + 2026-12-09 Amendment) | Hard Safety Floor? |
|---|---|---|---|
| **R0** | **Autonomous, silent** | Read-only repo/status inspections, `verify_cmds` & `test`/`vet` runs, task worktree/branch setup, scoped file edits, checkpoint commits, capability probes | Always autonomous |
| **R1** | **Autonomous with live visibility** | Single-leaf dispatch (band `0`–`6`), tested merge to recorded `parent_branch`, **non-force `git push`**, worktree cleanup, same-band rate-limit failover | Configurable up/down per project |
| **R2** | **Soft configurable gate** (UI preview / countdown or confirm in `supervised` mode) | Escalating a task (consult and retry below the approval line), parallel batch `> soft_parallel_runs` (default `3`), dispatching a leaf without `verify_cmds`, out-of-scope file warnings when `file_scope_policy` allows override | Configurable (`auto` proceeds with log; `supervised` confirms) |
| **R3** | **Hard `for: user` gate** (`ptm_ask` blocking the run; requires `ptm_resolve {by_user: true}`) | **Deploys** (`make deploy`, `make install`, `aws-deploy`, production rollout — required for now, revisable later), **destructive ops** (`git push --force`, `git reset --hard`, branch/DB/outside-worktree file deletions, `ptm_delete {force: true}`), **high-cost runs** (`> max_parallel_runs` default `5`, exceeding `daily_budget_usd` (today's UTC list-price spend across the user's projects plus the run's estimate from its band's token history, or 100K input + 10K output tokens per band; free models and scripts never count, and a paid model with no price asks, `PTM-468`), or any run at or above `approve_from_expense`, default tier `E5`) | Destructive ops locked >= `R3` in code; deploys & cost caps configurable later |

- **Enforcement:** `internal/link/git` and `ScriptRunner` explicitly reject destructive flags/subcommands unless linked to an explicit verified `R3` `approval_task_id` resolved with `by_user = true` in SQLite. Agent-to-agent messages can never resolve an `R3` task (`GUARDRAIL_USER_TASK`).

### 5.8 Dispatch Modes, Shared Operations API & Token Budget Protection

#### Project Dispatch Modes

- **`manual` (default):** Nothing runs automatically. The user clicks **Dispatch** in the Web UI (or runs `ptm dispatch run <KEY>` / future `PTM-259` intent command). Safe default matching existing projects.
- **`supervised`:** `ptm` proposes an execution plan (ready queue + chosen script or band/provider/model/effort route + risk level) and pauses at `R2`/`R3` confirmations before launching.
- **`auto`:** Automatically dispatches unblocked, overlap-free ready leaves up to `max_parallel_runs` for `R0`/`R1` work, pausing only when an `R2` (if configured) or `R3` (`for: user`) gate is reached.
- **Global kill-switch:** `dispatch_paused` stops new launches immediately and transitions queued items to paused without dropping running state.

#### Shared Operations API (Backend for Web UI, CLI, Future T3 Chat & Native Apps)

Consistent with `PTM-261`, `internal/api` exposes one clean REST + SSE contract consumed identically by the Web UI (`web/`), CLI (`ptm dispatch`), future T3 thin chat interface (`PTM-259`), and future native platform apps (`PTM-267`):

- `GET  /api/v1/projects/{key}/dispatch/plan` — Dry-run routing preview: ready tasks, chosen execution mode (`script`/`agent`), band, target provider/model/machine, risk level (`R0`–`R3`), and overlap warnings.
- `POST /api/v1/projects/{key}/dispatch/runs` — Enqueue and dispatch one task or an explicit batch (subject to risk policy).
- `GET  /api/v1/projects/{key}/dispatch/runs` — List active and recent `dispatch_runs` (with T3 thread links, branch, provider/model, verify attempts, and status notes).
- `GET/PATCH /api/v1/projects/{key}/dispatch/settings` — Read/update `dispatch_settings` (mode, adapter, caps, autonomy policy overrides; user-only via `actorGuard`).
- `POST /api/v1/dispatch/runs/{id}/{pause,resume,redirect,cancel,retry}` — Live human controls (user-only): cancel run, retry failed verify, redirect to a different band/provider, or pause/resume queue.
- `GET  /api/v1/dispatch/machines` — Online `machine_capabilities` reported by `ptm-link`.
- `GET/PUT/DELETE /api/v1/dispatch/models` — Manage `model_profiles` and inspect `provider_health` cooldowns.
- **Live SSE stream:** Reuse existing `GET /api/v1/events` SSE broadcaster (`internal/api/sse.go`) to push `dispatch_run_*`, `provider_health_*`, and `link_command_*` events in real time.

#### As built (`PTM-298`, 2026-12-11)

- **Requests, not RPC.** `ptm serve` cannot run link commands, so every write that starts or controls a run records a row in `dispatch_requests` (migration 025): `action` is `dispatch`, `cancel`, `retry` or `redirect`, with a payload of parent branch, script argv, band, provider/model/effort and reason. `remote.App.RunDispatch` polls for pending requests every `Config.DispatchRequestPoll` (2 s), claims them and calls the orchestrator. A request about a run waits behind that run's other events. The request ends `done` with `result_run_id` or `failed` with the error. A request left `working` for 15 minutes is claimed again. Only one open request per task is allowed.
- **Orchestrator controls** (`internal/dispatch/controls.go`):
  - `Target` pins a band, a model, or both. A pinned model with no band routes in its profile's band, and a pin that matches no usable candidate defers with `NO_MATCHING_CANDIDATE`.
  - `Preview` is the dry-run plan.
  - `Cancel` stops a launched worker (`runner.cancel`), commits its WIP and returns the task to `todo`. For a run awaiting approval it withdraws the approval decision instead (`Store.Withdraw`, which acts for the user).
  - `Retry` dispatches a failed or cancelled run's task again on the same parent branch.
  - `Redirect` stops and checkpoints an active run and starts a `resume` run in the target band or model, on the same machine and worktree.
- **API**: `internal/api/handlers_dispatch.go`, as listed above, plus `GET .../dispatch/requests`, `GET /api/v1/dispatch/runs[/{id}]` and `DELETE /api/v1/dispatch/models/{id}`. Writes return 202 with the request. Every write refuses `X-PTM-Actor: agent`. Writes publish SSE change events, and the MCP server's results reach pages through the `data_version` poller. Run-level `pause`/`resume` answers 400 and is left to `PTM-376`; `dispatch_paused` pauses a project.
- **CLI**: `ptm dispatch plan|run|runs|requests|cancel|retry|redirect|settings|machines|models`. Writes need `--actor user`.
- **Web UI**: the **Dispatch** tab (`web/js/dispatch.js`).

#### Protecting Agent Token Budgets (`PTM-244`)

- **No dispatch additions to MCP `tools/list` in Phase 1:** Dispatch controls live in the shared REST/SSE API, Web UI, and `ptm dispatch` CLI. The MCP interface may still change when needed (PTM-300), but any added or reshaped tool must justify its token cost; prefer extending an existing tool's actions over adding a tool.
- **Worker-side efficiency:** Dispatched T3 workers receive the `PTM-255` narrow task packet and (when configured) narrow worker profile instead of full team/git documentation, since `ptm-link` owns git and verify steps.

### 5.9 Security & Multi-User Isolation

- **Strict `owner_id` scoping:** Every table (`dispatch_runs`, `link_commands`, `machine_capabilities`, `model_profiles`, `provider_health`) filters strictly by the authenticated token's `owner_id`. One user's Pi server can never enqueue commands to another user's `ptm-link`.
- **User-only control gates:** Mutating `dispatch_settings`, `model_profiles`, `R3` approvals, and run `cancel`/`redirect` require `model.OwnerUser` (`actorGuard`), preventing agent prompts from escalating their own autonomy or budgets.
- **Secret redaction:** Every `status_note`, `error`, and verify failure excerpt passes through `store.cleanStatusNote` (redacting `ptm_...`, `sk-...`, `AIza...`, `Bearer ...`) before persistence or UI/SSE broadcast.
- **Local opt-out:** `~/.config/ptm/link-no-dispatch` ensures a machine explicitly opted out of remote execution can never receive remote `script.*` or `runner.*` commands, except `runner.inspect` and `runner.cancel` for a run started before the opt-out (PTM-968), even if its token is active for messaging.

---

## Principles & Feature Review Checklist (`docs/PRINCIPLES.md`)

1. **Token impact:** No dispatch tools added to MCP `tools/list` in Phase 1 (`PTM-244`; the MCP surface may change later only where it earns its cost, PTM-300); builds, tests, diff-scope checks, git worktrees/commits/merges, and health probes run at `0` LLM tokens; workers receive compact `PTM-255` task dossiers instead of full repo/git ceremony; small models handle `trivial`/`easy` leaves so expensive models only handle planning, hard leaves, and escalations.
2. **Deterministic vs. LLM boundary:**

   | Deterministic Code (`0` LLM tokens) | LLM Reasoning (Paid Tokens) |
   |---|---|
   | Routing selection, difficulty -> band mapping, provider cooldown checks | Writing code & tests inside the scoped task worktree |
   | Readiness lint (`PTM-254`) & file-overlap scheduling (`store.Overlaps`) | Interpreting ambiguous specs or diagnosing genuine test failures |
   | Worktree creation, scoped staging, secret rejection, checkpoint commits (`PTM-271`) | Resolving semantic git merge conflicts from a compact conflict packet |
   | Running `verify_cmds`, truncating passing logs, checking diff vs. `file_refs` (`PTM-250`) | Calling `escalate` (`PTM-256`) when a task is out of scope or unexpectedly hard |
   | Risk policy evaluation (`R0`–`R3`), fast-forward merge, non-force push, cleanup (`PTM-273`) | Authoring new tasks / decompositions (handled by planner/user) |

3. **Small-model readiness:** `Router.Select` enforces `PTM-254` readiness (a description, a specific `file_ref`, and `verify_cmds` or concrete criteria: `model.WorkerReady`) before routing to bands 1–2, uses `PTM-255` narrow task packets, captures compact failure excerpts automatically on stop, and offers bounded escalation (§5.6) via `PTM-256`.
4. **Independent verification:** Dispatched workers never self-certify completion. `ptm-link` runs `PTM-250` `verify_cmds` and `file_scope_policy` diff checks in the task worktree *and* re-verifies the merged result in `PTM-273` before the Pi marks the task `done`.
5. **Proportionality:** Deterministic chores (`script` mode) bypass T3 thread creation and worktrees entirely. Single `easy` leaves spawn one low-band (1–2) T3 thread without multi-agent overhead; parallel fan-out, soft gates (`R2`), and hard approval gates (`R3`) activate only when concurrency, risk, or cost warrant them.
6. **Cross-harness portability:** Orchestration, routing, policy, and UI speak only to `Runner` handles and abstract bands (`0`–`9`, §5.4). `T3Runner` is isolated in `internal/link/t3`; swapping in `ClaudeCLIRunner`, `AgyCLIRunner`, `LocalModelRunner` (`PTM-266`), or `PTMNativeRunner` (`PTM-259`/`PTM-267`) requires no changes to routing, state machine, or verification.

---

## Build Order & Epic `PTM-257` Decomposition

Splitting `PTM-257` into 8 atomic, incremental leaves (each useful and independently testable):

| Step | Leaf Summary | Key Files | Dependencies | Difficulty |
|---|---|---|---|---|
| **D1** | Dispatch SQLite migration, model structs, store CRUD, `model_profiles` / `provider_health`, and `R0`–`R3` risk policy engine | `internal/db/migrations/`, `internal/model/dispatch.go`, `internal/store/dispatch.go` | `PTM-258` | `medium` |
| **D2** | Swappable `Runner` adapter interface & zero-token `ScriptRunner` with process-group timeout/cancel and sanitized log excerpts | `internal/link/runner/`, `internal/link/connector.go`, `internal/link/daemon.go` | `PTM-258` | `medium` |
| **D3** | `T3Runner` launcher adapter wrapping `t3 thread start`, `show`, `send`, worktree binding, and hook `soft_hook_stop` cancel | `internal/link/t3/runner.go`, `internal/link/t3/t3.go`, `cmd/ptm-link/main.go` | `D2` | `medium` |
| **D4** | Wire `machine_capabilities` reporting and `link_commands` execution (`runner.*`, `script.run`) over the Pi-to-`ptm-link` stream | `internal/link/daemon.go`, `internal/link/client.go`, `internal/remote/team.go`, `internal/remote/dispatch.go`, `internal/model/team.go` | `D1`, `D2`, `D3`, `PTM-272` | `hard` |
| **D5** | Difficulty-based `Router` with `PTM-254` readiness gating, `store.Overlaps` deferral, and `provider_health` filtering (telemetry-based band learning is `PTM-320`) | `internal/dispatch/router.go`, `internal/store/dispatch.go`, `internal/store/queries.go` | `D1`, `PTM-251`, `PTM-254` | `medium` |
| **D6** | Dispatch orchestrator driving state machine, `PTM-255` worker packets, `PTM-250` verify loop, `PTM-273` merge into `parent_branch`, `PTM-256` escalation, rate-limit WIP failover, and reconnect reconciliation | `internal/dispatch/orchestrator.go`, `internal/store/dispatch.go`, `internal/remote/dispatch.go` | `D4`, `D5`, `PTM-250`, `PTM-255`, `PTM-256`, `PTM-273` | `hard` |
| **D7** | Shared dispatch & live operations REST/SSE API, `ptm dispatch` CLI subcommands, Web UI dispatch queue/controls/model profiles panel, and docs (`AGENT_GUIDE.md`, `README.md`) | `internal/api/handlers_dispatch.go`, `internal/api/server.go`, `internal/cli/dispatch.go`, `web/`, `docs/AGENT_GUIDE.md`, `README.md` | `D6` | `medium` |
| **D8** | Live end-to-end validation drill in scratch repo + scratch `PTM_DB` covering `ScriptRunner`, `T3Runner`, small-model leaf, verify failure retry/escalation, merge to parent branch, and simulated rate-limit failover | `docs/superpowers/specs/2026-12-10-ptm-dispatch-design.md`, `internal/link/t3/runner.go`, `internal/dispatch/orchestrator.go` | `D7` | `medium` |

---

## Testing & Live Validation

All automated tests run against temporary SQLite databases (`t.TempDir()`) and temporary git repositories/bare remotes — never against the production Pi database.

- **Unit tests:**
  - `Router.Select`: band selection (`0`–`9` from difficulty and escalation floor), `PTM-254` unready bump to band 4, `provider_health` cooldown exclusion, `store.Overlaps` deferral (implemented in `internal/dispatch/router_test.go`).
  - Risk policy engine: `R0`–`R3` classification, safety floor immutability against prompt/agent overrides, `actorGuard` enforcement.
  - `ScriptRunner`: exit codes, process-group timeout kill, bounded excerpt truncation, secret redaction.
  - `T3Runner`: mocked `t3` CLI script testing stdin prompt passing, JSON parsing (`threadId`, `link`, `worktreePath`, `branch`, `activeRunId`), `Inspect`, `Deliver`, and `soft_hook_stop` denial via `PreToolUse`.
  - Multi-user isolation: user A cannot read/cancel/dispatch to user B's runs or `ptm-link` machines.
- **Integration tests (fake `Runner` + temporary bare git remote):**
  - Happy path: `queued -> launching -> running -> verifying -> merging -> succeeded` merging cleanly into both `main` and a non-`main` `parent_branch`.
  - Verify retry -> capability escalation (consult, retry, jump or lateral move) preserving WIP commits.
  - Rate-limit failover: `StopFailure` hook -> WIP checkpoint commit -> re-route to backup provider on same branch/worktree -> resume.
  - All-providers-cooled -> `paused_rate_limit` -> automatic resume after `resume_at`.
  - `ptm-link` disconnect/reconnect reconciliation within `90s` grace vs. `10m` orphan handling.
  - `R3` gate (`deploy`, `force-push`, `> max_parallel_runs`) blocking via `ptm_ask` until `by_user: true` resolution.
- **Stage 8 live validation (required before closing `D8`):**
  - Against a scratch `PTM_DB` and scratch git repo connected to local `t3` and `ptm-link`: dispatch (1) a deterministic script task, (2) a small-model leaf in T3 verifying worktree/parent-branch tracking + `PTM-250` verify + `PTM-273` merge/cleanup, and (3) a simulated rate-limit failover preserving WIP commits.

---

## Calls to Check

Approved by the user on 2026-12-10 (PTM-300), with the clarifications to calls 3 and 4 noted inline.

1. **Safe default dispatch mode:** New and existing projects default to `mode: "manual"` (`supervised` and `auto` require explicit opt-in) so `ptm` never starts paid LLM runs unprompted.
2. **Unified command channel shared with `PTM-272`:** Dispatch, verification (`PTM-250`), and programmatic git (`PTM-272`) share one SQLite-backed `link_commands` queue delivered over `/v1/team/stream`, bridging `ptm-web` and `ptm-mcp` with zero inter-process RPC.
3. **`T3Runner.Cancel` honest boundary:** Because `t3@0.1.15` has no CLI `cancel`/`interrupt` command, `T3Runner.Cancel` uses `soft_hook_stop` (marking the run cancelled, rejecting merge, and denying further tool edits via `ptm-link` hooks) plus a direct UI thread link until `t3` adds native cancel or launchers move to `ptm`'s own runner. *PTM-300:* adding native cancel to T3 Code ourselves is acceptable if soft-stop proves insufficient; keep it behind the `Runner` adapter so `ptm` never depends on T3 beyond `internal/link/t3`.
4. **No MCP prompt bloat:** Phase 1 adds no dispatch tools to MCP `tools/list`; dispatch operations go through the shared REST/SSE API, Web UI, and `ptm dispatch` CLI to protect `PTM-244` token budgets. *PTM-300:* the MCP interface is not frozen and may change as needed, as long as it does not become bloated.
5. **Initial numeric guardrails:** Soft parallel cap `3` (`R2`), hard parallel cap `5` (`R3`), `2` verify retries before escalation, `1` automatic escalation move (jump or lateral) per task, `5` rate-limit failovers per task, `90s` reconnect grace period, and `10m` orphan threshold.
6. **Harness-driven completion:** Dispatched runs transition a task to `done` only after `PTM-250` verification and `PTM-273` merge into `parent_branch` succeed.

---

## Left to the Builder

Exact SQL column defaults and index names, HTTP pagination query parameters, initial default seed rows for `model_profiles`, Web UI dispatch panel styling within existing CSS, and `ptm dispatch` CLI subcommand flag ergonomics.
