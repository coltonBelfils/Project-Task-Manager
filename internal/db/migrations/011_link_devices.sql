-- Network addresses of the user's computers, to tell agents on a computer without ptm-link
-- how to install it: at most once a day, and never once ptm-link has connected from there.
CREATE TABLE link_devices (
  owner_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  addr        TEXT NOT NULL,
  linked_at   TEXT, -- ptm-link connected from this address
  noticed_at  TEXT, -- an agent here was last told about ptm-link
  declined_at TEXT, -- the user does not want ptm-link here
  PRIMARY KEY (owner_id, addr)
) WITHOUT ROWID;
