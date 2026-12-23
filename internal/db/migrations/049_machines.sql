-- PTM-982: one record per machine, and the addresses it connects from. machine_capabilities and
-- link_devices each described the user's computers and did not know of each other.

-- What each ptm-link machine can run, reported on connect and by periodic probes.
CREATE TABLE machines (
  owner_id         INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name             TEXT NOT NULL,
  os               TEXT NOT NULL DEFAULT '',
  arch             TEXT NOT NULL DEFAULT '',
  adapters_json    TEXT NOT NULL DEFAULT '[]',
  providers_json   TEXT NOT NULL DEFAULT '[]',
  repos_json       TEXT NOT NULL DEFAULT '[]',
  max_concurrency  INTEGER NOT NULL DEFAULT 1 CHECK (max_concurrency >= 0),
  dispatch_enabled INTEGER NOT NULL DEFAULT 0 CHECK (dispatch_enabled IN (0, 1)),
  updated_at       TEXT NOT NULL,
  disconnected_at  TEXT NOT NULL DEFAULT '', -- its last ptm-link stream closed; '' = connected, or never seen to leave
  PRIMARY KEY (owner_id, name)
) WITHOUT ROWID;

INSERT INTO machines(owner_id, name, os, arch, adapters_json, providers_json, repos_json, max_concurrency, dispatch_enabled, updated_at, disconnected_at)
SELECT owner_id, machine, os, arch, adapters_json, providers_json, repos_json, max_concurrency, dispatch_enabled, updated_at, disconnected_at
FROM machine_capabilities;

-- Where agents and ptm-link call from, to tell agents on a computer without ptm-link how to
-- install it. An address can be known before its machine: ptm-link may never have run there.
CREATE TABLE machine_addresses (
  owner_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  addr        TEXT NOT NULL,
  machine     TEXT NOT NULL DEFAULT '', -- machines.name of the ptm-link that last connected from here; '' = not known
  linked_at   TEXT NOT NULL DEFAULT '', -- ptm-link last connected from here; '' = never
  declined_at TEXT NOT NULL DEFAULT '', -- the user does not want ptm-link here; '' = not declined
  PRIMARY KEY (owner_id, addr)
) WITHOUT ROWID;

INSERT INTO machine_addresses(owner_id, addr, linked_at, declined_at)
SELECT owner_id, addr, COALESCE(linked_at, ''), COALESCE(declined_at, '') FROM link_devices;

DROP TABLE machine_capabilities;
DROP TABLE link_devices;
