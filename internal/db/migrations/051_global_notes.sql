-- ptm:foreign-keys-off
-- Global (owner-scoped) notes, audience targeting, built-in default tracking, and per-project
-- mute overrides. Rebuilds notes so project_id can be NULL and owner_id is NOT NULL.
-- The runner executes this with foreign_keys=OFF and runs foreign_key_check before commit.

CREATE TABLE new_notes (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id  INTEGER REFERENCES projects(id) ON DELETE CASCADE,
  owner_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  audience    TEXT    NOT NULL DEFAULT 'all'
              CHECK (audience IN ('all', 'lead', 'worker', 'review')),
  builtin_key TEXT    NOT NULL DEFAULT '',
  customized  INTEGER NOT NULL DEFAULT 0 CHECK (customized IN (0, 1)),
  title       TEXT    NOT NULL,
  summary     TEXT    NOT NULL DEFAULT '',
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

INSERT INTO new_notes(
  id, project_id, owner_id, audience, builtin_key, customized,
  title, summary, body, tags, file_refs, pinned, archived,
  user_id, author_role, author_name, created_at, updated_at
)
SELECT
  n.id,
  n.project_id,
  COALESCE(p.owner_id, n.user_id, 1),
  'all',
  '',
  0,
  n.title,
  n.summary,
  n.body,
  n.tags,
  n.file_refs,
  n.pinned,
  n.archived,
  n.user_id,
  n.author_role,
  n.author_name,
  n.created_at,
  n.updated_at
FROM notes n
LEFT JOIN projects p ON p.id = n.project_id;

DROP TABLE notes;
ALTER TABLE new_notes RENAME TO notes;

CREATE INDEX idx_notes_project ON notes(project_id, archived, pinned);
CREATE INDEX idx_notes_global ON notes(owner_id, archived, pinned) WHERE project_id IS NULL;
CREATE UNIQUE INDEX ux_notes_owner_builtin ON notes(owner_id, builtin_key) WHERE builtin_key != '';

CREATE TRIGGER notes_project_same_owner_ins BEFORE INSERT ON notes
WHEN NEW.project_id IS NOT NULL
 AND NEW.owner_id IS NOT (SELECT owner_id FROM projects WHERE id = NEW.project_id)
BEGIN SELECT RAISE(ABORT, 'ptm: note owner differs from project owner'); END;

CREATE TRIGGER notes_project_same_owner_upd BEFORE UPDATE OF project_id, owner_id ON notes
WHEN NEW.project_id IS NOT NULL
 AND NEW.owner_id IS NOT (SELECT owner_id FROM projects WHERE id = NEW.project_id)
BEGIN SELECT RAISE(ABORT, 'ptm: note owner differs from project owner'); END;

CREATE TABLE project_note_overrides (
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  note_id    INTEGER NOT NULL REFERENCES notes(id) ON DELETE CASCADE,
  muted      INTEGER NOT NULL DEFAULT 1 CHECK (muted IN (0, 1)),
  updated_at TEXT    NOT NULL,
  PRIMARY KEY (project_id, note_id)
);

CREATE INDEX idx_project_note_overrides_note ON project_note_overrides(note_id);

CREATE TRIGGER project_note_overrides_same_owner_ins BEFORE INSERT ON project_note_overrides
WHEN (SELECT owner_id FROM projects WHERE id = NEW.project_id)
     IS NOT (SELECT owner_id FROM notes WHERE id = NEW.note_id)
BEGIN SELECT RAISE(ABORT, 'ptm: note override crosses owners'); END;

CREATE TRIGGER project_note_overrides_same_owner_upd BEFORE UPDATE OF project_id, note_id ON project_note_overrides
WHEN (SELECT owner_id FROM projects WHERE id = NEW.project_id)
     IS NOT (SELECT owner_id FROM notes WHERE id = NEW.note_id)
BEGIN SELECT RAISE(ABORT, 'ptm: note override crosses owners'); END;
