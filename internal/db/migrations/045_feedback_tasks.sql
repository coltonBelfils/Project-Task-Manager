-- PTM-934: feedback about ptm becomes a task in ptm's own project that waits for the user's
-- review. While review is 'pending' the task's status is 'cancelled', so that nothing treats it
-- as work; accepting it makes it an ordinary todo task, rejecting it leaves it cancelled.
ALTER TABLE tasks ADD COLUMN review TEXT NOT NULL DEFAULT '' CHECK (review IN ('', 'pending'));
CREATE INDEX idx_tasks_review ON tasks(project_id) WHERE review != '';

-- What was reported, by whom and how often. task_id is NULL while no admin has the receiving
-- project. The task's text is for people; context is the reporter's client and last calls.
CREATE TABLE feedback (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id        INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  task_id        INTEGER REFERENCES tasks(id) ON DELETE CASCADE,
  author_role    TEXT    NOT NULL DEFAULT 'agent' CHECK (author_role IN ('agent','user')),
  author_name    TEXT    NOT NULL DEFAULT '',
  client_name    TEXT    NOT NULL DEFAULT '',
  client_version TEXT    NOT NULL DEFAULT '',
  project_key    TEXT    NOT NULL DEFAULT '',
  category       TEXT    NOT NULL CHECK (category IN
                   ('ergonomics','efficiency','missing_capability','docs','error_message','bug','praise','other')),
  tool           TEXT    NOT NULL DEFAULT '',
  severity       TEXT    NOT NULL DEFAULT 'medium' CHECK (severity IN ('low','medium','high')),
  summary        TEXT    NOT NULL,
  details        TEXT    NOT NULL DEFAULT '',
  suggestion     TEXT    NOT NULL DEFAULT '',
  example        TEXT    NOT NULL DEFAULT '',
  context        TEXT    NOT NULL DEFAULT '{}',
  count          INTEGER NOT NULL DEFAULT 1,
  created_at     TEXT    NOT NULL,
  updated_at     TEXT    NOT NULL
);
CREATE INDEX idx_feedback_user ON feedback(user_id, created_at);
CREATE INDEX idx_feedback_task ON feedback(task_id);
