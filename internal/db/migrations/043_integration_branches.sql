-- Parent tasks whose integration branch ptm-link made, and whether it waits to land (PTM-913).
CREATE TABLE integration_branches (
  task_id       INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
  machine       TEXT NOT NULL,             -- the ptm-link machine that has the branch
  repo_dir      TEXT NOT NULL DEFAULT '',  -- its main checkout there
  pending_since TEXT NOT NULL DEFAULT '',  -- when the task closed; '' while it is open
  tried_at      TEXT NOT NULL DEFAULT '',  -- the last attempt that could not land it
  note          TEXT NOT NULL DEFAULT ''   -- what it waits for
);

-- A trigger, so that nothing that closes a task can forget it: the web UI and the CLI are
-- processes of their own.
CREATE TRIGGER integration_branch_closed AFTER UPDATE OF status ON tasks
WHEN NEW.status = 'done' AND OLD.status <> 'done'
BEGIN
  UPDATE integration_branches SET pending_since = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), tried_at = '', note = ''
  WHERE task_id = NEW.id;
END;

CREATE TRIGGER integration_branch_reopened AFTER UPDATE OF status ON tasks
WHEN OLD.status = 'done' AND NEW.status <> 'done'
BEGIN
  UPDATE integration_branches SET pending_since = '', tried_at = '', note = '' WHERE task_id = NEW.id;
END;

-- The branches made so far, for the parents that are still open.
INSERT OR REPLACE INTO integration_branches(task_id, machine, repo_dir)
SELECT t.id, c.machine,
       COALESCE(NULLIF(CASE WHEN json_valid(c.result_json) THEN json_extract(c.result_json, '$.main_root') END, ''),
                json_extract(c.payload_json, '$.repo_dir'), '')
FROM link_commands c, json_each(c.payload_json, '$.ancestors') a
JOIN projects p ON p.owner_id = c.owner_id
JOIN tasks t ON t.project_id = p.id AND t.key = json_extract(a.value, '$.task_key')
WHERE c.kind IN ('git.branch', 'git.ensure_branches') AND c.status = 'succeeded' AND json_valid(c.payload_json)
  AND t.status NOT IN ('done', 'cancelled')
ORDER BY c.created_at, c.id;
