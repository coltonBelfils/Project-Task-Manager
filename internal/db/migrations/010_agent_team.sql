-- Agent team: who is working, what they hold, what they said, and whose turn it is to merge.

CREATE TABLE agents (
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
  state           TEXT NOT NULL DEFAULT 'busy' CHECK (state IN ('busy', 'idle', 'interrupted')),
  read_pos        INTEGER NOT NULL DEFAULT 0,
  wake_paused     INTEGER NOT NULL DEFAULT 0,
  joined_at       TEXT NOT NULL,
  last_active_at  TEXT NOT NULL,
  left_at         TEXT
);
CREATE UNIQUE INDEX ux_agents_live_name ON agents(owner_id, LOWER(name)) WHERE left_at IS NULL;
CREATE UNIQUE INDEX ux_agents_live_session ON agents(owner_id, session_key) WHERE left_at IS NULL AND session_key != '';
CREATE INDEX idx_agents_project ON agents(project_id) WHERE left_at IS NULL;

-- Who holds an in-progress task. agent_id is NULL for a caller that gave no agent name.
CREATE TABLE task_claims (
  task_id    INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
  agent_id   INTEGER REFERENCES agents(id) ON DELETE SET NULL,
  holder     TEXT NOT NULL DEFAULT '',
  claimed_at TEXT NOT NULL
);
CREATE INDEX idx_task_claims_agent ON task_claims(agent_id);

-- Files an agent has edited, or holds exclusively.
CREATE TABLE agent_files (
  agent_id   INTEGER NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
  path       TEXT NOT NULL,
  exclusive  INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL,
  PRIMARY KEY (agent_id, path)
) WITHOUT ROWID;

-- Any move out of in_progress releases the claim, and an agent's last claim its files.
CREATE TRIGGER task_claims_release AFTER UPDATE OF status ON tasks
WHEN NEW.status != 'in_progress'
BEGIN DELETE FROM task_claims WHERE task_id = NEW.id; END;

CREATE TRIGGER agent_files_release AFTER DELETE ON task_claims
WHEN OLD.agent_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM task_claims WHERE agent_id = OLD.agent_id)
BEGIN DELETE FROM agent_files WHERE agent_id = OLD.agent_id; END;

-- kind: message (agent or user), event (ptm, delivered to agents), log (ptm, team page only).
CREATE TABLE team_messages (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id    INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  kind          TEXT NOT NULL CHECK (kind IN ('message', 'event', 'log')),
  from_role     TEXT NOT NULL CHECK (from_role IN ('agent', 'user', 'ptm')),
  from_agent_id INTEGER REFERENCES agents(id) ON DELETE SET NULL,
  from_name     TEXT NOT NULL DEFAULT '',
  to_agent_id   INTEGER REFERENCES agents(id) ON DELETE CASCADE,
  to_name       TEXT NOT NULL DEFAULT '',
  task_key      TEXT NOT NULL DEFAULT '',
  body          TEXT NOT NULL,
  needs_reply   INTEGER NOT NULL DEFAULT 0,
  answer        INTEGER NOT NULL DEFAULT 0, -- answers the receiver's needs_reply message
  created_at    TEXT NOT NULL
);
CREATE INDEX idx_team_messages_project ON team_messages(project_id, id);
CREATE INDEX idx_team_messages_to ON team_messages(to_agent_id, id);

-- The lowest id for a branch has the turn once started_at is set.
CREATE TABLE merge_turns (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  branch     TEXT NOT NULL,
  agent_id   INTEGER NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
  created_at TEXT NOT NULL,
  started_at TEXT,
  UNIQUE (project_id, branch, agent_id)
);

CREATE TABLE agent_wakes (
  agent_id INTEGER NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
  at       TEXT NOT NULL
);
CREATE INDEX idx_agent_wakes ON agent_wakes(agent_id, at);

CREATE TABLE team_settings (
  project_id  INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
  wake_paused INTEGER NOT NULL DEFAULT 0,
  git_flow    INTEGER NOT NULL DEFAULT 0
);
