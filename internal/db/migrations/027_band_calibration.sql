-- PTM-320: band placements and starting bands follow dispatch outcomes.
-- dispatch_settings.start_band_target is the first-pass rate a band must reach to become a
-- difficulty's learned starting band.
ALTER TABLE dispatch_settings ADD COLUMN start_band_target REAL NOT NULL DEFAULT 0.5
  CHECK (start_band_target > 0 AND start_band_target <= 1);

-- Learned starting bands that differ from the default band of their difficulty, per project.
CREATE TABLE start_bands (
  project_id    INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  difficulty    TEXT NOT NULL CHECK (difficulty IN ('trivial', 'easy', 'medium', 'hard', 'expert')),
  band          INTEGER NOT NULL CHECK (band BETWEEN 1 AND 9),
  evidence_json TEXT NOT NULL DEFAULT '{}',
  updated_at    TEXT NOT NULL,
  PRIMARY KEY (project_id, difficulty)
);

-- Audit trail of band changes. kind 'placement' moves a model profile one band ('applied'; a
-- user-made profile only gets a 'suggested' move, which changes nothing); kind 'start_band'
-- changes a project's learned starting band for a difficulty.
CREATE TABLE band_changes (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  owner_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  kind          TEXT NOT NULL CHECK (kind IN ('placement', 'start_band')),
  profile_id    INTEGER REFERENCES model_profiles(id) ON DELETE SET NULL,
  project_id    INTEGER REFERENCES projects(id) ON DELETE CASCADE,
  provider      TEXT NOT NULL DEFAULT '',
  model_slug    TEXT NOT NULL DEFAULT '',
  effort        TEXT NOT NULL DEFAULT '',
  difficulty    TEXT NOT NULL DEFAULT '',
  from_band     INTEGER NOT NULL CHECK (from_band BETWEEN 1 AND 9),
  to_band       INTEGER NOT NULL CHECK (to_band BETWEEN 1 AND 9),
  reason        TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL CHECK (status IN ('applied', 'suggested')),
  evidence_json TEXT NOT NULL DEFAULT '{}',
  created_at    TEXT NOT NULL
);

CREATE INDEX idx_band_changes_owner ON band_changes(owner_id, created_at);
CREATE INDEX idx_band_changes_profile ON band_changes(profile_id, created_at);

-- How many finished dispatched attempts the last band recalibration saw.
CREATE TABLE band_recalibrations (
  owner_id      INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  attempts_seen INTEGER NOT NULL DEFAULT 0,
  ran_at        TEXT NOT NULL
);
