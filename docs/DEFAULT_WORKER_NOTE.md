Deliver root-cause, well-tested code strictly within this task's `file_refs`:

- Fix root causes, not symptoms; never layer a workaround over a broken assumption.
- **Surgical diffs:** touch only what the task needs inside `file_refs`—no drive-by refactors or unrelated reformatting.
- Preserve invariants, types, linters, and test assertions—never suppress checks or weaken tests to get green.
- Cover error and edge paths with real tests and verify with observed command output before finishing.
- **3-strike stop:** if 2–3 fix hypotheses fail, or a clean fix requires editing outside `file_refs` or exposes a deeper architectural flaw, stop looping and escalate with your diagnosis and failure evidence instead of shipping a hack.