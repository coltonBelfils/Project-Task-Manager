-- Project notes: durable, task-independent memory for agents (conventions, gotchas,
-- architecture facts). Owner scoping follows the project.
CREATE TABLE notes (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id  INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  title       TEXT    NOT NULL,
  body        TEXT    NOT NULL DEFAULT '',
  tags        TEXT    NOT NULL DEFAULT '[]',
  file_refs   TEXT    NOT NULL DEFAULT '[]',
  pinned      INTEGER NOT NULL DEFAULT 0,
  archived    INTEGER NOT NULL DEFAULT 0,
  user_id     INTEGER REFERENCES users(id) ON DELETE SET NULL,
  author_role TEXT    NOT NULL DEFAULT 'agent',
  author_name TEXT    NOT NULL DEFAULT '',
  created_at  TEXT    NOT NULL,
  updated_at  TEXT    NOT NULL
);

CREATE INDEX idx_notes_project ON notes(project_id, archived, pinned);
