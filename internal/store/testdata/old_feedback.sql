-- Agent feedback about ptm itself (PTM-154). This lives in its own SQLite file, apart from
-- the projects and tasks in the main database: it is for improving ptm, not part of any
-- project. Users, projects and tasks are referenced by value (no cross-database keys).
CREATE TABLE feedback (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id        INTEGER NOT NULL,
  user_handle    TEXT    NOT NULL DEFAULT '',
  author_role    TEXT    NOT NULL DEFAULT 'agent' CHECK (author_role IN ('agent','user')),
  author_name    TEXT    NOT NULL DEFAULT '',
  client_name    TEXT    NOT NULL DEFAULT '',
  client_version TEXT    NOT NULL DEFAULT '',
  project_key    TEXT    NOT NULL DEFAULT '',
  category       TEXT    NOT NULL CHECK (category IN
                   ('ergonomics','efficiency','missing_capability','docs','error_message','bug','praise','other')),
  tool           TEXT    NOT NULL DEFAULT '',
  severity       TEXT    NOT NULL DEFAULT 'medium' CHECK (severity IN ('low','medium','high')),
  summary        TEXT    NOT NULL,
  details        TEXT    NOT NULL DEFAULT '',
  suggestion     TEXT    NOT NULL DEFAULT '',
  example        TEXT    NOT NULL DEFAULT '',
  context        TEXT    NOT NULL DEFAULT '{}',
  status         TEXT    NOT NULL DEFAULT 'new' CHECK (status IN
                   ('new','acknowledged','planned','done','wont_fix','duplicate')),
  count          INTEGER NOT NULL DEFAULT 1,
  task_ref       TEXT    NOT NULL DEFAULT '',
  duplicate_of   INTEGER REFERENCES feedback(id) ON DELETE SET NULL,
  triage_note    TEXT    NOT NULL DEFAULT '',
  created_at     TEXT    NOT NULL,
  updated_at     TEXT    NOT NULL
);

CREATE INDEX idx_feedback_user ON feedback(user_id, status, created_at);
CREATE INDEX idx_feedback_status ON feedback(status, created_at);
CREATE INDEX idx_feedback_tool ON feedback(tool, category);
-- The user who linked task_ref, whose tasks it names: task keys are unique per user only
-- (PTM-828). 0 on links made before this column; those are taken to be the author's.
ALTER TABLE feedback ADD COLUMN task_user_id INTEGER NOT NULL DEFAULT 0;
