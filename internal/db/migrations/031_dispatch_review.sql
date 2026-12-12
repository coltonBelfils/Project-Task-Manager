-- PTM-428: a reviewer model gets the first review pass on a dispatched run whose task has no
-- verify_cmds, at the worker's band + review_band_offset (capped at 9), before the user.
-- A reviewer run is a read-only consult (role 'consult', move 'consult') with purpose 'review';
-- a failure-diagnosis consult has purpose ''. A column rather than a new role or move, since
-- role and move carry CHECK constraints that SQLite cannot change without rebuilding the table.
ALTER TABLE dispatch_settings ADD COLUMN review_band_offset INTEGER NOT NULL DEFAULT 2 CHECK (review_band_offset BETWEEN 0 AND 8);
ALTER TABLE dispatch_runs ADD COLUMN purpose TEXT NOT NULL DEFAULT '' CHECK (purpose IN ('', 'review'));
