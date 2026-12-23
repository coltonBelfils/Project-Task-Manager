-- PTM-903: how the last check of a task's external wait (a pull request or Actions run) went, so
-- a wait nobody can check shows instead of staying blocked in silence. asked is 0 when there was
-- nobody to ask (no ptm-link connected); failures counts checks in a row that failed.
CREATE TABLE wait_checks (
  task_id       INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
  checked_at    TEXT NOT NULL,
  asked         INTEGER NOT NULL DEFAULT 1,
  error         TEXT NOT NULL DEFAULT '',
  failures      INTEGER NOT NULL DEFAULT 0,
  failing_since TEXT NOT NULL DEFAULT ''
);
-- A check belongs to the wait it was made for.
CREATE TRIGGER wait_checks_forget AFTER UPDATE OF wait_kind, wait_target ON tasks
WHEN new.wait_kind != old.wait_kind OR new.wait_target != old.wait_target
BEGIN
  DELETE FROM wait_checks WHERE task_id = new.id;
END;
