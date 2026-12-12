-- PTM-335: worker tokens. A row with worker_task_id is a token scoped to one task's worker
-- profile (/mcp?worker=<task>), acting as worker_agent and, when worker_run_id is set, only
-- while that dispatch run is active. It stops working when its task is closed or deleted.
ALTER TABLE api_tokens ADD COLUMN worker_task_id INTEGER REFERENCES tasks(id) ON DELETE CASCADE;
ALTER TABLE api_tokens ADD COLUMN worker_run_id INTEGER REFERENCES dispatch_runs(id) ON DELETE CASCADE;
ALTER TABLE api_tokens ADD COLUMN worker_agent TEXT NOT NULL DEFAULT '';
CREATE INDEX ix_api_tokens_worker_task ON api_tokens(worker_task_id) WHERE worker_task_id IS NOT NULL;
