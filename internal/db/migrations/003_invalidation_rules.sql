CREATE TABLE IF NOT EXISTS task_invalidation_rules (
  id                 INTEGER PRIMARY KEY AUTOINCREMENT,
  when_task_id       INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  target_task_id     INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  reason             TEXT NOT NULL DEFAULT '',
  include_done       INTEGER NOT NULL DEFAULT 0,
  cascade_dependents INTEGER NOT NULL DEFAULT 0,
  created_at         TEXT NOT NULL,
  UNIQUE(when_task_id, target_task_id),
  CHECK (when_task_id != target_task_id)
);

CREATE INDEX IF NOT EXISTS idx_invalidation_rules_when ON task_invalidation_rules(when_task_id);
CREATE INDEX IF NOT EXISTS idx_invalidation_rules_target ON task_invalidation_rules(target_task_id);
