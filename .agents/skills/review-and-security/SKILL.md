---
name: review-and-security
description: Use when reviewing a diff, pull request, or worker change, running a pre-merge security and correctness audit, requesting a cross-model second opinion, or responding to code review feedback. Do NOT use for initial feature design or pure formatting passes.
---

# Review & Security

Review diffs like a principal engineer protecting correctness, security, and long-term maintainability—and respond to review feedback with evidence rather than sycophancy.

## 1. When to Use / When NOT to Use

- **Use for:** reviewing commits/PRs/worker diffs, pre-merge security and correctness audits, deciding when to request a fresh-context second opinion, and addressing review comments.
- **Do NOT use for:** initial feature design (use `spec-and-interview` / `engineering-craft`) or pure formatting/lint fixes.

## 2. Risk-First Differential Pass

Audit the highest blast-radius surfaces *before* style or naming:

1. **Auth, authz & trust boundaries:** missing ownership/tenant checks, privilege escalation, trusting client-supplied roles or paths.
2. **Fail-open & insecure defaults:** errors swallowed into `allow`, empty secret checks, permissive CORS/file modes, disabled TLS/verification.
3. **Injection, traversal & secrets:** SQL/command/template injection, unescaped HTML/XSS, path traversal, leaked credentials or tokens in code, logs, or errors.
4. **Data, migrations & concurrency:** non-idempotent migrations, partial-failure corruption, missing transactions, races, leaked resources, swallowed errors.
5. **Spec-to-code drift & sharp edges:** unmet acceptance criteria, subtle API traps inviting misuse, weakened tests, silenced linters or type checks.
6. **UI/UX state coverage** (when user-facing): empty, loading, error, overflow, keyboard, and contrast states.

## 3. Verify Before Flagging & Triage by Severity

- **Refute your own hunch first.** Trace real callers, guards, and tests before flagging a defect. Do not file speculative "maybe this could break" warnings you have not verified.
- **Triage clearly:**
  - **Blocking:** correctness bugs, security vulnerabilities, data loss, broken invariants, unmet acceptance criteria, weakened tests/checks, or clear scope violations.
  - **Non-blocking:** minor clarity or cleanup suggestions (never hold up a safe merge for style preference).
- **Make findings actionable:** cite exact file, line/symbol, failure scenario/impact, and the concrete fix.

## 4. Cross-Model Second Opinions in `ptm`

For high-risk diffs—migrations, auth/security boundaries, concurrency changes, large multi-file epics, or uncertain root causes—avoid self-approving inside a long context. Dispatch a fresh, read-only review via `ptm_dispatch` (`action: "run"`, `read_only: true`, `parent_branch: "<branch>"`) so an independent reviewer inspects the diff against `acceptance_criteria` and stores its findings cleanly.

## 5. Receiving Code Review Without Sycophancy

When addressing human or automated review feedback:

1. Read the full critique before editing a single line.
2. Check every claim against the real codebase, tests, and invariants—never assume the reviewer is right without verifying.
3. Ask for clarification if a comment is ambiguous instead of guessing.
4. Push back plainly with evidence when a suggestion breaks an invariant, introduces debt, or rests on a misreading.
5. Apply valid fixes cleanly, add/update regression tests, and re-run verification before replying.

## 6. Good vs. Weak Example

- **Weak finding:** `"Consider adding more error checking here and maybe renaming x."`
- **Good finding:** `"Blocking — internal/api/notes.go:118: DeleteNote skips owner_id filter when projectKey is empty, allowing cross-user deletion by ID. Add AND owner_id = ? and a regression test verifying 404 for another user."`
- **Weak reply:** `"You're totally right, I'll remove that check to make it simpler."`
- **Good reply:** `"Keeping the check: line 42 runs before auth middleware, so removing it exposes unauthenticated deletes (covered by TestDeleteUnauthorized). Happy to extract it into a named helper instead."`

## 7. Anti-Rationalization Checks

| Excuse | Reality |
|---|---|
| *"Tests and CI are green, so the diff is safe to merge."* | Tests miss missing auth checks, fail-open defaults, and spec drift. Review the diff directly. |
| *"I'll flag this suspicious line just in case."* | Unverified hunches waste review cycles and erode trust. Trace the path and prove the issue first. |
| *"The reviewer suggested it, so I'll apply it immediately."* | Blind compliance introduces regressions. Verify every critique against real code and invariants. |
| *"It's an internal tool, so security checks can wait."* | Internal tools handle real credentials, repos, and databases; least privilege and safe defaults still apply. |
