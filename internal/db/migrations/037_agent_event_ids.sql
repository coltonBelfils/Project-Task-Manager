-- PTM-963: ids of the agent reports whose token counts were recorded. ptm-link repeats a report
-- whose reply it never got; the same id again adds nothing. Rows go after a week.
CREATE TABLE agent_event_ids (
  owner_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  id         TEXT NOT NULL,
  created_at TEXT NOT NULL,
  PRIMARY KEY (owner_id, id)
) WITHOUT ROWID;
CREATE INDEX idx_agent_event_ids_created ON agent_event_ids(created_at);
