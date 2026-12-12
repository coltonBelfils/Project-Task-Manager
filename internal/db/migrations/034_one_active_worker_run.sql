-- PTM-447: at most one active worker dispatch run per task, enforced by the database, so two
-- concurrent Dispatch calls (or two processes) cannot both start one task. Consult runs
-- (failure diagnosis, PTM-318; reviews, PTM-428) run beside the worker and stay unconstrained.
-- Before the index can exist, any duplicates already present are resolved: the newest active
-- worker run of a task is kept and older ones are cancelled.
UPDATE dispatch_runs
   SET state = 'cancelled',
       status_note = 'cancelled by migration 034: a newer active worker run exists for this task',
       finished_at = CASE WHEN finished_at = '' THEN strftime('%Y-%m-%dT%H:%M:%fZ', 'now') ELSE finished_at END,
       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
 WHERE role = 'worker'
   AND state NOT IN ('succeeded', 'failed', 'cancelled')
   AND EXISTS (SELECT 1 FROM dispatch_runs newer
                WHERE newer.task_id = dispatch_runs.task_id
                  AND newer.role = 'worker'
                  AND newer.state NOT IN ('succeeded', 'failed', 'cancelled')
                  AND newer.id > dispatch_runs.id);
CREATE UNIQUE INDEX ux_dispatch_runs_one_active_worker ON dispatch_runs(task_id)
  WHERE role = 'worker' AND state NOT IN ('succeeded', 'failed', 'cancelled');
