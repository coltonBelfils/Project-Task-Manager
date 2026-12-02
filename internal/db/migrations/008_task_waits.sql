-- Self-clearing external waits on blocked tasks (date reached, GitHub PR merged, CI run passed).
ALTER TABLE tasks ADD COLUMN wait_kind TEXT NOT NULL DEFAULT '' CHECK (wait_kind IN ('', 'date', 'gh_pr', 'gh_run'));
ALTER TABLE tasks ADD COLUMN wait_target TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_tasks_wait ON tasks(project_id, wait_kind) WHERE wait_kind != '';
