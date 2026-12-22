-- The user who linked task_ref, whose tasks it names: task keys are unique per user only
-- (PTM-828). 0 on links made before this column; those are taken to be the author's.
ALTER TABLE feedback ADD COLUMN task_user_id INTEGER NOT NULL DEFAULT 0;
