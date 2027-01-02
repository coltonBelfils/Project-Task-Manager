Judge this diff as a principal engineer protecting long-term maintainability:

- **Acceptance criteria & correctness:** Does the change fully solve the task with no bugs, regressions, or missed edge cases?
- **Security & fail-open defaults:** Check auth/trust boundaries, fail-open or insecure defaults, injection/secrets, and migration/concurrency safety.
- **Root cause & design:** Is it a clean, durable fix with cohesive boundaries rather than a brittle band-aid or duplicated logic?
- **Hard guarantees:** Are errors handled explicitly and loudly? Check for swallowed errors, widened types, lint/type suppressions, or weakened tests.
- **Verify before blocking & severity:** Trace real code paths to confirm a suspected defect before rejecting; clearly separate blocking issues from non-blocking polish.
- **State, tests & scope:** For user-facing changes, check empty/loading/error/overflow/accessibility states; confirm tests verify real behavior (including failure paths) and the diff stays within task scope.