-- Active dispatch (PTM-257, spec docs/superpowers/specs/2026-12-10-ptm-dispatch-design.md §5.3).
-- Every table is scoped by owner_id: one user can never see, enqueue to or cancel another's.

-- Per-project autonomy boundaries, guardrails and adapter choice. A missing row means defaults
-- (mode 'manual': nothing runs unless the user starts it).
CREATE TABLE dispatch_settings (
  project_id            INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
  owner_id              INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  mode                  TEXT NOT NULL DEFAULT 'manual' CHECK (mode IN ('manual', 'supervised', 'auto')),
  preferred_adapter     TEXT NOT NULL DEFAULT 't3',
  dispatch_paused       INTEGER NOT NULL DEFAULT 0 CHECK (dispatch_paused IN (0, 1)),
  max_parallel_runs     INTEGER NOT NULL DEFAULT 5 CHECK (max_parallel_runs >= 1),
  soft_parallel_runs    INTEGER NOT NULL DEFAULT 3 CHECK (soft_parallel_runs >= 1),
  max_verify_retries    INTEGER NOT NULL DEFAULT 2 CHECK (max_verify_retries >= 0),
  max_escalations       INTEGER NOT NULL DEFAULT 1 CHECK (max_escalations >= 0),
  max_failovers         INTEGER NOT NULL DEFAULT 2 CHECK (max_failovers >= 0),
  autonomy_policy_json  TEXT NOT NULL DEFAULT '{}',
  daily_budget_usd      REAL NOT NULL DEFAULT 0 CHECK (daily_budget_usd >= 0), -- 0: no budget cap
  updated_at            TEXT NOT NULL
);
CREATE INDEX idx_dispatch_settings_owner ON dispatch_settings(owner_id);

-- Declarative registry mapping logical tiers to concrete provider/model slugs. project_id NULL
-- is the user's global default. source 'default' rows are seeded by ptm; deleting one disables
-- it so the seed does not bring it back.
CREATE TABLE model_profiles (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  owner_id          INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  project_id        INTEGER REFERENCES projects(id) ON DELETE CASCADE,
  tier              TEXT NOT NULL CHECK (tier IN ('fast', 'standard', 'strong')),
  provider          TEXT NOT NULL,
  model_slug        TEXT NOT NULL,
  options_json      TEXT NOT NULL DEFAULT '{}',
  locality          TEXT NOT NULL DEFAULT 'cloud' CHECK (locality IN ('cloud', 'local')),
  priority          INTEGER NOT NULL DEFAULT 100, -- lower runs first
  cost_weight       REAL NOT NULL DEFAULT 1 CHECK (cost_weight >= 0),
  capabilities_json TEXT NOT NULL DEFAULT '{}',
  machine_filter    TEXT NOT NULL DEFAULT '',
  enabled           INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
  source            TEXT NOT NULL DEFAULT 'user' CHECK (source IN ('user', 'default')),
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);
CREATE UNIQUE INDEX ux_model_profiles_slot ON model_profiles(owner_id, COALESCE(project_id, 0), tier, provider, model_slug);
CREATE INDEX idx_model_profiles_tier ON model_profiles(owner_id, tier, enabled);

-- Provider cooldowns fed by rate-limit hooks and runner errors. scope is 'global' or a machine.
CREATE TABLE provider_health (
  owner_id             INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  provider             TEXT NOT NULL,
  scope                TEXT NOT NULL DEFAULT 'global',
  state                TEXT NOT NULL DEFAULT 'healthy' CHECK (state IN ('healthy', 'rate_limited', 'degraded')),
  status_note          TEXT NOT NULL DEFAULT '',
  cooldown_until       TEXT NOT NULL DEFAULT '',
  consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
  updated_at           TEXT NOT NULL,
  PRIMARY KEY (owner_id, provider, scope)
) WITHOUT ROWID;

-- What each ptm-link machine can run, reported on connect and by periodic probes.
CREATE TABLE machine_capabilities (
  owner_id          INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  machine           TEXT NOT NULL,
  os                TEXT NOT NULL DEFAULT '',
  arch              TEXT NOT NULL DEFAULT '',
  adapters_json     TEXT NOT NULL DEFAULT '[]',
  providers_json    TEXT NOT NULL DEFAULT '[]',
  repos_json        TEXT NOT NULL DEFAULT '[]',
  max_concurrency   INTEGER NOT NULL DEFAULT 1 CHECK (max_concurrency >= 0),
  dispatch_enabled  INTEGER NOT NULL DEFAULT 0 CHECK (dispatch_enabled IN (0, 1)),
  updated_at        TEXT NOT NULL,
  PRIMARY KEY (owner_id, machine)
) WITHOUT ROWID;

-- Durable lifecycle of every dispatched attempt.
CREATE TABLE dispatch_runs (
  id                    INTEGER PRIMARY KEY AUTOINCREMENT,
  owner_id              INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  project_id            INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  task_id               INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  parent_run_id         INTEGER REFERENCES dispatch_runs(id) ON DELETE SET NULL,
  failover_from_run_id  INTEGER REFERENCES dispatch_runs(id) ON DELETE SET NULL,
  attempt_num           INTEGER NOT NULL DEFAULT 1 CHECK (attempt_num >= 1),
  execution_mode        TEXT NOT NULL DEFAULT 'single_agent' CHECK (execution_mode IN ('script', 'single_agent', 'multi_agent')),
  machine               TEXT NOT NULL DEFAULT '',
  adapter               TEXT NOT NULL DEFAULT '',
  provider              TEXT NOT NULL DEFAULT '',
  model                 TEXT NOT NULL DEFAULT '',
  model_tier            TEXT NOT NULL DEFAULT 'standard' CHECK (model_tier IN ('zero', 'fast', 'standard', 'strong')),
  options_json          TEXT NOT NULL DEFAULT '{}',
  parent_branch         TEXT NOT NULL DEFAULT '',
  task_branch           TEXT NOT NULL DEFAULT '',
  worktree_path         TEXT NOT NULL DEFAULT '',
  thread_id             TEXT NOT NULL DEFAULT '',
  thread_url            TEXT NOT NULL DEFAULT '',
  agent_name            TEXT NOT NULL DEFAULT '',
  state                 TEXT NOT NULL DEFAULT 'queued' CHECK (state IN (
                          'queued', 'awaiting_approval', 'launching', 'running', 'verifying', 'merging',
                          'resolving_conflict', 'escalating', 'failing_over', 'paused_rate_limit',
                          'cancelling', 'orphaned', 'succeeded', 'failed', 'cancelled')),
  risk_level            TEXT NOT NULL DEFAULT 'R1' CHECK (risk_level IN ('R0', 'R1', 'R2', 'R3')),
  approval_task_id      INTEGER REFERENCES tasks(id) ON DELETE SET NULL,
  verify_attempts       INTEGER NOT NULL DEFAULT 0 CHECK (verify_attempts >= 0),
  status_note           TEXT NOT NULL DEFAULT '',
  summary               TEXT NOT NULL DEFAULT '',
  error_code            TEXT NOT NULL DEFAULT '',
  created_at            TEXT NOT NULL,
  updated_at            TEXT NOT NULL,
  started_at            TEXT NOT NULL DEFAULT '',
  finished_at           TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_dispatch_runs_project ON dispatch_runs(owner_id, project_id, created_at);
CREATE INDEX idx_dispatch_runs_task ON dispatch_runs(task_id, attempt_num);
CREATE INDEX idx_dispatch_runs_active ON dispatch_runs(owner_id, state)
  WHERE state NOT IN ('succeeded', 'failed', 'cancelled');

-- Cross-process queue of commands for ptm-link (git ops PTM-272, verify PTM-250, dispatch).
CREATE TABLE link_commands (
  id             TEXT PRIMARY KEY,
  owner_id       INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  machine        TEXT NOT NULL,
  run_id         INTEGER REFERENCES dispatch_runs(id) ON DELETE SET NULL,
  project_key    TEXT NOT NULL DEFAULT '',
  task_key       TEXT NOT NULL DEFAULT '',
  kind           TEXT NOT NULL,
  payload_json   TEXT NOT NULL DEFAULT '{}',
  timeout_sec    INTEGER NOT NULL DEFAULT 0 CHECK (timeout_sec >= 0),
  status         TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'dispatched', 'succeeded', 'failed', 'timed_out', 'cancelled')),
  result_json    TEXT NOT NULL DEFAULT '',
  error          TEXT NOT NULL DEFAULT '',
  duration_ms    INTEGER NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
  created_at     TEXT NOT NULL,
  dispatched_at  TEXT NOT NULL DEFAULT '',
  finished_at    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_link_commands_pending ON link_commands(owner_id, machine, status, created_at)
  WHERE status IN ('queued', 'dispatched');
CREATE INDEX idx_link_commands_run ON link_commands(run_id);
