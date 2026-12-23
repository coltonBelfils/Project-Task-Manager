-- PTM-981: one row of settings per project, where team_settings and dispatch_settings had one
-- each. dispatch_settings.owner_id only repeated projects.owner_id, which cannot change.
CREATE TABLE project_settings (
  project_id                INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,

  -- How the project's agents work together.
  wake_paused               INTEGER NOT NULL DEFAULT 0 CHECK (wake_paused IN (0, 1)),
  git_flow                  INTEGER NOT NULL DEFAULT 1 CHECK (git_flow IN (0, 1)),
  merge_strategy            TEXT NOT NULL DEFAULT 'direct' CHECK (merge_strategy IN ('direct', 'pr')),

  -- What dispatch may do. While dispatch_updated_at is '' nobody has set these, and the defaults
  -- in model.DefaultDispatchSettings apply instead of the columns.
  mode                      TEXT NOT NULL DEFAULT 'manual' CHECK (mode IN ('manual', 'supervised', 'auto')),
  preferred_adapter         TEXT NOT NULL DEFAULT 't3',
  dispatch_paused           INTEGER NOT NULL DEFAULT 0 CHECK (dispatch_paused IN (0, 1)),
  max_parallel_runs         INTEGER NOT NULL DEFAULT 5 CHECK (max_parallel_runs >= 1),
  soft_parallel_runs        INTEGER NOT NULL DEFAULT 3 CHECK (soft_parallel_runs >= 1),
  max_verify_retries        INTEGER NOT NULL DEFAULT 2 CHECK (max_verify_retries >= 0),
  max_escalations           INTEGER NOT NULL DEFAULT 1 CHECK (max_escalations >= 0),
  max_failovers             INTEGER NOT NULL DEFAULT 5 CHECK (max_failovers >= 0),
  autonomy_policy_json      TEXT NOT NULL DEFAULT '{}',
  daily_budget_usd          REAL NOT NULL DEFAULT 0 CHECK (daily_budget_usd >= 0), -- 0: no budget cap
  approve_from_expense      INTEGER NOT NULL DEFAULT 5 CHECK (approve_from_expense BETWEEN 1 AND 6), -- 6: never
  consult_band              INTEGER NOT NULL DEFAULT 6 CHECK (consult_band BETWEEN 1 AND 9),
  review_band_offset        INTEGER NOT NULL DEFAULT 2 CHECK (review_band_offset BETWEEN 0 AND 8),
  allow_training_free_tiers INTEGER NOT NULL DEFAULT 1 CHECK (allow_training_free_tiers IN (0, 1)),
  start_band_target         REAL NOT NULL DEFAULT 0.5 CHECK (start_band_target > 0 AND start_band_target <= 1),
  explore_rate              REAL NOT NULL DEFAULT 0.1 CHECK (explore_rate >= 0 AND explore_rate <= 0.5),
  explore_daily_cap         INTEGER NOT NULL DEFAULT 3 CHECK (explore_daily_cap BETWEEN 0 AND 100),
  dispatch_updated_at       TEXT NOT NULL DEFAULT ''
);

INSERT INTO project_settings(project_id, wake_paused, git_flow, merge_strategy)
SELECT project_id, wake_paused != 0, git_flow != 0, merge_strategy FROM team_settings;

INSERT INTO project_settings(project_id, mode, preferred_adapter, dispatch_paused, max_parallel_runs, soft_parallel_runs,
  max_verify_retries, max_escalations, max_failovers, autonomy_policy_json, daily_budget_usd, approve_from_expense,
  consult_band, review_band_offset, allow_training_free_tiers, start_band_target, explore_rate, explore_daily_cap, dispatch_updated_at)
SELECT project_id, mode, preferred_adapter, dispatch_paused, max_parallel_runs, soft_parallel_runs,
  max_verify_retries, max_escalations, max_failovers, autonomy_policy_json, daily_budget_usd, approve_from_expense,
  consult_band, review_band_offset, allow_training_free_tiers, start_band_target, explore_rate, explore_daily_cap, updated_at
FROM dispatch_settings WHERE true
ON CONFLICT(project_id) DO UPDATE SET mode = excluded.mode, preferred_adapter = excluded.preferred_adapter,
  dispatch_paused = excluded.dispatch_paused, max_parallel_runs = excluded.max_parallel_runs,
  soft_parallel_runs = excluded.soft_parallel_runs, max_verify_retries = excluded.max_verify_retries,
  max_escalations = excluded.max_escalations, max_failovers = excluded.max_failovers,
  autonomy_policy_json = excluded.autonomy_policy_json, daily_budget_usd = excluded.daily_budget_usd,
  approve_from_expense = excluded.approve_from_expense, consult_band = excluded.consult_band,
  review_band_offset = excluded.review_band_offset, allow_training_free_tiers = excluded.allow_training_free_tiers,
  start_band_target = excluded.start_band_target, explore_rate = excluded.explore_rate,
  explore_daily_cap = excluded.explore_daily_cap, dispatch_updated_at = excluded.dispatch_updated_at;

DROP TABLE team_settings;
DROP TABLE dispatch_settings;
