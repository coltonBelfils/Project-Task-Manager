# Dispatch architecture

Dispatch lets ptm run ready tasks on models (or as plain scripts) by itself, on the computers that run `ptm-link`. This page says how it fits together today. Using and configuring it is in [OPERATORS.md](OPERATORS.md#dispatch-web-api-and-cli); the full design with its alternatives, research and history is in [archive/2026-12-10-ptm-dispatch-design.md](archive/2026-12-10-ptm-dispatch-design.md), whose section numbers (§5.1 to §5.9) comments in the code refer to.

## Principles

- **Cheapest path that works.** Scripts, checks and git cost no tokens and run without a model. A model run starts in the lowest band likely to succeed.
- **A worker never certifies itself.** ptm verifies, merges and completes the task; the worker's word that it is done only starts that.
- **The user decides what is risky.** Limits are enforced in code, not by prompts. No agent message can lift them. User agents may spawn bounded sub-agent runs via `ptm_dispatch` (depth 1, no scripts, tighter expense ceiling and hourly/active caps), while settings, model profiles, autonomy policy, and R3 approvals stay strictly user-only.
- **Bounded.** Retries, escalations and failovers all have caps, and then the user is asked.
- **Runners are replaceable.** Everything specific to T3 Code or a provider stays behind the `Runner` interface.

## Parts

```
web UI, ptm dispatch ──► ptm serve (REST + SSE)        writes dispatch_requests
                              │  SQLite (WAL)
user agents (ptm_dispatch) ──► ptm mcp --http          runs the orchestrator
                              │  team stream: commands down, results and events up
                         ptm-link on each computer      runs scripts, workers, checks and git
```

| Part | Where | Job |
|---|---|---|
| Orchestrator | `internal/dispatch` | Moves each run through its lifecycle |
| Router | `internal/dispatch/router.go` | Picks band, model and machine for a task |
| Calibration | `internal/calibrate` | Moves models between bands and expense tiers by outcome |
| Risk policy | `internal/risk` | Classifies actions `R0` to `R3`, and shell commands as safe, destructive or deploy |
| Storage | `internal/store` (`dispatch*.go`, `link_commands.go`), `internal/orchstore` | Runs, settings, profiles, provider health, link commands |
| Server wiring | `internal/remote` | Ticks, hook events, requests from the web UI, the command channel |
| Runners | `internal/link/runner`, `internal/link/t3` | `script`, `openai_compat` and `t3` adapters |
| Verify and git | `internal/link/verify`, `internal/link/git` | Checks in a sandbox; branches, checkpoints, merges |

Only the `ptm mcp --http` process drives runs, because it holds the `ptm-link` streams. `ptm serve` cannot reach a machine, so starting, cancelling, retrying and redirecting a run writes a row in `dispatch_requests`, which the MCP server picks up within about 2 seconds.

## Command channel

The server queues a row in `link_commands`; the machine's team stream sends it down; `ptm-link` runs it in the background and posts the result. Delivery is at least once and execution is idempotent by command ID. Kinds are `git.*`, `verify.run`, `script.run` and `runner.launch`, `inspect`, `deliver`, `cancel` and `probe`. Long commands have their own worker slots, so they never hold up a merge, and inspecting or cancelling a run needs no slot. `~/.config/ptm/link-no-dispatch` (or `$PTM_LINK_NO_DISPATCH=1`) makes a computer refuse dispatched work.

## A run's life

```
queued ─► launching ─► running ─► verifying ─► merging ─► succeeded
   │                      ▲  │         │           │
   ▼                      │  │         │           └─ conflict ─► resolving_conflict ─► running
awaiting_approval         │  │         └─ checks fail ─► running (retry) or escalating
                          │  └─ rate limit ─► failing_over ─► next model, or paused_rate_limit
                          └──── next run of the same task
```

It can also end `failed` or `cancelled`, or wait as `orphaned` while its machine is away.

- **State and phase.** A state says what step a run is in, a phase what it waits for there: `link_updating` (queued), `reviewing` and `awaiting_review` (verifying), `merge_queued` (merging). `fsm.go` holds the allowed moves. Every change is a compare-and-set on both, so of two handlers that saw the same run only one moves it. Leaving a step cleans up after it (open decisions, reviewers, a paused merge).
- **One lock per task** (`locks.go`), shared by a server's orchestrators. The tick skips a busy task; controls and hooks wait for it.
- **Claim.** The run's agent holds the task before the launch, so nobody else can start or finish it. Creating the run, joining its agent, claiming the task and opening the attempt are one transaction (`store/dispatch_claim.go`), linked by id: `dispatch_runs.agent_id` and `task_attempts.dispatch_run_id`.
- **Usage.** `model_usage` is the one ledger of tokens and charges, for costs, daily budgets and quotas. Each row names the run it was spent on. Totals that an agent only stated (`ptm_done` telemetry) are in it too, as one `reported` row per attempt that holds what the measured rows do not cover.
- **Worktrees.** ptm-link makes the task's worktree and later runs reuse it. T3 Code cannot start in an existing worktree, so there each run gets its own, on a branch `<task>-r<run>` that starts from the previous run's work.
- **When the worker's turn ends** (its `ptm_finish`, a hook, or an inspect for scripts and API workers), ptm commits a checkpoint, runs the `verify_cmds` and the file-scope check, and sends a failure back to the worker up to `max_verify_retries` times. If all passes, it merges into the recorded parent branch, verifies the merged result, pushes without force, and completes the task.
- **No `verify_cmds`?** Then nothing has checked the change, so a read-only reviewer model, `review_band_offset` bands above the worker, reads the diff first. It approves, asks for changes, or defers to the user. The user also decides when no reviewer gives a verdict.
- **Read-only runs** (`read_only: true`) are for cross-checking or reviewing work without editing the repository. They skip `FILE_OVERLAP`, forbid edits/commits, skip WIP checkpoints on cancel/redirect, verify zero changed files plus clean worktree teardown (plus optional `verify_cmds`), transition directly from `verifying` to `succeeded` without merging or invoking a second reviewer, and store their findings in the task's `resolution`.
- **Requester notifications.** Runs spawned by a user agent record `requested_by_agent`. Completion, PR open, failure, review fallback, and user rejection/cancellation send a team wake message (`from_role: "ptm"`, `answer: "wake"`) to the caller, suppressing the `for: user` give-up decision while the caller is still alive.

## Choosing a model

- **Bands 1 to 9** rank models by quality, per effort level; band 0 is a script. Difficulty gives the starting band: trivial 1, easy 2, medium or unrated 4, hard 5, expert 6. A leaf that is not ready for a small model starts at 4.
- **Candidates** are the enabled `model_profiles` of the band, on connected machines that have a checkout, a free slot and that model, and whose quota pool is not cooling. They are ranked by priority, quota left, cost weight, then load.
- **Quota pools** (`model.QuotaPool`) are what a rate limit cools, for example `claude`, `antigravity:gemini` and `antigravity:partner`, or a single model for some free providers.
- **Expense tiers** `E0` (free) to `E5` are separate from bands and decide approval: a run at `approve_from_expense` (default 5) or above waits for the user, as does a model with no known tier.
- **Deferral.** When a task cannot run now, the plan says why (`ALL_COOLING`, `NO_MACHINE`, `MACHINE_OFFLINE`, `FILE_OVERLAP`, `NO_MATCHING_CANDIDATE`) and nothing starts.
- **Data terms.** Models that train on prompts are used only if the project allows it.

**Learning.** After enough attempts at its band, a model that fails often moves down a band and one that nearly always passes first time moves up. Each project learns a starting band per difficulty, and a small share of first runs explores one band lower so that it can also fall. Expense tiers follow observed cost, but a move that would end the need for approval waits for the user. Every move is logged with its evidence.

## When things go wrong

- **Rate limit.** The pool cools until its reset, the work is checkpointed, and a successor run goes on with another model of the band (`max_failovers`). If every candidate is cooling, the run pauses and resumes by itself. Provider errors fail over the same way and are not held against the model.
- **The worker fails or gives up.** Without a model, triage first retries what looks like an environment problem and sends an unclear spec to the user. Otherwise a read-only consult (`consult_band`, default 6) diagnoses the failure, the original band retries once with that plan, and then the run jumps to the recommended band or moves sideways to another company's model (`max_escalations`). After that the user is asked how to continue.
- **A machine goes away.** Its runs wait and are never moved, since it may hold unpushed work. After 10 minutes they are `orphaned`; after 24 hours the user is asked once whether to keep waiting. On reconnect ptm inspects each run and goes on, relaunching a lost worker once.
- **The server restarts.** Commands stay open in the database and `ptm-link` still reports their results, so the tick continues each run from the step it was in.
- **Cancel.** Work is checkpointed on the branch and the task returns to `todo`. T3 Code has no way to interrupt a thread, so ptm-link's hooks refuse the thread's further edits and tell it to stop.

## Autonomy

| Level | Meaning | Examples |
|---|---|---|
| `R0` | Silent | reads, checks, task worktrees, checkpoint commits |
| `R1` | Runs, visible live | a normal run, a tested merge, a push without force, a failover |
| `R2` | Confirmed first in `supervised` mode, otherwise runs | escalations, many parallel runs, a task without `verify_cmds` |
| `R3` | Always waits for the user | deploys, destructive commands, runs over the expense tier, budget or `max_parallel_runs` |

`autonomy_policy_json` can move action classes between levels per project, but never deploys, destructive commands or high-cost runs below `R3`.

Modes: `manual` (default) starts only what the user starts. `supervised` also asks at `R2`. `auto` also starts worker-ready leaves by itself, on free models only, once per task. `dispatch_paused` stops new launches.

## Security

- Every table is scoped to its owner; one user's server can never send commands to another's machine.
- Changing settings and models, approving, and controlling other callers' runs are for the user: the REST API refuses agents, and `ptm_dispatch` lets a user agent cancel, retry, or redirect only runs it spawned. Dispatched workers cannot spawn or control runs (max depth 1), and scripts are refused for agents.
- **T3 worker-token caveat.** Until headless workers use per-run `ptm_w_...` worker tokens (`PTM-391`), T3 Code workers share the user's normal MCP token; the non-dispatched team-agent check plus hard project-wide caps (`max_parallel_runs`, `agent_max_active_runs`, `agent_max_spawns_per_hour`, `agent_max_pending_approvals`, and `agent_approve_from_expense`) bound what they can do in the meantime.
- Status notes, errors and check output are redacted before they are stored. Provider keys stay on the machine that uses them.
- API workers run commands in a sandbox (bubblewrap or Seatbelt) without network or credentials. On a computer without one they get no command tool.
