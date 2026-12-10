-- Money cost of token usage (PTM-331). model_prices holds list prices in US dollars per
-- million tokens: rows with no owner are the shipped defaults, a user's own rows override
-- them. model "*" prices every model of a provider. Most agents run on subscriptions, so
-- these give a list-price estimate; model_usage.charge_usd holds what a paid API actually
-- charged. model_usage.attempt_id ties usage to the attempt it counts towards.

CREATE TABLE model_prices (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  owner_id    INTEGER REFERENCES users(id) ON DELETE CASCADE,
  provider    TEXT NOT NULL DEFAULT '',
  model       TEXT NOT NULL,
  input       REAL NOT NULL DEFAULT 0 CHECK (input >= 0),
  output      REAL NOT NULL DEFAULT 0 CHECK (output >= 0),
  cache_write REAL NOT NULL DEFAULT 0 CHECK (cache_write >= 0),
  cache_read  REAL NOT NULL DEFAULT 0 CHECK (cache_read >= 0),
  updated_at  TEXT NOT NULL
);

CREATE UNIQUE INDEX idx_model_prices_slot ON model_prices(IFNULL(owner_id, 0), provider, model);

-- List prices as of 2026-12-10.
INSERT INTO model_prices(provider, model, input, output, cache_write, cache_read, updated_at) VALUES
  ('', 'claude-haiku-5-5',   0.1,  0.5,  0.125, 0.01,  '2026-12-10T00:00:00Z'),
  ('', 'claude-sonnet-5-5',  2,    10,   2.5,   0.1,   '2026-12-10T00:00:00Z'),
  ('', 'claude-opus-5-5',    4,    20,   5,     0.2,   '2026-12-10T00:00:00Z'),
  ('', 'claude-fable-5-2',   8,    40,   10,    0.2,   '2026-12-10T00:00:00Z'),
  ('', 'gemini-4-hydrogen',  1.5,  7.5,  1.5,   0.075, '2026-12-10T00:00:00Z'),
  ('', 'gemini-4-neon',      3,    15,   3,     0.15,  '2026-12-10T00:00:00Z'),
  ('', 'gemini-4-carbon',    4,    20,   4,     0.2,   '2026-12-10T00:00:00Z'),
  ('', 'gemini-4-argon',     4,    20,   4,     0.2,   '2026-12-10T00:00:00Z'),
  ('', 'gpt-6-luna',         0.1,  0.5,  0.125, 0.01,  '2026-12-10T00:00:00Z'),
  ('', 'gpt-6.1-sol',        2,    10,   2.5,   0.1,   '2026-12-10T00:00:00Z'),
  ('', 'gpt-6-astra',        10,   50,   12.5,  1,     '2026-12-10T00:00:00Z'),
  ('ollama', '*',            0,    0,    0,     0,     '2026-12-10T00:00:00Z');

ALTER TABLE model_usage ADD COLUMN charge_usd REAL CHECK (charge_usd >= 0);
ALTER TABLE model_usage ADD COLUMN attempt_id INTEGER REFERENCES task_attempts(id) ON DELETE SET NULL;

CREATE INDEX idx_model_usage_attempt ON model_usage(attempt_id);
