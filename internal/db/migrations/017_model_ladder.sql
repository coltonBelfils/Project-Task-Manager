-- PTM-315: replace the fast/standard/strong tiers with the 9-band capability ladder approved in
-- PTM-319. A model profile is now provider/model/effort placed in a band (1..9); dispatch runs
-- record their band (0 = script) and effort. Dispatch settings gain the band from which runs
-- need the user's approval (default 7) and the band of the failure-diagnosis consult
-- (default 6, PTM-318).

DROP INDEX ux_model_profiles_slot;
DROP INDEX idx_model_profiles_tier;

-- Seeded defaults are regenerated as the ladder on next use; old tier seeds have no meaning there.
DELETE FROM model_profiles WHERE source = 'default';

ALTER TABLE model_profiles ADD COLUMN band INTEGER NOT NULL DEFAULT 4 CHECK (band BETWEEN 1 AND 9);
ALTER TABLE model_profiles ADD COLUMN effort TEXT NOT NULL DEFAULT ''
  CHECK (effort IN ('', 'low', 'medium', 'high', 'xhigh', 'max'));
UPDATE model_profiles SET band = CASE tier WHEN 'fast' THEN 1 WHEN 'standard' THEN 4 ELSE 7 END;
ALTER TABLE model_profiles DROP COLUMN tier;

CREATE UNIQUE INDEX ux_model_profiles_slot ON model_profiles(owner_id, COALESCE(project_id, 0), provider, model_slug, effort);
CREATE INDEX idx_model_profiles_band ON model_profiles(owner_id, band, enabled);

ALTER TABLE dispatch_runs ADD COLUMN band INTEGER NOT NULL DEFAULT 4 CHECK (band BETWEEN 0 AND 9);
ALTER TABLE dispatch_runs ADD COLUMN effort TEXT NOT NULL DEFAULT ''
  CHECK (effort IN ('', 'low', 'medium', 'high', 'xhigh', 'max'));
UPDATE dispatch_runs SET band = CASE model_tier WHEN 'zero' THEN 0 WHEN 'fast' THEN 1 WHEN 'standard' THEN 4 ELSE 7 END;
ALTER TABLE dispatch_runs DROP COLUMN model_tier;

ALTER TABLE dispatch_settings ADD COLUMN approve_from_band INTEGER NOT NULL DEFAULT 7 CHECK (approve_from_band BETWEEN 1 AND 10);
ALTER TABLE dispatch_settings ADD COLUMN consult_band INTEGER NOT NULL DEFAULT 6 CHECK (consult_band BETWEEN 1 AND 9);
