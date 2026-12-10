-- PTM-306: privacy and licensing flags on model profiles, and a per-project opt-in before
-- code is sent to a provider that trains on it (free tiers such as Google AI Studio free,
-- Mistral Experiment, OpenRouter training hosts, OpenAI data sharing).
ALTER TABLE model_profiles ADD COLUMN trains_on_data INTEGER NOT NULL DEFAULT 0 CHECK (trains_on_data IN (0, 1));
ALTER TABLE model_profiles ADD COLUMN non_commercial_only INTEGER NOT NULL DEFAULT 0 CHECK (non_commercial_only IN (0, 1));
ALTER TABLE model_profiles ADD COLUMN zero_data_retention INTEGER NOT NULL DEFAULT 0 CHECK (zero_data_retention IN (0, 1));

-- Off by default: a project must opt in before a trains_on_data profile may run its tasks.
ALTER TABLE dispatch_settings ADD COLUMN allow_training_free_tiers INTEGER NOT NULL DEFAULT 0 CHECK (allow_training_free_tiers IN (0, 1));
