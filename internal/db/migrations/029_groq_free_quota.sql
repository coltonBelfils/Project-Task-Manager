-- PTM-431: Groq's free tier drops to 10 requests/minute and 100 requests/day per model from
-- 2026-12-14 (announced by email on 2026-12-01; token caps unchanged). The seeded groq profile
-- said 30 RPM and 1000 RPD, and seeding never rewrites an existing row, so lower it here. Only
-- a seeded row still carrying the old numbers changes: a quota the user edited is kept.
UPDATE model_profiles
SET capabilities_json = json_set(capabilities_json, '$.quota.rpm', 10, '$.quota.rpd', 100),
    updated_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
WHERE source = 'default' AND provider = 'groq' AND model_slug = 'openai/gpt-oss-20b'
  AND json_valid(capabilities_json)
  AND json_extract(capabilities_json, '$.quota.rpm') = 30
  AND json_extract(capabilities_json, '$.quota.rpd') = 1000;
