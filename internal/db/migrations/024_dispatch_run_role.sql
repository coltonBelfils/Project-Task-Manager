-- PTM-363: what each dispatch run is for, so the orchestrator (PTM-297) can count escalation
-- moves and failovers per task and PTM-320 can compare lateral with vertical moves.
-- role: worker (does the task) or consult (bounded, read-only failure diagnosis).
-- move: how the run relates to its parent run ('' = a first attempt).
ALTER TABLE dispatch_runs ADD COLUMN role TEXT NOT NULL DEFAULT 'worker' CHECK (role IN ('worker', 'consult'));
ALTER TABLE dispatch_runs ADD COLUMN move TEXT NOT NULL DEFAULT '' CHECK (move IN (
  '', 'triage_retry', 'plan_retry', 'jump', 'lateral', 'failover', 'resume', 'consult'));
