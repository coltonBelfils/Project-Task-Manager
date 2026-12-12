# Worker Token Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A scoped `ptm_w_` token that opens only `/mcp?worker=<its task>` as its own agent.

**Architecture:** Worker tokens are rows in `api_tokens` with a task, optional run and agent.
`Accounts.Authenticate` refuses them (fail closed for any caller that doesn't know about scope).
The remote `guard` uses `AuthenticateScoped` and lets a scoped principal through only on `/mcp`,
where `serveMCP` pins the worker task and agent from the token.

**Tech Stack:** Go, SQLite (embedded migrations in `internal/db/migrations`), MCP over HTTP.

**Spec:** `docs/superpowers/specs/2026-12-12-ptm-worker-token-design.md`

## Global Constraints
- Plaintext prefix `ptm_w_` + 64 hex chars; stored as SHA-256 like user tokens.
- Default TTL 24h; a TTL above 7d is a VALIDATION error.
- Refusals of a valid worker token on a route it may not use: HTTP 403, code `ACCESS_DENIED`.
- Default agent name `worker-<lowercased task key>` (same as worker mode today).
- Tests use `t.TempDir()` databases only. `make vet && make test` before done.
- Take the next free migration number at merge time (onyx's PTM-488 may add one too).

## Review Focus
- A worker token sent to a REST route under `/v1/...` → 403, never served (Task 2 test).
- `?worker=ptm-12` (lower case) for token task `PTM-12` → allowed (Task 2 test).
- Task deleted while a token exists → token row goes (FK cascade) and auth fails (Task 1 test).
- A user token (`ptm_…`) still works everywhere, including full `/mcp` (Task 2 test).
- `ptm-link setup` token scan never returns a worker token (Task 1 test on `link.TokenCandidates`).

---

### Task 1: Worker tokens in the store

**Files:**
- Create: `internal/db/migrations/032_worker_tokens.sql`
- Create: `internal/store/worker_token.go`, `internal/store/worker_token_test.go`
- Modify: `internal/store/accounts.go` (Authenticate, tokenColumns/scanToken), `internal/model/accounts.go`
- Test: `internal/link/setup_test.go` (scan ignores `ptm_w_`)

**Interfaces:**
- Produces:
  - `const WorkerTokenPrefix = "ptm_w_"`
  - `type WorkerScope struct { TaskID int64; TaskKey string; RunID int64; Agent string }`
  - `type WorkerTokenInput struct { TaskKey, Agent, Name string; RunID int64; TTL time.Duration }`
  - `func (a *Accounts) CreateWorkerToken(ctx context.Context, actor model.User, in WorkerTokenInput) (model.NewAPIToken, error)`
  - `func (a *Accounts) AuthenticateScoped(ctx context.Context, token string) (model.User, *WorkerScope, error)` (scope nil for a user token)
  - `model.APIToken` gains `WorkerTask string \`json:"worker_task,omitempty"\`` and `WorkerAgent string \`json:"worker_agent,omitempty"\``

- [ ] **Step 1: Migration.** `ALTER TABLE api_tokens ADD COLUMN worker_task_id INTEGER REFERENCES tasks(id) ON DELETE CASCADE;` plus `worker_run_id INTEGER REFERENCES dispatch_runs(id) ON DELETE CASCADE`, `worker_agent TEXT NOT NULL DEFAULT ''`, and an index on `worker_task_id`. Header comment citing PTM-335.
- [ ] **Step 2: Failing tests** in `worker_token_test.go`:
  - `TestWorkerTokenScope`: create for the actor's leaf task → token starts `ptm_w_`, `AuthenticateScoped` returns the user and scope `{TaskKey: "<key>", Agent: "worker-<key lower>"}`; `Authenticate` on it → UNAUTHORIZED.
  - `TestWorkerTokenRefusals`: TTL 8×24h → VALIDATION; another user's task → NOT_FOUND; a parent task, a done task → VALIDATION.
  - `TestWorkerTokenDies`: auth fails (UNAUTHORIZED) after `RevokeToken`, after expiry (fake `now`), after the task is completed, after the task is deleted, and, for a run-bound token, after the run's state becomes `succeeded`.
  - `TestWorkerTokenListed`: `ListTokens` shows `WorkerTask` and `WorkerAgent`; user tokens leave them empty.
  - In `internal/link/setup_test.go`, `TestTokenCandidatesSkipWorkerTokens`: a `.claude.json` naming the host and holding a `ptm_w_` token yields no candidate for it.
- [ ] **Step 3: Run** `go test ./internal/store -run WorkerToken ./internal/link -run TokenCandidates` → FAIL (undefined).
- [ ] **Step 4: Implement.** `CreateWorkerToken` looks up the task by key with `owner_id = actor.ID` (leaf, status not done/cancelled), defaults Agent and TTL, rejects TTL > 7d, inserts with the three columns; generate with `WorkerTokenPrefix` and the same 32 random bytes. `AuthenticateScoped` = today's Authenticate body plus a join to `tasks` (and `dispatch_runs` when `worker_run_id` is set) that refuses closed tasks and runs in `succeeded`/`failed`/`cancelled`. `Authenticate` calls it and returns UNAUTHORIZED when scope != nil. The link scan's regexp already requires hex right after `ptm_`; keep the test as a guard.
- [ ] **Step 5: Run** the tests → PASS; `go test ./internal/store ./internal/link` → PASS.
- [ ] **Step 6: Commit** via `ptm_team {action: "git_commit"}`.

### Task 2: Enforce the scope on the remote server

**Files:**
- Modify: `internal/remote/remote.go` (`guard`, `authenticate`, `serveMCP`, route registration for `/mcp`)
- Test: `internal/remote/worker_token_test.go`

**Interfaces:**
- Consumes: `AuthenticateScoped`, `WorkerScope`, `CreateWorkerToken` (Task 1).
- Produces: `func workerScope(ctx context.Context) *store.WorkerScope` (nil for user principals).

- [ ] **Step 1: Failing tests** `TestWorkerTokenBoundary` (httptest server, temp DB, a user, a leaf task, its worker token):
  - `GET /v1/projects` with it → 403 `ACCESS_DENIED`.
  - `POST /mcp` `initialize` with no `worker` → 403; `?worker=<other task>` → 403; `?worker=<key>&agent=other` → 403.
  - `?worker=<key lower case>` → `tools/list` returns exactly `ptm_task`, `ptm_finish`; `ptm_task` claims the task as `worker-<key>`; `ptm_finish {outcome: "done", report}` completes it.
  - The user's normal token on `/mcp` with no `worker` still lists `ptm_next`.
- [ ] **Step 2: Run** `go test ./internal/remote -run WorkerTokenBoundary` → FAIL.
- [ ] **Step 3: Implement.** `guard` gains an `allowWorker bool` parameter (only the `/mcp` route passes true), calls `AuthenticateScoped`, stores the scope in the context under a new key, and with a scope and `!allowWorker` writes 403 `ACCESS_DENIED` "worker tokens can only open their task's worker profile". `serveMCP`: with a scope, require `strings.EqualFold(?worker, scope.TaskKey)` and `?agent` empty or equal to `scope.Agent` (else 403), then set `opts.WorkerTask = scope.TaskKey`, `opts.WorkerAgent = scope.Agent`.
- [ ] **Step 4: Run** `go test ./internal/remote` → PASS.
- [ ] **Step 5: Commit.**

### Task 3: Minting surfaces and docs

**Files:**
- Modify: `internal/remote/accounts_api.go`, `internal/accounts/accounts.go` (+ `client.go`), `internal/cli/accounts.go`
- Modify: `internal/mcp/team.go`, `internal/mcp/server.go` (Options), `internal/remote/remote.go` (wire Options)
- Modify: `docs/AGENT_GUIDE.md`, `README.md`, and the PTM-255 spec's "not a security boundary" line + `worker.go` comment
- Test: `internal/remote/worker_token_test.go`, `internal/mcp/team_test.go`, `internal/cli` token test

**Interfaces:**
- Consumes: `CreateWorkerToken`, `WorkerTokenInput` (Task 1); `workerScope` (Task 2).
- Produces:
  - `CreateTokenRequest` gains `WorkerTask string \`json:"worker_task,omitempty"\`` and `Agent string \`json:"agent,omitempty"\``.
  - `mcp.Options.WorkerTokens func(ctx context.Context, in store.WorkerTokenInput) (model.NewAPIToken, error)` and `mcp.Options.PublicURL string`.

- [ ] **Step 1: Failing tests.**
  - Remote: `POST /v1/users/me/tokens {"worker_task": key}` → 201 with a `ptm_w_` token and `worker_task`; the same call made *with* a worker token → 403.
  - MCP: `ptm_team {action: "worker_token", task}` returns `{token, agent, expires_at, mcp_url}` where `mcp_url` ends `/mcp?worker=<KEY>&agent=<agent>`; with `WorkerTokens` nil (stdio) → VALIDATION "worker tokens need the ptm server".
  - CLI: `ptm token create --worker KEY` prints the token and the worker URL.
- [ ] **Step 2: Run** them → FAIL.
- [ ] **Step 3: Implement.** REST: when `worker_task` is set, call `CreateWorkerToken` (TTL parsed as today). CLI: `--worker` and `--agent` flags on `token create`. MCP: new `worker_token` action in the ptm_team switch, params `task`, `name`; remote sets `Options.WorkerTokens` to call `a.accounts.CreateWorkerToken(ctx, user, in)` and `Options.PublicURL` to `publicURL(r)`. Add `worker_token` to the ptm_team action enum and description.
- [ ] **Step 4: Docs.** AGENT_GUIDE.md and README.md worker-mode sections: how to mint one, what it can and can't open, that T3 workers are not covered (why). Update the "not a security boundary" sentences.
- [ ] **Step 5: Run** `make vet && make test` → PASS.
- [ ] **Step 6: Commit, then `git_merge`.**

### After the plan
- File a ptm follow-up: "Dispatcher mints a run-bound worker token for adapters that connect to worker mode" (ref PTM-335), since no adapter connects today.
