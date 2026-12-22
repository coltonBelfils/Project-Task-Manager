-- PTM-883: what the server must still know after a restart.
-- When the run's worker called ptm_finish in a turn that has not ended yet ('' = no such turn):
-- the end of that turn is not a second report.
ALTER TABLE dispatch_runs ADD COLUMN turn_finished_at TEXT NOT NULL DEFAULT '';
-- When the machine's last ptm-link stream closed ('' = connected, or never seen to leave).
ALTER TABLE machine_capabilities ADD COLUMN disconnected_at TEXT NOT NULL DEFAULT '';
