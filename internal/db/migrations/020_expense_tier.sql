-- PTM-334: dispatch approval follows what a model costs, not how capable it is (spec §5.4).
-- expense_tier: 0 free, 1 (cheapest) to 5; NULL = unknown, which asks the user.
ALTER TABLE model_profiles ADD COLUMN expense_tier INTEGER CHECK (expense_tier BETWEEN 0 AND 5);

UPDATE model_profiles SET expense_tier = CASE model_slug || '/' || effort
    WHEN 'claude-haiku-5-5/low' THEN 1 WHEN 'claude-haiku-5-5/medium' THEN 1
    WHEN 'claude-haiku-5-5/high' THEN 1 WHEN 'claude-haiku-5-5/xhigh' THEN 1
    WHEN 'gemini-4-hydrogen/low' THEN 2 WHEN 'gemini-4-hydrogen/medium' THEN 2
    WHEN 'claude-sonnet-5-5/low' THEN 2 WHEN 'gemini-4-neon/low' THEN 2
    WHEN 'gemini-4-hydrogen/high' THEN 3 WHEN 'claude-sonnet-5-5/medium' THEN 3
    WHEN 'claude-sonnet-5-5/high' THEN 3 WHEN 'claude-opus-5-5/low' THEN 3
    WHEN 'gemini-4-neon/medium' THEN 3 WHEN 'gemini-4-carbon/low' THEN 3
    WHEN 'gemini-4-hydrogen/xhigh' THEN 4 WHEN 'claude-sonnet-5-5/xhigh' THEN 4
    WHEN 'claude-opus-5-5/medium' THEN 4 WHEN 'gemini-4-neon/high' THEN 4
    WHEN 'gemini-4-carbon/medium' THEN 4
    WHEN 'claude-opus-5-5/high' THEN 5 WHEN 'claude-opus-5-5/xhigh' THEN 5
    WHEN 'gemini-4-neon/xhigh' THEN 5 WHEN 'gemini-4-carbon/high' THEN 5
END
WHERE source = 'default';

-- approve_from_expense: runs at this tier or above need approval; 6 = never. A band line has
-- no expense equivalent, so every project starts at the default.
ALTER TABLE dispatch_settings ADD COLUMN approve_from_expense INTEGER NOT NULL DEFAULT 5
    CHECK (approve_from_expense BETWEEN 1 AND 6);
ALTER TABLE dispatch_settings DROP COLUMN approve_from_band;
