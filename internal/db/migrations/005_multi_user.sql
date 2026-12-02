-- ptm:foreign-keys-off
-- Multi-user: accounts, API tokens, project ownership, per-owner key uniqueness, and
-- attribution. projects and tasks are rebuilt (SQLite cannot drop a UNIQUE constraint) with
-- their ids preserved, so foreign keys and the external-content FTS index stay valid.
-- The runner executes this with foreign_keys=OFF and runs foreign_key_check before commit.

CREATE TABLE users (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  handle       TEXT NOT NULL,
  display_name TEXT NOT NULL DEFAULT '',
  is_admin     INTEGER NOT NULL DEFAULT 0 CHECK (is_admin IN (0, 1)),
  disabled_at  TEXT,
  created_at   TEXT NOT NULL,
  updated_at   TEXT NOT NULL
);
CREATE UNIQUE INDEX ux_users_handle ON users(LOWER(handle));

-- The built-in local user: the identity of the local CLI, stdio MCP server and web UI.
-- It owns every project that existed before multi-user support.
INSERT INTO users(id, handle, display_name, is_admin, created_at, updated_at)
VALUES (1, 'local', 'Local user', 1,
        strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));

-- API tokens are stored only as SHA-256 hex digests; the plaintext is shown once at creation.
CREATE TABLE api_tokens (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name         TEXT NOT NULL DEFAULT '',
  token_hash   TEXT NOT NULL UNIQUE,
  token_prefix TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  last_used_at TEXT,
  expires_at   TEXT,
  revoked_at   TEXT
);
CREATE INDEX idx_api_tokens_user ON api_tokens(user_id);

-- ---- projects: add owner_id; key, slug and root_path become unique per owner. ----
CREATE TABLE new_projects (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  owner_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  key           TEXT NOT NULL,
  slug          TEXT NOT NULL,
  name          TEXT NOT NULL,
  description   TEXT NOT NULL DEFAULT '',
  root_path     TEXT,
  next_task_num INTEGER NOT NULL DEFAULT 1,
  archived      INTEGER NOT NULL DEFAULT 0,
  created_at    TEXT NOT NULL,
  updated_at    TEXT NOT NULL
);
INSERT INTO new_projects(id, owner_id, key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at)
SELECT id, 1, key, slug, name, description, root_path, next_task_num, archived, created_at, updated_at
FROM projects;

-- ---- tasks: task keys are no longer globally unique (UNIQUE(project_id, task_num) remains). ----
CREATE TABLE new_tasks (
  id                     INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id             INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  task_num               INTEGER NOT NULL,
  key                    TEXT NOT NULL,
  parent_id              INTEGER REFERENCES tasks(id) ON DELETE CASCADE,
  title                  TEXT NOT NULL,
  description            TEXT NOT NULL DEFAULT '',
  acceptance_criteria    TEXT NOT NULL DEFAULT '',
  kind                   TEXT NOT NULL DEFAULT 'task'
                         CHECK (kind IN ('task','decision','question','bug','chore','epic')),
  status                 TEXT NOT NULL DEFAULT 'todo'
                         CHECK (status IN ('todo','in_progress','blocked','done','cancelled')),
  owner_role             TEXT NOT NULL DEFAULT 'agent'
                         CHECK (owner_role IN ('agent','user')),
  priority               INTEGER NOT NULL DEFAULT 2 CHECK (priority BETWEEN 0 AND 3),
  file_refs              TEXT NOT NULL DEFAULT '[]',
  resolution             TEXT NOT NULL DEFAULT '',
  blocked_reason         TEXT NOT NULL DEFAULT '',
  needs_update           INTEGER NOT NULL DEFAULT 0,
  needs_update_source    TEXT CHECK (needs_update_source IN ('direct','propagated')),
  needs_update_origin_id INTEGER REFERENCES tasks(id) ON DELETE SET NULL,
  needs_update_reason    TEXT NOT NULL DEFAULT '',
  needs_update_at        TEXT,
  sort_order             REAL NOT NULL DEFAULT 0,
  version                INTEGER NOT NULL DEFAULT 1,
  created_at             TEXT NOT NULL,
  updated_at             TEXT NOT NULL,
  completed_at           TEXT,
  difficulty             TEXT NOT NULL DEFAULT ''
                         CHECK (difficulty IN ('', 'trivial', 'easy', 'medium', 'hard', 'expert')),
  review_after           TEXT NOT NULL DEFAULT '',
  UNIQUE(project_id, task_num)
);
INSERT INTO new_tasks(id, project_id, task_num, key, parent_id, title, description, acceptance_criteria,
                      kind, status, owner_role, priority, file_refs, resolution, blocked_reason,
                      needs_update, needs_update_source, needs_update_origin_id, needs_update_reason,
                      needs_update_at, sort_order, version, created_at, updated_at, completed_at,
                      difficulty, review_after)
SELECT id, project_id, task_num, key, parent_id, title, description, acceptance_criteria,
       kind, status, owner_role, priority, file_refs, resolution, blocked_reason,
       needs_update, needs_update_source, needs_update_origin_id, needs_update_reason,
       needs_update_at, sort_order, version, created_at, updated_at, completed_at,
       difficulty, review_after
FROM tasks;

-- Dropping tasks also drops its indexes and the FTS sync triggers; both are recreated below.
DROP TABLE tasks;
DROP TABLE projects;
ALTER TABLE new_projects RENAME TO projects;
ALTER TABLE new_tasks RENAME TO tasks;

CREATE UNIQUE INDEX ux_projects_owner_key ON projects(owner_id, UPPER(key));
CREATE UNIQUE INDEX ux_projects_owner_slug ON projects(owner_id, LOWER(slug));
CREATE UNIQUE INDEX ux_projects_owner_root ON projects(owner_id, root_path);

CREATE INDEX idx_tasks_key ON tasks(UPPER(key));
CREATE INDEX idx_tasks_project_status ON tasks(project_id, status, owner_role, needs_update);
CREATE INDEX idx_tasks_parent ON tasks(parent_id);
CREATE INDEX idx_tasks_origin ON tasks(needs_update_origin_id);
CREATE INDEX idx_tasks_difficulty ON tasks(project_id, difficulty);
CREATE INDEX idx_tasks_review_after ON tasks(project_id, review_after) WHERE review_after != '';

CREATE TRIGGER tasks_ai AFTER INSERT ON tasks BEGIN
  INSERT INTO tasks_fts(rowid, title, description, acceptance_criteria, resolution, needs_update_reason)
  VALUES (new.id, new.title, new.description, new.acceptance_criteria, new.resolution, new.needs_update_reason);
END;

CREATE TRIGGER tasks_ad AFTER DELETE ON tasks BEGIN
  INSERT INTO tasks_fts(tasks_fts, rowid, title, description, acceptance_criteria, resolution, needs_update_reason)
  VALUES ('delete', old.id, old.title, old.description, old.acceptance_criteria, old.resolution, old.needs_update_reason);
END;

CREATE TRIGGER tasks_au AFTER UPDATE ON tasks BEGIN
  INSERT INTO tasks_fts(tasks_fts, rowid, title, description, acceptance_criteria, resolution, needs_update_reason)
  VALUES ('delete', old.id, old.title, old.description, old.acceptance_criteria, old.resolution, old.needs_update_reason);
  INSERT INTO tasks_fts(rowid, title, description, acceptance_criteria, resolution, needs_update_reason)
  VALUES (new.id, new.title, new.description, new.acceptance_criteria, new.resolution, new.needs_update_reason);
END;

INSERT INTO tasks_fts(tasks_fts) VALUES ('rebuild');

-- ---- attribution: which account performed an action or wrote a comment ----
ALTER TABLE activity_log ADD COLUMN user_id INTEGER REFERENCES users(id) ON DELETE SET NULL;
UPDATE activity_log SET user_id = 1;
ALTER TABLE task_comments ADD COLUMN author_user_id INTEGER REFERENCES users(id) ON DELETE SET NULL;
UPDATE task_comments SET author_user_id = 1;

-- ---- isolation invariants, enforced by the database as well as the store ----
CREATE VIEW task_owners AS
  SELECT t.id AS task_id, p.owner_id AS owner_id
  FROM tasks t JOIN projects p ON p.id = t.project_id;

CREATE TRIGGER tasks_parent_same_owner_ins BEFORE INSERT ON tasks
WHEN NEW.parent_id IS NOT NULL
 AND (SELECT owner_id FROM task_owners WHERE task_id = NEW.parent_id)
     IS NOT (SELECT owner_id FROM projects WHERE id = NEW.project_id)
BEGIN SELECT RAISE(ABORT, 'ptm: parent task belongs to another owner'); END;

CREATE TRIGGER tasks_parent_same_owner_upd BEFORE UPDATE OF parent_id, project_id ON tasks
WHEN NEW.parent_id IS NOT NULL
 AND (SELECT owner_id FROM task_owners WHERE task_id = NEW.parent_id)
     IS NOT (SELECT owner_id FROM projects WHERE id = NEW.project_id)
BEGIN SELECT RAISE(ABORT, 'ptm: parent task belongs to another owner'); END;

-- The parent graph must stay a forest: every walk up the ancestors relies on it.
CREATE TRIGGER tasks_parent_acyclic_upd BEFORE UPDATE OF parent_id ON tasks
WHEN NEW.parent_id IS NOT NULL
BEGIN
  SELECT RAISE(ABORT, 'ptm: task parent cycle')
  WHERE NEW.parent_id = NEW.id OR NEW.id IN (
    WITH RECURSIVE anc(id) AS (
      SELECT NEW.parent_id
      UNION SELECT t.parent_id FROM tasks t JOIN anc ON t.id = anc.id WHERE t.parent_id IS NOT NULL)
    SELECT id FROM anc);
END;

CREATE TRIGGER task_deps_same_owner_ins BEFORE INSERT ON task_dependencies
WHEN (SELECT owner_id FROM task_owners WHERE task_id = NEW.task_id)
     IS NOT (SELECT owner_id FROM task_owners WHERE task_id = NEW.depends_on_id)
BEGIN SELECT RAISE(ABORT, 'ptm: dependency crosses owners'); END;

CREATE TRIGGER task_deps_same_owner_upd BEFORE UPDATE ON task_dependencies
WHEN (SELECT owner_id FROM task_owners WHERE task_id = NEW.task_id)
     IS NOT (SELECT owner_id FROM task_owners WHERE task_id = NEW.depends_on_id)
BEGIN SELECT RAISE(ABORT, 'ptm: dependency crosses owners'); END;

CREATE TRIGGER task_refs_same_owner_ins BEFORE INSERT ON task_references
WHEN (SELECT owner_id FROM task_owners WHERE task_id = NEW.from_task_id)
     IS NOT (SELECT owner_id FROM task_owners WHERE task_id = NEW.to_task_id)
BEGIN SELECT RAISE(ABORT, 'ptm: reference crosses owners'); END;

CREATE TRIGGER task_refs_same_owner_upd BEFORE UPDATE ON task_references
WHEN (SELECT owner_id FROM task_owners WHERE task_id = NEW.from_task_id)
     IS NOT (SELECT owner_id FROM task_owners WHERE task_id = NEW.to_task_id)
BEGIN SELECT RAISE(ABORT, 'ptm: reference crosses owners'); END;

CREATE TRIGGER task_rules_same_owner_ins BEFORE INSERT ON task_invalidation_rules
WHEN (SELECT owner_id FROM task_owners WHERE task_id = NEW.when_task_id)
     IS NOT (SELECT owner_id FROM task_owners WHERE task_id = NEW.target_task_id)
BEGIN SELECT RAISE(ABORT, 'ptm: invalidation rule crosses owners'); END;

CREATE TRIGGER task_rules_same_owner_upd BEFORE UPDATE ON task_invalidation_rules
WHEN (SELECT owner_id FROM task_owners WHERE task_id = NEW.when_task_id)
     IS NOT (SELECT owner_id FROM task_owners WHERE task_id = NEW.target_task_id)
BEGIN SELECT RAISE(ABORT, 'ptm: invalidation rule crosses owners'); END;

-- Ownership transfer is not supported yet: it would have to move or cut cross-project edges.
CREATE TRIGGER projects_owner_immutable BEFORE UPDATE OF owner_id ON projects
WHEN NEW.owner_id IS NOT OLD.owner_id
BEGIN SELECT RAISE(ABORT, 'ptm: project ownership cannot be changed'); END;

-- Comments and activity always belong to a task/project of the same owner (enforced by the
-- store); the local user must never be deleted.
CREATE TRIGGER users_local_undeletable BEFORE DELETE ON users
WHEN OLD.id = 1
BEGIN SELECT RAISE(ABORT, 'ptm: the local user cannot be deleted'); END;
