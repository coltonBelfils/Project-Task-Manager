-- ptm:foreign-keys-off
-- Add 'rate_limited' state plus status_note and resume_at to agents so ptm-link can report
-- provider token/rate-limit interruptions without dropping foreign keys on child agent tables.

CREATE TABLE new_agents (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  owner_id        INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  project_id      INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name            TEXT NOT NULL,
  session_key     TEXT NOT NULL DEFAULT '',
  provider        TEXT NOT NULL DEFAULT '',
  machine         TEXT NOT NULL DEFAULT '',
  worktree        TEXT NOT NULL DEFAULT '',
  thread          TEXT NOT NULL DEFAULT '',
  thread_url      TEXT NOT NULL DEFAULT '',
  state           TEXT NOT NULL DEFAULT 'busy' CHECK (state IN ('busy', 'idle', 'interrupted', 'rate_limited')),
  read_pos        INTEGER NOT NULL DEFAULT 0,
  wake_paused     INTEGER NOT NULL DEFAULT 0,
  joined_at       TEXT NOT NULL,
  last_active_at  TEXT NOT NULL,
  left_at         TEXT,
  wake_error      TEXT NOT NULL DEFAULT '',
  wake_error_at   TEXT NOT NULL DEFAULT '',
  status_note     TEXT NOT NULL DEFAULT '',
  resume_at       TEXT NOT NULL DEFAULT ''
);

INSERT INTO new_agents(id, owner_id, project_id, name, session_key, provider, machine, worktree,
                       thread, thread_url, state, read_pos, wake_paused, joined_at,
                       last_active_at, left_at, wake_error, wake_error_at)
SELECT id, owner_id, project_id, name, session_key, provider, machine, worktree,
       thread, thread_url, state, read_pos, wake_paused, joined_at,
       last_active_at, left_at, wake_error, wake_error_at
FROM agents;

DROP TABLE agents;
ALTER TABLE new_agents RENAME TO agents;

CREATE UNIQUE INDEX ux_agents_live_name ON agents(owner_id, LOWER(name)) WHERE left_at IS NULL;
CREATE UNIQUE INDEX ux_agents_live_session ON agents(owner_id, session_key) WHERE left_at IS NULL AND session_key != '';
CREATE INDEX idx_agents_project ON agents(project_id) WHERE left_at IS NULL;
