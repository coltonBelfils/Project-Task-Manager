-- Token usage per model and effort level (PTM-330), read by ptm-link from the agents' local
-- session records. model_usage counts all of it, with or without a claimed task; task_attempts
-- also gets effort and cache-write tokens. cached_tokens means cache reads.

ALTER TABLE task_attempts ADD COLUMN effort TEXT NOT NULL DEFAULT '';
ALTER TABLE task_attempts ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0);

CREATE TABLE model_usage (
  id                 INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id         INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  task_id            INTEGER REFERENCES tasks(id) ON DELETE SET NULL,
  agent_name         TEXT NOT NULL DEFAULT '',
  day                TEXT NOT NULL,
  provider           TEXT NOT NULL DEFAULT '',
  model              TEXT NOT NULL DEFAULT '',
  effort             TEXT NOT NULL DEFAULT '',
  input_tokens       INTEGER NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
  output_tokens      INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
  cached_tokens      INTEGER NOT NULL DEFAULT 0 CHECK (cached_tokens >= 0),
  cache_write_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
  requests           INTEGER NOT NULL DEFAULT 0 CHECK (requests >= 0),
  updated_at         TEXT NOT NULL
);

CREATE INDEX idx_model_usage_slot ON model_usage(project_id, day, provider, model, effort, agent_name);
