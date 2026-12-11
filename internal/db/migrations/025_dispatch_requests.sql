-- PTM-396: what the user asked dispatch to do, from the web UI or the CLI. ptm serve and the
-- MCP server are separate processes, and only the MCP server runs ptm-link commands, so the
-- web API records a request here and the MCP server carries it out (spec §2, §5.8).
-- action: dispatch (start a task), cancel, retry or redirect (a run).
-- state: pending -> working -> done | failed. result_run_id is the run the request made or
-- acted on; error says why it failed.
CREATE TABLE dispatch_requests (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  owner_id       INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  project_id     INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  task_id        INTEGER REFERENCES tasks(id) ON DELETE CASCADE,
  run_id         INTEGER REFERENCES dispatch_runs(id) ON DELETE SET NULL,
  action         TEXT NOT NULL CHECK (action IN ('dispatch', 'cancel', 'retry', 'redirect')),
  payload_json   TEXT NOT NULL DEFAULT '{}',
  state          TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'working', 'done', 'failed')),
  result_run_id  INTEGER REFERENCES dispatch_runs(id) ON DELETE SET NULL,
  error          TEXT NOT NULL DEFAULT '',
  requested_by   TEXT NOT NULL DEFAULT '',
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL
);
CREATE INDEX idx_dispatch_requests_project ON dispatch_requests(owner_id, project_id, id);
CREATE INDEX idx_dispatch_requests_pending ON dispatch_requests(owner_id, state)
  WHERE state IN ('pending', 'working');
