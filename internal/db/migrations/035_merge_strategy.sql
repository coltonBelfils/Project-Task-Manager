-- PTM-511: per-project merge strategy (PTM-472). 'direct' (the default) pushes the merged task
-- branch straight to its parent; 'pr' pushes the task branch and opens a pull request instead,
-- for repositories whose parent branch is protected.
ALTER TABLE team_settings ADD COLUMN merge_strategy TEXT NOT NULL DEFAULT 'direct'
  CHECK (merge_strategy IN ('direct', 'pr'));
-- What a self-clearing wait does to the task when it clears: '' unblocks it (as before),
-- 'done' completes it (a task waiting on its own pull request is done once the PR merges).
ALTER TABLE tasks ADD COLUMN wait_then TEXT NOT NULL DEFAULT '' CHECK (wait_then IN ('', 'done'));
