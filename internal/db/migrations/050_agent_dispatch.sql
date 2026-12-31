-- PTM-1000: agent-initiated dispatch limits on project_settings, and caller ownership on
-- dispatch_runs.
ALTER TABLE project_settings ADD COLUMN agent_approve_from_expense INTEGER NOT NULL DEFAULT 4 CHECK (agent_approve_from_expense BETWEEN 0 AND 6);
ALTER TABLE project_settings ADD COLUMN agent_max_active_runs INTEGER NOT NULL DEFAULT 3 CHECK (agent_max_active_runs BETWEEN 0 AND 100);
ALTER TABLE project_settings ADD COLUMN agent_max_spawns_per_hour INTEGER NOT NULL DEFAULT 10 CHECK (agent_max_spawns_per_hour BETWEEN 0 AND 1000);
ALTER TABLE project_settings ADD COLUMN agent_max_pending_approvals INTEGER NOT NULL DEFAULT 3 CHECK (agent_max_pending_approvals BETWEEN 0 AND 50);

ALTER TABLE dispatch_runs ADD COLUMN requested_by_agent TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_dispatch_runs_requested_by ON dispatch_runs(owner_id, project_id, requested_by_agent, created_at) WHERE requested_by_agent != '';
