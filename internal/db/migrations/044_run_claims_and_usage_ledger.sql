-- PTM-864: a dispatch run is linked to its agent by id, and model_usage is the one ledger of
-- tokens. dispatch_run_id ties usage to the run it was spent on. reported = 1 marks the part of an
-- attempt's total that somebody stated (ptm_done telemetry, a hook payload) and that no record of
-- the agent's model calls covers; an attempt has at most one such row.
ALTER TABLE dispatch_runs ADD COLUMN agent_id INTEGER REFERENCES agents(id) ON DELETE SET NULL;
CREATE INDEX idx_dispatch_runs_agent ON dispatch_runs(agent_id);
ALTER TABLE model_usage ADD COLUMN dispatch_run_id INTEGER REFERENCES dispatch_runs(id) ON DELETE SET NULL;
ALTER TABLE model_usage ADD COLUMN reported INTEGER NOT NULL DEFAULT 0 CHECK (reported IN (0, 1));
CREATE INDEX idx_model_usage_dispatch_run ON model_usage(dispatch_run_id);
CREATE UNIQUE INDEX ux_model_usage_reported ON model_usage(attempt_id) WHERE reported = 1;

-- Runs that are open now: their agent is the live one of that name.
UPDATE dispatch_runs SET agent_id = (SELECT a.id FROM agents a
        WHERE a.owner_id = dispatch_runs.owner_id AND a.left_at IS NULL AND LOWER(a.name) = LOWER(dispatch_runs.agent_name))
 WHERE agent_name != '' AND state NOT IN ('succeeded', 'failed', 'cancelled');

UPDATE model_usage SET dispatch_run_id = (SELECT ta.dispatch_run_id FROM task_attempts ta WHERE ta.id = model_usage.attempt_id)
 WHERE attempt_id IS NOT NULL;

-- Attempts whose tokens were only stated get their row. Usage from before attempts were linked
-- (migration 019) already counts its task's tokens, so those tasks are left alone.
INSERT INTO model_usage(project_id, task_id, agent_name, day, provider, model, effort,
        input_tokens, output_tokens, cached_tokens, cache_write_tokens, attempt_id, dispatch_run_id, reported, updated_at)
SELECT ta.project_id, ta.task_id, ta.agent_name, substr(COALESCE(ta.ended_at, ta.started_at), 1, 10), ta.provider, ta.model, ta.effort,
        ta.input_tokens, ta.output_tokens, ta.cached_tokens, ta.cache_write_tokens, ta.id, ta.dispatch_run_id, 1, ta.updated_at
  FROM task_attempts ta
 WHERE ta.input_tokens + ta.output_tokens + ta.cached_tokens + ta.cache_write_tokens > 0
   AND NOT EXISTS (SELECT 1 FROM model_usage u WHERE u.attempt_id = ta.id)
   AND NOT EXISTS (SELECT 1 FROM model_usage u WHERE u.task_id = ta.task_id AND u.attempt_id IS NULL);
