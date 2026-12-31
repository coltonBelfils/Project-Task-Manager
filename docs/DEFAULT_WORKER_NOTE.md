Deliver root-cause, well-tested code strictly within this task's `file_refs`:

- Fix root causes, not symptoms; never layer a workaround over a broken assumption.
- Preserve invariants, types, linters, and test assertions—never suppress checks or weaken tests to get green.
- Cover error and edge paths with real tests and verify with observed command output before finishing.
- If a clean, durable fix requires editing outside `file_refs` or exposes a deeper architectural flaw, escalate with your diagnosis instead of shipping a hack or silently expanding scope.
