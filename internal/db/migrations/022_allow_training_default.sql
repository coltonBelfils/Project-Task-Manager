-- PTM-351: the user allows models that train on data by default. Every existing project is
-- switched to allowed; projects without a settings row read the new default (true) in code.
-- New rows always write the column explicitly, so its DEFAULT 0 no longer applies.
UPDATE dispatch_settings SET allow_training_free_tiers = 1;
