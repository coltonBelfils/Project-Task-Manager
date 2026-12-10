-- Record per-task execution telemetry and agent model metadata.

ALTER TABLE agents ADD COLUMN model TEXT NOT NULL DEFAULT '';

CREATE TABLE task_attempts (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id           INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  project_id        INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  attempt_num       INTEGER NOT NULL CHECK (attempt_num >= 1),
  agent_id          INTEGER REFERENCES agents(id) ON DELETE SET NULL,
  agent_name        TEXT NOT NULL DEFAULT '',
  provider          TEXT NOT NULL DEFAULT '',
  model             TEXT NOT NULL DEFAULT '',
  task_difficulty   TEXT NOT NULL DEFAULT '',
  outcome           TEXT NOT NULL DEFAULT 'in_progress'
                    CHECK (outcome IN ('in_progress', 'done', 'released', 'escalated', 'blocked', 'cancelled', 'taken_over', 'recorded')),
  started_at        TEXT NOT NULL,
  ended_at          TEXT,
  duration_ms       INTEGER NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
  input_tokens      INTEGER NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
  output_tokens     INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
  cached_tokens     INTEGER NOT NULL DEFAULT 0 CHECK (cached_tokens >= 0),
  verify_attempts   INTEGER NOT NULL DEFAULT 0 CHECK (verify_attempts >= 0),
  verify_passed     INTEGER CHECK (verify_passed IS NULL OR verify_passed IN (0, 1)),
  escalated         INTEGER NOT NULL DEFAULT 0 CHECK (escalated IN (0, 1)),
  escalation_reason TEXT NOT NULL DEFAULT '',
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL,
  UNIQUE (task_id, attempt_num)
);

CREATE INDEX idx_task_attempts_task ON task_attempts(task_id, attempt_num);
CREATE INDEX idx_task_attempts_project ON task_attempts(project_id, started_at);
CREATE INDEX idx_task_attempts_agent_open ON task_attempts(agent_id) WHERE ended_at IS NULL;
CREATE INDEX idx_task_attempts_open_task ON task_attempts(task_id) WHERE ended_at IS NULL;
