# `ptm` Product Principles & Design Priorities

Date: 2026-12-09

## Direction

`ptm` is evolving from cross-session task memory and multi-agent coordination into a **thick meta-harness / intent-to-execution layer** sitting on top of disparate agent harnesses, models, scripts, and services.

Rather than the user having to pick and babysit specific agents, `ptm` should accept intent directly, decide the best execution path (a deterministic script, one small model, several coordinated agents, or an external service), and execute it more accurately and with fewer tokens than running without `ptm`.

Every feature, architecture decision, and design spec should be evaluated against the priorities below.

---

## Core Priorities

### 1. Useful to the User (Intent → Execution) and to Agents (Force Multiplier)

- **For the user:** You talk to `ptm`, not to an individual agent. `ptm` accurately translates your intent into the best execution plan — whether that takes 5 coordinated agents, one smaller model, a plain build/test script, or an external service — and executes it more effectively and accurately than if `ptm` were not in the mix. Only genuine ambiguities or high-impact decisions surface back to you (`ptm_ask`).
- **For agents:** Using `ptm` as a tool makes every agent's work easier, faster, and more accurate. Mechanical ceremony (claiming, context assembly, file overlap checks, worktree and merge choreography, running verification checks) should be absorbed by the harness so agents spend their context and reasoning on judgment and code.

### 2. Token Efficiency (Per-Task and Project-Wide)

- Using `ptm` must leave both each individual task and the project as a whole more token-efficient than working without it.
- **Zero-token deterministic execution first:** The cheapest token is the one never sent to a model. Builds, tests, lints, diff-scope checks, `wait_kind` checks, git merge steps, and repeatable recipes should run deterministically in the harness, calling an LLM only where reasoning or code editing is needed.
- **Curated dossiers over repeated rediscovery:** Fresh sessions burn most of their tokens re-reading and grepping code earlier sessions already understood. `ptm_start` and worker packets should deliver tight, high-signal context (exact `file_refs`, crisp prerequisite `resolutions`, strictly relevant `notes`) so workers start productive immediately.
- **Minimal `ptm` overhead:** Keep tool schemas, server instructions, agent docs, and tool replies compact. Dispatch clean, focused leaf contexts rather than letting long threads grow quadratically.

### 3. Enable Smaller and Less Powerful Models to Participate Effectively

- Smaller and cheaper models must be first-class, reliable workers — not an afterthought.
- **Strong decomposition → narrow execution:** Stronger models (or `ptm` + the user) break work into execution-ready leaves with explicit `file_refs`, invariants, and machine-checkable `acceptance_criteria`. Task `difficulty` acts as an active routing signal.
- **Focused worker surface:** A small model executing one leaf should receive a tight task packet plus edit/test tools — not 16 project-management tools and tens of kilobytes of team/git process docs.
- **Clean, cheap escalation:** When a leaf turns out larger, ambiguous, or broken in ways outside scope, the worker has a structured escalation path (capturing failure evidence) instead of burning tokens flailing or guessing.
- **Incremental model path:** Start by routing to cloud small/fast tiers across existing providers, keeping the model/capability registry open for local models down the road.

---

## Supporting Priorities

### 4. Independent Verification & Ground Truth

- Never rely solely on an agent reporting that it is done, especially as more work delegates to smaller models and multi-agent runs.
- Pair `acceptance_criteria` with executable verification commands run deterministically by the harness, check actual diffs against declared `file_refs`, allow separate verifier checks on high-risk work, and roll back cleanly on failure.

### 5. Measurement & Closed Feedback Loops

- Track concrete execution telemetry per task: provider/model used, duration, token usage (where harnesses expose it), first-pass verification rate, retries, escalations, and human interventions.
- Use real outcome data — alongside `ptm_feedback` — to tune routing across model tiers and verify that `ptm` actually lowers tokens and raises accuracy over time.

### 6. Provider / Harness Agnosticism & Graceful Failover

- Treat underlying harnesses, providers, models, and local tools (Claude Code, Antigravity, Codex, T3, local models, plain scripts) as capability tiers behind clean adapters.
- When a provider hits a rate limit, a session crashes, or a machine goes offline, `ptm` should pause, hand off, or fail over cleanly without losing state or locking you to one vendor.

### 7. Gradient Risk-Based Autonomy & Clear Visibility

- **Gradient autonomy (not binary):** Autonomy decreases smoothly as risk, cost, or irreversibility increases — refined iteratively as we go. Safe, nondestructive work (branch edits, commits, tested merges, and non-force pushes) runs autonomously with live visibility; elevated cost or architectural trade-offs surface a preview or quick confirmation; deploys (for now, subject to change later), destructive operations (force-pushes, resets, deletions), and high-cost multi-agent runs pause behind hard `for: user` approval gates.
- **Clear visibility across evolving interfaces:** Whatever interface sits between you and `ptm` must clearly communicate what is happening, in text or ideally via a live UI showing understood intent, active scripts/models/agents, touched files, and clean pause/redirect/cancel controls.
- **Interface trajectory:** Keep T3 Code as the primary harness launch/visibility interface for now while designing a shared `ptm` backend intent/operations API that powers a rich Web UI (plus a T3 chat interface backed by the same API) and eventually native apps per platform sharing the same controls, hooks, and visibility. Once `ptm`'s own interface is rich enough to replace T3, launching and visibility move there cleanly behind swappable adapters.

### 8. Proportionality (Complexity & Overhead Match the Task)

- The complexity and overhead of a task must be proportional to the task itself.
- A trivial fix or plain build script should execute with near-zero ceremony. Full decomposition, separate worktrees, multi-agent coordination, and multi-stage verification should activate only when the task's size, risk, or parallelism justifies them.

### 9. Active Memory Hygiene & Graduating Repeated Work to Tools

- **Memory hygiene:** Keep project memory sharp over time using automatic file-overlap staleness detection, concise resolutions, and epic rollups so notes and plans do not rot into noisy bloat.
- **Graduate repeated procedures:** Any multi-step workflow agents repeat across sessions (safe merges, test/vet suites, deploys, triage) is a candidate to become a zero-token deterministic script or recipe in `ptm`.

---

## Spec & Feature Review Checklist

Before approving a new design spec or major capability, verify how it answers:

1. **Token impact:** Does this reduce total tokens per task and across the project, including `ptm`'s own injected prompt/schema/reply footprint?
2. **Deterministic vs. LLM boundary:** What parts of this workflow can run as zero-token code or scripts rather than asking a model to follow prose instructions?
3. **Small-model readiness:** Could a smaller or cheaper model participate reliably here with a narrower prompt and explicit acceptance checks?
4. **Independent verification:** How is success verified independently of the worker agent claiming "done"?
5. **Proportionality:** Does a trivial task stay lightweight and fast without inheriting heavy multi-agent ceremony?
6. **Cross-harness portability:** Does this stay cleanly decoupled from any single AI provider or harness behind adapters?
