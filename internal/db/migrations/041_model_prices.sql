-- PTM-904: list prices of models agents report that had none, in US dollars per million tokens
-- (standard rates, short prompts), read from the page named above each group on 2026-12-23. A
-- provider that has no separate cache-write price bills those tokens as input. A user's own
-- prices still override these.
INSERT OR REPLACE INTO model_prices(provider, model, input, output, cache_write, cache_read, updated_at) VALUES
  -- https://platform.claude.com/docs/en/about-claude/pricing (cache writes at the 5-minute rate)
  ('', 'claude-opus-5-6',          4,    20,   5,    0.2,  '2026-12-23T00:00:00Z'),
  ('', 'claude-sonnet-5-6',        2,    10,   2.5,  0.1,  '2026-12-23T00:00:00Z'),
  -- https://ai.google.dev/gemini-api/docs/pricing
  ('', 'gemini-3.5-flash-lite',    0.3,  2.5,  0.3,  0.03, '2026-12-23T00:00:00Z'),
  -- https://cloud.google.com/gemini-enterprise-agent-platform/generative-ai/pricing
  ('', 'gemini-3.5-flash',         1.5,  9,    1.5,  0.15, '2026-12-23T00:00:00Z'),
  -- https://console.groq.com/docs/model/openai/gpt-oss-20b
  ('groq', 'openai/gpt-oss-20b',   0.17, 0.36, 0.17, 0.09, '2026-12-23T00:00:00Z'),
  -- https://docs.mistral.ai/inference/pricing
  ('mistral', 'mistral-large-4',   0.7,  2.1,  0.7,  0.07, '2026-12-23T00:00:00Z'),
  -- https://docs.z.ai/guides/overview/pricing
  ('zai', 'glm-5.3-flash',         0.15, 0.5,  0.15, 0.03, '2026-12-23T00:00:00Z'),
  ('zai', 'glm-4.7-flash',         0,    0,    0,    0,    '2026-12-23T00:00:00Z'),
  ('zai', 'glm-4.5-flash',         0,    0,    0,    0,    '2026-12-23T00:00:00Z'),
  -- https://openrouter.ai/docs/guides/routing/routers/free-models-router
  ('openrouter', 'openrouter/free', 0,   0,    0,    0,    '2026-12-23T00:00:00Z'),
  -- https://openrouter.ai/docs/guides/routing/model-variants/free ("*:free": every free variant)
  ('openrouter', '*:free',         0,    0,    0,    0,    '2026-12-23T00:00:00Z');
