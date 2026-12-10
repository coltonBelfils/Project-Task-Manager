-- PTM-332: expense tiers follow observed cost per attempt. Every tier move is logged here with
-- the evidence it rests on. A move that would stop a model needing approval waits as
-- 'pending' until the user approves or rejects it; other moves are 'applied' at once.
CREATE TABLE expense_tier_changes (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  owner_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  profile_id    INTEGER REFERENCES model_profiles(id) ON DELETE SET NULL,
  project_id    INTEGER REFERENCES projects(id) ON DELETE CASCADE,
  provider      TEXT NOT NULL,
  model_slug    TEXT NOT NULL,
  effort        TEXT NOT NULL DEFAULT '',
  from_tier     INTEGER CHECK (from_tier BETWEEN 0 AND 5),
  to_tier       INTEGER NOT NULL CHECK (to_tier BETWEEN 0 AND 5),
  status        TEXT NOT NULL CHECK (status IN ('applied', 'pending', 'approved', 'rejected', 'superseded')),
  evidence_json TEXT NOT NULL DEFAULT '{}',
  created_at    TEXT NOT NULL,
  decided_at    TEXT
);

CREATE INDEX idx_expense_tier_changes_owner ON expense_tier_changes(owner_id, created_at);
CREATE UNIQUE INDEX ux_expense_tier_changes_pending ON expense_tier_changes(profile_id) WHERE status = 'pending';

-- How many finished attempts the last recalibration saw, so finishing a task re-runs it only
-- once there is new evidence.
CREATE TABLE expense_recalibrations (
  owner_id      INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  attempts_seen INTEGER NOT NULL DEFAULT 0,
  ran_at        TEXT NOT NULL
);
