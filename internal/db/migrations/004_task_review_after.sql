-- Optional review date for externally blocked tasks (YYYY-MM-DD). Time-based deferral is a
-- block with a reason plus a review date; once the date passes the task is due for review.
ALTER TABLE tasks ADD COLUMN review_after TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_tasks_review_after ON tasks(project_id, review_after) WHERE review_after != '';
