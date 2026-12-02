-- Allow rolling up finished subtasks into their completed parent epic and hiding them from default listings.
ALTER TABLE tasks ADD COLUMN rolled_up_into_id INTEGER REFERENCES tasks(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_tasks_rolled_up ON tasks(project_id, rolled_up_into_id) WHERE rolled_up_into_id IS NOT NULL;
