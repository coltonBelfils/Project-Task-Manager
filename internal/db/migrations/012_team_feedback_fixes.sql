-- Default git_flow to on for existing settings rows (projects without a row default to on in code).
UPDATE team_settings SET git_flow = 1;

-- Backfill task_claims for in_progress leaf tasks that predate migration 010 or lost their claim.
INSERT OR IGNORE INTO task_claims(task_id, agent_id, holder, claimed_at)
SELECT t.id, NULL, 'unnamed', t.updated_at
FROM tasks t
WHERE t.status = 'in_progress'
  AND NOT EXISTS (SELECT 1 FROM tasks c WHERE c.parent_id = t.id AND c.status != 'cancelled');

-- Record runtime wake failures reported by ptm-link.
ALTER TABLE agents ADD COLUMN wake_error TEXT NOT NULL DEFAULT '';
ALTER TABLE agents ADD COLUMN wake_error_at TEXT NOT NULL DEFAULT '';
