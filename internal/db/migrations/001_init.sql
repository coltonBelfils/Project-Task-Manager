CREATE TABLE IF NOT EXISTS schema_migrations (
  version     INTEGER PRIMARY KEY,
  applied_at  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS projects (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  key           TEXT NOT NULL UNIQUE,
  slug          TEXT NOT NULL UNIQUE,
  name          TEXT NOT NULL,
  description   TEXT NOT NULL DEFAULT '',
  root_path     TEXT UNIQUE,
  next_task_num INTEGER NOT NULL DEFAULT 1,
  archived      INTEGER NOT NULL DEFAULT 0,
  created_at    TEXT NOT NULL,
  updated_at    TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS tasks (
  id                     INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id             INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  task_num               INTEGER NOT NULL,
  key                    TEXT NOT NULL UNIQUE,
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
  UNIQUE(project_id, task_num)
);

CREATE INDEX IF NOT EXISTS idx_tasks_project_status ON tasks(project_id, status, owner_role, needs_update);
CREATE INDEX IF NOT EXISTS idx_tasks_parent ON tasks(parent_id);
CREATE INDEX IF NOT EXISTS idx_tasks_origin ON tasks(needs_update_origin_id);

CREATE TABLE IF NOT EXISTS task_dependencies (
  task_id        INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  depends_on_id  INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  created_at     TEXT NOT NULL,
  PRIMARY KEY (task_id, depends_on_id),
  CHECK (task_id != depends_on_id)
);

CREATE INDEX IF NOT EXISTS idx_task_deps_depends_on ON task_dependencies(depends_on_id);

CREATE TABLE IF NOT EXISTS task_references (
  from_task_id   INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  to_task_id     INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  relation_type  TEXT NOT NULL DEFAULT 'related'
                 CHECK (relation_type IN ('related','see_also','supersedes','informed_by','duplicates')),
  note           TEXT NOT NULL DEFAULT '',
  created_at     TEXT NOT NULL,
  PRIMARY KEY (from_task_id, to_task_id, relation_type),
  CHECK (from_task_id != to_task_id)
);

CREATE INDEX IF NOT EXISTS idx_task_refs_to ON task_references(to_task_id);

CREATE TABLE IF NOT EXISTS tags (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name       TEXT NOT NULL,
  color      TEXT NOT NULL DEFAULT '',
  UNIQUE(project_id, name)
);

CREATE TABLE IF NOT EXISTS task_tags (
  task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  tag_id  INTEGER NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
  PRIMARY KEY (task_id, tag_id)
);

CREATE TABLE IF NOT EXISTS task_comments (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id     INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  author_role TEXT NOT NULL CHECK (author_role IN ('agent','user')),
  author_name TEXT NOT NULL DEFAULT '',
  body        TEXT NOT NULL,
  created_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_task_comments_task ON task_comments(task_id, created_at);

CREATE TABLE IF NOT EXISTS activity_log (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id   INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  task_id      INTEGER REFERENCES tasks(id) ON DELETE SET NULL,
  actor_role   TEXT NOT NULL CHECK (actor_role IN ('agent','user','system')),
  actor_name   TEXT NOT NULL DEFAULT '',
  action       TEXT NOT NULL,
  payload_json TEXT NOT NULL DEFAULT '{}',
  created_at   TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_activity_project_time ON activity_log(project_id, created_at DESC);

-- Full-text search index over key task fields.
CREATE VIRTUAL TABLE IF NOT EXISTS tasks_fts USING fts5(
  title,
  description,
  acceptance_criteria,
  resolution,
  needs_update_reason,
  content='tasks',
  content_rowid='id'
);

CREATE TRIGGER IF NOT EXISTS tasks_ai AFTER INSERT ON tasks BEGIN
  INSERT INTO tasks_fts(rowid, title, description, acceptance_criteria, resolution, needs_update_reason)
  VALUES (new.id, new.title, new.description, new.acceptance_criteria, new.resolution, new.needs_update_reason);
END;

CREATE TRIGGER IF NOT EXISTS tasks_ad AFTER DELETE ON tasks BEGIN
  INSERT INTO tasks_fts(tasks_fts, rowid, title, description, acceptance_criteria, resolution, needs_update_reason)
  VALUES ('delete', old.id, old.title, old.description, old.acceptance_criteria, old.resolution, old.needs_update_reason);
END;

CREATE TRIGGER IF NOT EXISTS tasks_au AFTER UPDATE ON tasks BEGIN
  INSERT INTO tasks_fts(tasks_fts, rowid, title, description, acceptance_criteria, resolution, needs_update_reason)
  VALUES ('delete', old.id, old.title, old.description, old.acceptance_criteria, old.resolution, old.needs_update_reason);
  INSERT INTO tasks_fts(rowid, title, description, acceptance_criteria, resolution, needs_update_reason)
  VALUES (new.id, new.title, new.description, new.acceptance_criteria, new.resolution, new.needs_update_reason);
END;
