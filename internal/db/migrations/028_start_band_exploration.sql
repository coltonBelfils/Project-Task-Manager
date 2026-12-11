-- PTM-407: explore starting bands below the current one, so a learned starting band can fall.
-- explore_rate is the fraction of first dispatches started one band below the starting band;
-- explore_daily_cap caps how many such runs a project starts per UTC day (0 = none).
ALTER TABLE dispatch_settings ADD COLUMN explore_rate REAL NOT NULL DEFAULT 0.1
  CHECK (explore_rate >= 0 AND explore_rate <= 0.5);
ALTER TABLE dispatch_settings ADD COLUMN explore_daily_cap INTEGER NOT NULL DEFAULT 3
  CHECK (explore_daily_cap BETWEEN 0 AND 100);

-- The band an exploring run would have started at without exploration; 0 = not exploring.
ALTER TABLE dispatch_runs ADD COLUMN explore_from_band INTEGER NOT NULL DEFAULT 0
  CHECK (explore_from_band BETWEEN 0 AND 9);
