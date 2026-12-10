-- Add optional executable verification commands and file-scope check policy to tasks.
ALTER TABLE tasks
  ADD COLUMN verify_cmds TEXT NOT NULL DEFAULT '[]';

ALTER TABLE tasks
  ADD COLUMN file_scope_policy TEXT NOT NULL DEFAULT ''
  CHECK (file_scope_policy IN ('', 'off', 'warn', 'strict'));
