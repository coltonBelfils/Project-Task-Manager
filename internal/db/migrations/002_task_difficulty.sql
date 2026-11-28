ALTER TABLE tasks
  ADD COLUMN difficulty TEXT NOT NULL DEFAULT ''
  CHECK (difficulty IN ('', 'trivial', 'easy', 'medium', 'hard', 'expert'));

CREATE INDEX IF NOT EXISTS idx_tasks_difficulty ON tasks(project_id, difficulty);
