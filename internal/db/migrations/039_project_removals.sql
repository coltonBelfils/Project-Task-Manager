-- PTM-898: who deleted or reset a project, and how much went. The project's own activity log goes
-- with it, so these rows belong to the owner.
CREATE TABLE project_removals (
  id           INTEGER PRIMARY KEY,
  owner_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  action       TEXT NOT NULL CHECK (action IN ('delete', 'reset', 'replace')),
  project_key  TEXT NOT NULL,
  project_name TEXT NOT NULL,
  tasks        INTEGER NOT NULL,
  open_tasks   INTEGER NOT NULL,
  notes        INTEGER NOT NULL,
  actor_role   TEXT NOT NULL,
  actor_name   TEXT NOT NULL DEFAULT '',
  by_user      INTEGER NOT NULL DEFAULT 0,
  created_at   TEXT NOT NULL
);
CREATE INDEX idx_project_removals_owner ON project_removals(owner_id, id DESC);
