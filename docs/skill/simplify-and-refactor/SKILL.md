---
name: simplify-and-refactor
description: Use for a focused post-implementation simplification pass over just-touched code, or for an explicit behavior-preserving refactor to reduce complexity and deepen modules. Do NOT mix opportunistic refactors into unrelated bug fixes or scoped worker leaves.
---

# Simplify & Refactor

Keep code simple, flat, and cohesive—without sneaking unrelated churn into feature or bugfix diffs.

## 1. When to Use / When NOT to Use

- **Use for:** (A) tightening your own diff after implementing a non-trivial change and before merging, or (B) an explicit refactoring task aimed at readability, duplication, or module boundaries.
- **Do NOT use for:** drive-by rewrites inside an unrelated bugfix, or editing files outside a dispatched worker leaf's `file_refs`.

## 2. Mode A — Post-Implementation Simplify Pass (Just-Touched Code Only)

Before merging a non-trivial change, re-read your diff and check *only the code you touched*:

1. **Flatten control flow:** replace deep `if/else` nesting with guard clauses and early returns.
2. **Collapse accidental abstraction:** inline single-use helpers, redundant wrappers, and speculative interfaces/config flags nobody asked for.
3. **Delete dead code & noise:** remove unused variables/branches, obsolete comments, and comments that merely restate the code.
4. **Reuse existing primitives:** replace hand-rolled loops/parsers/checks with standard library calls or existing repo helpers.
5. **Sharpen names:** rename ambiguous identifiers to match repository conventions and domain terms.
6. **Re-verify:** re-run tests/vet/lint after simplifying—never treat cleanup as "zero risk".

## 3. Mode B — Behavior-Preserving Refactoring

When tasked with refactoring existing code:

1. **Characterize first:** confirm existing behavior is locked by tests before moving or reshaping code. If coverage is missing, add characterization tests first (see `testing-craft`).
2. **Separate structure from behavior:** land structural refactors in distinct commits or `ptm` leaves—never mix behavioral changes and broad restructuring in one diff.
3. **Deepen shallow modules:** prefer cohesive modules with small, clear interfaces over fragmented pass-through layers or flag-ridden helpers.
4. **Propose before expanding:** if the right cleanup reaches far beyond the task scope, propose it to the user with trade-offs (or log a follow-up `ptm` task) rather than silently rewriting stable code.

## 4. Surgical Diff Discipline

- Touch only lines required for the current goal.
- Match the surrounding file's style and conventions; avoid unrelated reformatting or import/comment churn.
- Every deleted line that simplifies behavior without losing an invariant is a win.

## 5. Good vs. Weak Example

- **Weak:** Wrap a single `strings.TrimSpace` check in a new `InputNormalizer` interface, factory, and `options` struct "in case we add more rules later."
- **Good:** Inline a plain 3-line helper (or direct guard clause) that returns an explicit error on empty input, matching existing validation in the same package.

## 6. Anti-Rationalization Checks

| Excuse | Reality |
|---|---|
| *"I'll leave this extra wrapper/abstraction in case we need it later."* | Speculative abstractions tax every reader today. Add indirection when the second real caller arrives. |
| *"While fixing this bug, I'll clean up the surrounding 200 lines too."* | Mixed diffs hide bugs and complicate review/rollback. Keep bugfixes surgical; log refactors separately. |
| *"It's just a refactor, so I don't need characterization tests first."* | Without tests, a refactor is guesswork. Lock current behavior before reshaping it. |
| *"I'll fix this subtle behavior quirk mid-refactor."* | Mixing behavior and structure breaks safe verification. Commit the refactor cleanly, then change behavior. |
