-- PTM-438: the last token usage snapshot runner.inspect reported for a hookless run (an
-- OpenAI-compatible API worker), as JSON (model.UsageDelta). Each inspect reports the run's
-- running total; ptm records only the growth since this snapshot, so polling a run again
-- never counts its tokens twice.
ALTER TABLE dispatch_runs ADD COLUMN usage_json TEXT NOT NULL DEFAULT '';
