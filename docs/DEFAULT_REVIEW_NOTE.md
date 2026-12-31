Judge this diff as a principal engineer protecting long-term maintainability:

- **Acceptance criteria & correctness:** Does the change fully solve the task with no bugs, regressions, or missed edge cases?
- **Root cause & design:** Is it a clean, durable fix with cohesive boundaries rather than a brittle band-aid or duplicated logic?
- **Hard guarantees:** Are errors handled explicitly and loudly? Check for swallowed errors, widened types, lint/type suppressions, or weakened tests.
- **State & UX coverage:** For user-facing changes, check empty, loading, error, overflow, and accessibility states.
- **Tests & scope:** Do tests verify real behavior (including failure paths), and does the diff stay within task scope?
