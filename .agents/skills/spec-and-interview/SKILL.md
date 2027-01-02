---
name: spec-and-interview
description: Use when a request is underspecified, open-ended, or spans multiple subsystems with product or architectural trade-offs—before writing code or creating a detailed task tree. Do NOT use for clear bug fixes, single-file tweaks, or fully specified tasks.
---

# Spec & Interview

Resolve genuine ambiguity before writing code or building a brittle plan. Good specs emerge from reading the codebase first, asking only the decisions the code cannot answer, and mapping settled choices cleanly into `ptm`.

## 1. When to Use / When NOT to Use

- **Use for:** new features, open-ended requests, data-model or API redesigns, multi-subsystem changes, or requests with unstated constraints, failure modes, or non-goals.
- **Do NOT use for:** clear bug fixes, single-file edits, typo/copy tweaks, or tasks where the prompt and codebase already settle the design.

## 2. Read First, Ask Second

Before asking the user anything:

1. Inspect the relevant code, tests, recent git history, and existing patterns.
2. Search existing work and durable facts with `ptm_find` and `ptm_note`.
3. Never ask the user a fact you can answer by reading the repository. Only escalate product intent, scope boundaries, user-visible behavior, irreversible trade-offs, and external constraints.

## 3. Walk the Decision Tree

- List the open decisions and separate **prerequisites** from downstream details.
- Ask only the **frontier**—decisions whose prerequisites are already settled. Start with the one question (or tiny batch of independent ones) that most narrows the design.
- Give each question a **recommended option** and concise trade-offs so the user can confirm in one sentence.
- Probe the corners people forget:
  - **Data model & invariants:** ownership, illegal states, persistence, migrations.
  - **Boundaries & contracts:** API shape, compatibility, permissions/security.
  - **Failure & edge behavior:** empty/error/conflict states, retries, partial failure.
  - **Scope & non-goals:** what is explicitly out of scope for this change.

## 4. Map Settled Intent to `ptm`

Once the direction is clear (or when a choice blocks progress):

- **Blocking user choices** → atomic `ptm_ask` calls (one question per call, with `context`, `options`, and `blocks`). Never bundle unrelated choices into one prompt.
- **Settled implementation plan** → one `ptm_add` call creating a coarse parent (`kind: "epic"` when multi-leaf) and atomic, dependency-ordered leaves carrying `description`, specific `file_refs`, `acceptance_criteria`, and offline `verify_cmds`.
- **Durable constraints & non-goals** → `ptm_note` so later sessions do not reopen settled questions.

## 5. Good vs. Weak Example

- **Weak:** Ask `"How should auth, config storage, CLI flags, and migrations work?"` and add one leaf `{title: "Build auth feature"}`.
- **Good:** Read `internal/api/auth.go` first, then send one atomic `ptm_ask`:
  - `question`: `"Should API tokens expire automatically?"`
  - `context`: `"Stored hashes already exist in tokens table without an expiry column. Adding expires_at supports rotation; keeping tokens non-expiring avoids re-auth churn. Recommend optional expires_at defaulting to none."`
  - `options`: `["Optional expiry (default none)", "Mandatory 90-day expiry", "Never expire"]`
  - `blocks`: `["APP-12"]`
  Then split implementation into worker-ready leaves once answered.

## 6. Anti-Rationalization Checks

| Excuse | Reality |
|---|---|
| *"I'll assume sensible defaults and build now to save time."* | Wrong silent assumptions waste far more effort than one crisp question upfront. |
| *"I'll dump 10 questions at once to get it over with."* | Bundled questions hide dependencies and overwhelm the user; walk the frontier one decision at a time. |
| *"I'll ask the user how this module currently works."* | Read the codebase, tests, and `ptm_note` first. Spend user attention only on judgment calls. |
| *"Every request deserves a full interview and spec."* | Match ceremony to ambiguity—skip interviewing for clear bugs or trivial edits. |
