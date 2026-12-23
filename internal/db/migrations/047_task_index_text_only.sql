-- PTM-926: tasks_au took a task out of the search index and put it back on every update, also
-- one of its status, version or claim. Now only an update that changes the indexed text does.
DROP TRIGGER tasks_au;
CREATE TRIGGER tasks_au AFTER UPDATE OF title, description, acceptance_criteria, resolution, needs_update_reason ON tasks
WHEN old.title IS NOT new.title OR old.description IS NOT new.description
  OR old.acceptance_criteria IS NOT new.acceptance_criteria OR old.resolution IS NOT new.resolution
  OR old.needs_update_reason IS NOT new.needs_update_reason
BEGIN
  INSERT INTO tasks_fts(tasks_fts, rowid, title, description, acceptance_criteria, resolution, needs_update_reason)
  VALUES ('delete', old.id, old.title, old.description, old.acceptance_criteria, old.resolution, old.needs_update_reason);
  INSERT INTO tasks_fts(rowid, title, description, acceptance_criteria, resolution, needs_update_reason)
  VALUES (new.id, new.title, new.description, new.acceptance_criteria, new.resolution, new.needs_update_reason);
END;
