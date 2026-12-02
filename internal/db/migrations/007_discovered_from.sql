-- ptm:foreign-keys-off
-- Add discovered_from to task_references.relation_type CHECK constraint.
CREATE TABLE new_task_references (
  from_task_id   INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  to_task_id     INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  relation_type  TEXT NOT NULL DEFAULT 'related'
                 CHECK (relation_type IN ('related','see_also','supersedes','informed_by','duplicates','discovered_from')),
  note           TEXT NOT NULL DEFAULT '',
  created_at     TEXT NOT NULL,
  PRIMARY KEY (from_task_id, to_task_id, relation_type),
  CHECK (from_task_id != to_task_id)
);

INSERT INTO new_task_references(from_task_id, to_task_id, relation_type, note, created_at)
SELECT from_task_id, to_task_id, relation_type, note, created_at
FROM task_references;

DROP TABLE task_references;
ALTER TABLE new_task_references RENAME TO task_references;
CREATE INDEX IF NOT EXISTS idx_task_refs_to ON task_references(to_task_id);

CREATE TRIGGER task_refs_same_owner_ins BEFORE INSERT ON task_references
WHEN (SELECT owner_id FROM task_owners WHERE task_id = NEW.from_task_id)
     IS NOT (SELECT owner_id FROM task_owners WHERE task_id = NEW.to_task_id)
BEGIN SELECT RAISE(ABORT, 'ptm: reference crosses owners'); END;

CREATE TRIGGER task_refs_same_owner_upd BEFORE UPDATE ON task_references
WHEN (SELECT owner_id FROM task_owners WHERE task_id = NEW.from_task_id)
     IS NOT (SELECT owner_id FROM task_owners WHERE task_id = NEW.to_task_id)
BEGIN SELECT RAISE(ABORT, 'ptm: reference crosses owners'); END;
