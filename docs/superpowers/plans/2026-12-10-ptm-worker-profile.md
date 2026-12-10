# Worker Profile Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A worker mode of the MCP server that gives a small model one task packet and two tools.

**Architecture:** `mcp.Options` gains a worker task key. `NewServer` then registers only `ptm_task` and `ptm_finish`. The packet is a pure function over `model.ContextDossier`, built on `shapeCompactContext`.

**Tech Stack:** Go, existing `internal/mcp`, `internal/store`, SQLite temp databases in tests.

**Spec:** `docs/superpowers/specs/2026-12-10-ptm-worker-profile-design.md`

## Global Constraints
- Worker instructions plus the `tools/list` JSON stay under 2048 bytes.
- `evidence` is kept to 4096 bytes and passed through `store.Redact`.
- Tests use `t.TempDir()` databases only. `make vet && make test` pass.
- The full (non-worker) server behaves exactly as before.

## Review Focus
- A dispatched run whose verify failed: the same worker reports `done` again, and the second report is accepted.
- A task another agent holds: `ptm_task` refuses and changes nothing.
- `ptm_task` called twice by the same worker: returns the packet both times.
- A full-server tool name or hidden alias sent to a worker connection: refused.
- A mistyped `?worker=` key: error on `initialize`, never the full server.

---

### Task 1: Packet builder

**Files:** Create `internal/mcp/worker_packet.go`, `internal/mcp/worker_packet_test.go`.

**Interfaces:** Produces `func WorkerPacket(d model.ContextDossier) string` (Markdown; the dispatcher's launch prompt).

- [ ] `TestWorkerPacket`: the packet contains the key, title, description, acceptance criteria, file refs, verify commands, file-scope policy, a prerequisite resolution, the body of a file-matching note (pinned or not), the last comment, and `ptm_finish`. It does not contain ancestor or unblocks titles, a non-matching note's title or body, or a pinned non-matching note.
- [ ] Run `go test ./internal/mcp -run TestWorkerPacket`: FAIL (undefined).
- [ ] Implement over `shapeCompactContext(d, true, noteSeer{})` (or its zero-seer equivalent), skipping `Ancestors`, `Unblocks`, `References`, `NoteTitles`, `StaleWhen`, `MakesStale`.
- [ ] Run the test: PASS. Commit.

### Task 2: Worker profile and its two tools

**Files:** Create `internal/mcp/worker.go`, `internal/mcp/worker_test.go`. Modify `internal/mcp/server.go` (`Options`, `NewServer`, `instructions`, `initialize`, resources and prompts).

**Interfaces:** Consumes `WorkerPacket`. Produces `Options.WorkerTask string`, `Options.WorkerAgent string`.

- `ptm_task {}` calls `store.StartTask` (not when this agent already holds it) and returns the packet as plain text.
- `ptm_finish {outcome: "done"|"escalate", report, file_refs?, evidence?}`. Open run means `store.ListDispatchRuns{TaskKey, ActiveOnly: true}` is non-empty.
  - done + run: comment only.
  - done, no run: the existing `ptm_done` handler with `resolution = report`, `file_refs`.
  - escalate: comment (report + evidence), `RecordTaskTelemetry{Escalated: true, EscalationReason: report}`; without a run, then `ReleaseTask`.
  - Refused with `CONFLICT` unless the task is `in_progress` and claimed by this agent.
- With `WorkerAgent` set, the context carries `store.WithAgent` and unread messages still attach.

- [ ] Tests: `TestWorkerToolsList` (exactly the two names; instructions + list < 2048 bytes; `ptm_next`, `ptm_start`, `ptm_context` give `unknown tool`; resources and prompts empty), `TestWorkerUnknownTask` (`initialize` returns a JSON-RPC error), `TestWorkerTask` (claims; second call succeeds; another agent's task refused and unchanged), `TestWorkerFinish` (the four table cases; `done` twice with a run accepted; twice without a run refused; 10 000-byte evidence stored at most 4096 and redacted).
- [ ] Run `go test ./internal/mcp -run TestWorker`: FAIL.
- [ ] Implement. `NewServer` calls `s.registerWorkerTools()` instead of `registerTools()` when `WorkerTask` is set; `ptm_done` is reached through an internal full server on the same store, so no second implementation of completion.
- [ ] Run the tests: PASS. Commit.

### Task 3: Selection over stdio and HTTP, docs

**Files:** Modify `internal/cli/mcp.go`, `internal/remote/remote.go`, `docs/AGENT_GUIDE.md`, `README.md`. Test in `internal/remote`.

- stdio: flag `--worker KEY`; agent from `$PTM_WORKER_AGENT`, else an explicitly passed `--actor-name`. `--worker` with `--http` is a validation error.
- HTTP: `r.URL.Query()` keys `worker` and `agent` set `WorkerTask` and `WorkerAgent`.

- [ ] Test: an authenticated `POST /mcp?worker=KEY&agent=cedar` lists the two tools; without the query, the full list.
- [ ] Run it: FAIL. Implement. Run it: PASS.
- [ ] Add a "Worker mode" section to both docs, saying it is not a security boundary.
- [ ] `make vet && make test`: all pass. Commit.
