---
name: testing-craft
description: Use when writing tests, reproducing bugs with regression tests, designing verify_cmds for ptm leaves, or hardening invariants with edge-case, property, or fuzz tests. Do NOT use for pure documentation or copy-only changes with no executable behavior.
---

# Testing Craft

Write tests that fail when behavior breaks, stay clear when internals evolve, and run fast and hermetically so both humans and `ptm` verification can trust them.

## 1. When to Use / When NOT to Use

- **Use for:** new features, bug fixes (regression tests), refactoring characterization tests, property/fuzz testing tricky logic, and authoring `verify_cmds` on `ptm` leaves.
- **Do NOT use for:** pure Markdown, comment, or copy-only edits with no executable behavior.

## 2. Red → Green → Refactor (Prove the Test Can Fail)

1. For bugs and new behavior, write a focused failing test **before** editing production code.
2. Run it and confirm it fails **for the expected reason** (not a typo or compile error).
3. Write the minimal root-cause fix to turn it green, then simplify if needed (keeping tests green).
4. If you ever wrote a test *after* the fix, temporarily confirm the assertion fails when the fix is reverted or broken—never ship a test that passes unconditionally.

## 3. Test Behavior, Not Internals

- Assert observable outputs, persisted state, returned errors, and invariants through public boundaries—not private helper calls or exact SQL/string formatting unrelated to the contract.
- Prefer **real, isolated fixtures** (temp directories, temp SQLite DBs, in-memory HTTP servers) and narrow boundary fakes over mocking the unit under test.
- Prefer **DAMP readability** over clever DRY abstractions: a reader scanning one failing test case should see its setup, action, and assertion without chasing five layers of helpers.

## 4. Cover Failure Paths & Invariants

- **Boundaries:** 0, 1, max, empty, whitespace, missing optional fields, malformed/oversized inputs.
- **Failure paths:** explicit error codes/types, permission denials, rollback/partial-failure safety, idempotency on retry.
- **Concurrency:** race-safety and ordering where shared state or transactions are involved.
- **Property-based & fuzz tests:** reach for these on parsers, serializers, normalization rules, state machines, and DAG/graph invariants where hand-picked examples miss corner cases.

## 5. Deterministic `verify_cmds` for `ptm`

Every `verify_cmds` entry on a `ptm` leaf runs without network or credentials:

- **Offline & hermetic:** never download dependencies, hit external APIs, or touch real user databases/configs.
- **Targeted & fast:** prove the leaf's `acceptance_criteria` directly (e.g. `go test ./internal/store -run TestTaskCycle`), reserving full suites for integration/final checks.
- **Zero false greens:** assert exit code and real behavior—avoid `|| true` or tests that skip silently when fixtures are absent.

## 6. Good vs. Weak Example

- **Weak:** Mock the store interface to return `nil`, call `CompleteTask`, assert `mock.called == true`. (Passes even when persistence, cycle checks, or error handling break.)
- **Good:** Use a temp DB fixture, create a blocked task whose prerequisite is open, assert `CompleteTask` returns `GUARDRAIL_BLOCKED_TASK` and leaves the task `todo`; then complete the prerequisite and assert completion succeeds and unblocks dependents.

## 7. Anti-Rationalization Checks

| Excuse | Reality |
|---|---|
| *"The fix is obvious—I'll add tests later."* | Unverified fixes regress silently. Prove the failure first, then fix it. |
| *"Mocking everything makes the unit test faster."* | Mocking the behavior under test validates your mock, not the code. Use real temp fixtures. |
| *"I'll loosen this assertion / add a retry to make the test green."* | Weakened assertions and flaky retries hide real bugs. Fix the root cause or nondeterminism. |
| *"Happy path is tested; error paths are simple."* | Most production bugs live in empty, boundary, error, and retry paths. Test them explicitly. |
