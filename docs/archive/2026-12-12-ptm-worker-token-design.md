# Worker token: a real boundary for worker mode (PTM-335)

## Intent
Worker mode (`/mcp?worker=KEY`, PTM-255) only narrows what a model sees; the same token opens
the full server. A worker should hold a credential that can do nothing beyond its one task's
`ptm_task` and `ptm_finish`.

**Approved by the user, 2026-12-12 (PTM-487, option A).**

## Scope
- **Goal:** a scoped worker token, accepted only by the worker profile of its task.
- **Non-goal:** confining T3 workers. They run with the machine's normal ptm MCP entry and an
  open shell, so they can read the user's full token from `~/.claude.json` or
  `~/.config/ptm/token`, and t3 v0.1.15 has no per-thread MCP config or env. They stay covered
  by the server-side dispatch guards (PTM-409, PTM-424, PTM-452) until T3 supports it.
- **Non-goal:** openai_compat workers never reach the server (ptm-link runs their tools,
  confined by PTM-418), so they need no token.
- **Anti-goal:** a worker token that reaches any REST route, the full MCP server, another
  task, or another agent name.

## Approaches
- **A. Scoped row in `api_tokens` (chosen).** Same hashing, expiry, revocation and listing as
  user tokens; one place to authenticate. Costs a migration.
- **B. Signed self-contained token (HMAC over task/run/expiry).** No migration, but needs a
  server secret and cannot be revoked one by one.
- **C. Server-side guards only.** Already done in part (PTM-452); never a boundary, since it
  trusts the caller's own `agent` argument.

## Design
- **Storage.** `api_tokens` gains nullable `worker_task_id` (FK tasks, cascade delete),
  `worker_run_id` (FK dispatch_runs) and `worker_agent`. A row with `worker_task_id` is a
  worker token. Plaintext form `ptm_w_<64 hex>`, so link setup's token scan
  (`ptm_[0-9a-f]{64}`) never picks one up as a user token.
- **Authenticate** returns the user and, for a worker token, its scope (task key, run id,
  agent). It also refuses a worker token whose task is done/cancelled, or whose run is no
  longer active. That is the automatic revoke at run end, checked at use time with no hooks
  to miss.
- **Enforcement in `guard`.** Every route refuses a scoped principal with 403
  (`ACCESS_DENIED`) except the `/mcp` routes. `serveMCP` then requires `?worker=` to name the
  token's task (case-insensitive) and takes the agent name from the token: a different
  `?agent=` is a 403, a missing one uses the token's. The full MCP server is never served to a
  worker token.
- **Lifetime.** Default 24h, at most 7d. Revoked like any token.
- **Minting** (the user, for a hand-set-up worker): `POST /v1/users/{user}/tokens` gains
  `worker_task` and optional `agent`; CLI `ptm token create --worker KEY [--agent NAME]`; MCP
  `ptm_team {action: "worker_token", task, name?}` (pinned note #18: users have only MCP), whose
  reply carries the token once, the `/mcp?worker=` URL and the agent name. The task must exist
  and be a leaf the user owns. A worker token can never mint one, since it reaches none of
  these routes.
- **Listing.** `APIToken` gains `worker_task` and `worker_agent`, so the token list shows them.
- **Dispatcher minting.** The store call takes an optional run id. No adapter connects to
  worker mode today, so the orchestrator does not mint yet; a follow-up task wires it in for
  the first adapter that does.

## Tests (temp databases)
Worker token refused on a REST route, on `/mcp` with no `worker`, on another task's worker
URL, and with another `?agent=`; it works for `ptm_task` and `ptm_finish`; it fails after
revoke, expiry, the task closing, and its run ending; it appears in the token list; link
setup's scan ignores it; a worker token cannot mint one. `make vet && make test` pass.
`docs/AGENT_GUIDE.md` and `README.md` describe it.

## Left to the builder
File layout, error wording, migration number.
