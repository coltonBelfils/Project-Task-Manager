-- PTM-329: which ladder slot a task attempt ran in, so PTM-320 can attribute outcomes to
-- (provider, model, effort, band). A dispatched run stamps its band and id (and its effort, if
-- the attempt has none) on the attempt its pre-claimed agent opened. Hand-run attempts leave
-- band and dispatch_run_id NULL. effort already exists (migration 018).
ALTER TABLE task_attempts ADD COLUMN band INTEGER CHECK (band IS NULL OR band BETWEEN 0 AND 9);
ALTER TABLE task_attempts ADD COLUMN dispatch_run_id INTEGER REFERENCES dispatch_runs(id) ON DELETE SET NULL;
CREATE INDEX idx_task_attempts_dispatch_run ON task_attempts(dispatch_run_id);
