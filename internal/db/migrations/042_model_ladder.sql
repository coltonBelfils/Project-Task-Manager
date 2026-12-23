-- PTM-920: a changed default ladder reaches users who already have the old one.
-- seed_json is what ptm last seeded a default profile with; a field that differs from it was
-- changed by the user or by recalibration and is kept. '' marks a row that is the user's.
ALTER TABLE model_profiles ADD COLUMN seed_json TEXT NOT NULL DEFAULT '';

-- The ladder each user's default profiles were last brought to (a hash of it).
CREATE TABLE model_ladder_state (
  owner_id   INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  version    TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

-- What each new ladder changed in a user's profiles.
CREATE TABLE model_ladder_changes (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  owner_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  version    TEXT NOT NULL,
  provider   TEXT NOT NULL,
  model_slug TEXT NOT NULL,
  effort     TEXT NOT NULL DEFAULT '',
  change     TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE INDEX idx_model_ladder_changes_owner ON model_ladder_changes(owner_id, id);

-- Every default profile so far came from this ladder. Never edit it: it is history.
-- seeds
WITH seeds(j) AS (VALUES
  ('{"provider":"claude","model":"claude-haiku-5-5","effort":"low","band":1,"priority":10,"cost_weight":0.25,"expense_tier":1,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"claude","model":"claude-haiku-5-5","effort":"medium","band":1,"priority":10,"cost_weight":0.5,"expense_tier":1,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"claude","model":"claude-haiku-5-5","effort":"high","band":2,"priority":10,"cost_weight":0.75,"expense_tier":1,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"claude","model":"claude-haiku-5-5","effort":"xhigh","band":2,"priority":10,"cost_weight":1.25,"expense_tier":1,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"gemini-4-hydrogen","effort":"low","band":2,"priority":10,"cost_weight":3.75,"expense_tier":2,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"claude","model":"claude-sonnet-5-5","effort":"low","band":3,"priority":10,"cost_weight":5,"expense_tier":2,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"claude-sonnet-5-5","effort":"low","band":3,"priority":10,"cost_weight":5,"expense_tier":2,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"gemini-4-hydrogen","effort":"medium","band":3,"priority":10,"cost_weight":7.5,"expense_tier":2,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"claude","model":"claude-sonnet-5-5","effort":"medium","band":4,"priority":10,"cost_weight":10,"expense_tier":3,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"claude-sonnet-5-5","effort":"medium","band":4,"priority":10,"cost_weight":10,"expense_tier":3,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"gemini-4-hydrogen","effort":"high","band":4,"priority":10,"cost_weight":11.25,"expense_tier":3,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"claude","model":"claude-sonnet-5-5","effort":"high","band":5,"priority":10,"cost_weight":15,"expense_tier":3,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"claude-sonnet-5-5","effort":"high","band":5,"priority":10,"cost_weight":15,"expense_tier":3,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"claude","model":"claude-opus-5-5","effort":"low","band":5,"priority":10,"cost_weight":10,"expense_tier":3,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"claude-opus-5-5","effort":"low","band":5,"priority":10,"cost_weight":10,"expense_tier":3,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"gemini-4-hydrogen","effort":"xhigh","band":5,"priority":10,"cost_weight":18.75,"expense_tier":4,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"gemini-4-neon","effort":"low","band":5,"priority":10,"cost_weight":7.5,"expense_tier":2,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"claude","model":"claude-sonnet-5-5","effort":"xhigh","band":6,"priority":10,"cost_weight":25,"expense_tier":4,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"claude","model":"claude-opus-5-5","effort":"medium","band":6,"priority":10,"cost_weight":20,"expense_tier":4,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"claude-opus-5-5","effort":"medium","band":6,"priority":10,"cost_weight":20,"expense_tier":4,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"gemini-4-neon","effort":"medium","band":6,"priority":10,"cost_weight":15,"expense_tier":3,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"claude","model":"claude-opus-5-5","effort":"high","band":7,"priority":10,"cost_weight":30,"expense_tier":5,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"claude-opus-5-5","effort":"high","band":7,"priority":10,"cost_weight":30,"expense_tier":5,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"gemini-4-neon","effort":"high","band":7,"priority":10,"cost_weight":22.5,"expense_tier":4,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"claude","model":"claude-opus-5-5","effort":"xhigh","band":8,"priority":10,"cost_weight":50,"expense_tier":5,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"gemini-4-neon","effort":"xhigh","band":8,"priority":10,"cost_weight":37.5,"expense_tier":5,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"gemini-4-carbon","effort":"low","band":8,"priority":10,"cost_weight":10,"expense_tier":3,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"gemini-4-carbon","effort":"medium","band":8,"priority":10,"cost_weight":20,"expense_tier":4,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"antigravity","model":"gemini-4-carbon","effort":"high","band":9,"priority":10,"cost_weight":30,"expense_tier":5,"capabilities":{},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"groq","model":"openai/gpt-oss-20b","effort":"","band":1,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_model","reset":"UTC","rpd":100,"rpm":10,"tpd":200000,"tpm":8000}},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"nvidia","model":"nvidia/nemotron-3.5-lightning-30b-a3b","effort":"","band":1,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_org","reset":"UTC","rpm":40}},"enabled":true,"trains_on_data":false,"non_commercial_only":true,"zero_data_retention":false}'),
  ('{"provider":"zai","model":"glm-4.5-flash","effort":"","band":1,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_model","reset":"UTC"}},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"openrouter","model":"openrouter/free","effort":"","band":1,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_org","reset":"UTC","rpd":50,"rpm":20}},"enabled":true,"trains_on_data":true,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"gemini","model":"gemini-3.5-flash-lite","effort":"","band":2,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_org","reset":"America/Los_Angeles","rpd":1000,"rpm":15,"tpm":250000}},"enabled":true,"trains_on_data":true,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"nvidia","model":"z-ai/glm-5.3-flash","effort":"","band":2,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_org","reset":"UTC","rpm":40}},"enabled":true,"trains_on_data":false,"non_commercial_only":true,"zero_data_retention":false}'),
  ('{"provider":"zai","model":"glm-4.7-flash","effort":"","band":2,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_model","reset":"UTC"}},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"sambanova","model":"gemma-4-31B-it","effort":"","band":2,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_org","reset":"UTC","rpd":20,"rpm":20,"tpd":200000}},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"gemini","model":"gemini-3.5-flash","effort":"","band":3,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_org","reset":"America/Los_Angeles","rpd":250,"rpm":10,"tpm":250000}},"enabled":true,"trains_on_data":true,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"nvidia","model":"mistralai/mistral-large-4-1t-a52b","effort":"","band":3,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_org","reset":"UTC","rpm":40}},"enabled":true,"trains_on_data":false,"non_commercial_only":true,"zero_data_retention":false}'),
  ('{"provider":"sambanova","model":"gpt-oss-120b","effort":"","band":3,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_org","reset":"UTC","rpd":20,"rpm":20,"tpd":200000}},"enabled":true,"trains_on_data":false,"non_commercial_only":false,"zero_data_retention":false}'),
  ('{"provider":"openai","model":"gpt-6-luna","effort":"","band":3,"priority":5,"cost_weight":0,"expense_tier":0,"capabilities":{"quota":{"cooldown_scope":"per_org","reset":"UTC","tpd":10000000}},"enabled":false,"trains_on_data":true,"non_commercial_only":false,"zero_data_retention":false}'))
UPDATE model_profiles SET seed_json = (SELECT j FROM seeds WHERE j ->> '$.provider' = provider
    AND j ->> '$.model' = model_slug AND j ->> '$.effort' = effort)
WHERE source = 'default' AND EXISTS (SELECT 1 FROM seeds WHERE j ->> '$.provider' = provider
    AND j ->> '$.model' = model_slug AND j ->> '$.effort' = effort);
