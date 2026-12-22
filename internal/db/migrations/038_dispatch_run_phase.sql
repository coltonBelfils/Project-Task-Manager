-- PTM-865: what a dispatch run waits for, apart from why one failed. The phase replaces the error
-- codes LINK_UPDATING, REVIEWING, AWAITING_REVIEW and MERGE_QUEUED; meta_json (model.RunMeta)
-- replaces reading status notes; and each decision raised for a run has its own link.
ALTER TABLE dispatch_runs ADD COLUMN phase TEXT NOT NULL DEFAULT ''
  CHECK (phase IN ('', 'link_updating', 'reviewing', 'awaiting_review', 'merge_queued'));
ALTER TABLE dispatch_runs ADD COLUMN meta_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE dispatch_runs ADD COLUMN review_task_id INTEGER REFERENCES tasks(id) ON DELETE SET NULL;
ALTER TABLE dispatch_runs ADD COLUMN give_up_task_id INTEGER REFERENCES tasks(id) ON DELETE SET NULL;

UPDATE dispatch_runs SET review_task_id = approval_task_id, approval_task_id = NULL
 WHERE state = 'verifying' AND error_code = 'AWAITING_REVIEW';
UPDATE dispatch_runs SET phase = LOWER(error_code)
 WHERE (state = 'queued' AND error_code = 'LINK_UPDATING')
    OR (state = 'verifying' AND error_code IN ('REVIEWING', 'AWAITING_REVIEW'))
    OR (state = 'merging' AND error_code = 'MERGE_QUEUED');
UPDATE dispatch_runs SET error_code = ''
 WHERE error_code IN ('LINK_UPDATING', 'REVIEWING', 'AWAITING_REVIEW', 'MERGE_QUEUED');

UPDATE dispatch_runs SET meta_json = json_set(meta_json, '$.review_verdict', substr(status_note, length('verdict: ') + 1))
 WHERE role = 'consult' AND purpose = 'review'
   AND status_note IN ('verdict: approve', 'verdict: request_changes', 'verdict: defer');
UPDATE dispatch_runs SET meta_json = json_set(meta_json, '$.resumed_once', json('true'))
 WHERE status_note LIKE 'resumed after ptm-link restarted%' AND state NOT IN ('succeeded', 'failed', 'cancelled');
UPDATE dispatch_runs SET meta_json = json_set(meta_json, '$.offline_since', substr(status_note, length('machine offline since ') + 1))
 WHERE status_note LIKE 'machine offline since %' AND state NOT IN ('succeeded', 'failed', 'cancelled');
UPDATE dispatch_runs SET meta_json = json_set(meta_json, '$.merge_paused', json('true'))
 WHERE state = 'resolving_conflict';
-- "waiting for M to finish git.merge", or "... to reconnect and finish git.merge"
UPDATE dispatch_runs SET meta_json = json_set(meta_json, '$.await_command',
        (SELECT c.id FROM link_commands c WHERE c.run_id = dispatch_runs.id
            AND c.kind IN ('verify.run', 'git.merge', 'git.resume', 'runner.deliver') ORDER BY c.rowid DESC LIMIT 1))
 WHERE state IN ('verifying', 'merging') AND status_note LIKE 'waiting for % finish %'
   AND EXISTS (SELECT 1 FROM link_commands c WHERE c.run_id = dispatch_runs.id
            AND c.kind IN ('verify.run', 'git.merge', 'git.resume', 'runner.deliver'));

-- The open "how should it continue?" decision of a task belongs to its latest ended worker run.
UPDATE dispatch_runs SET give_up_task_id = (
        SELECT d.id FROM tasks t JOIN tasks d ON d.project_id = t.project_id AND d.kind = 'decision' AND d.owner_role = 'user'
           AND d.status NOT IN ('done', 'cancelled') AND d.title = 'Dispatch of ' || t.key || ' failed: how should it continue?'
         WHERE t.id = dispatch_runs.task_id ORDER BY d.id DESC LIMIT 1)
 WHERE role = 'worker' AND state = 'failed'
   AND id = (SELECT MAX(r.id) FROM dispatch_runs r WHERE r.task_id = dispatch_runs.task_id AND r.role = 'worker' AND r.state = 'failed');
