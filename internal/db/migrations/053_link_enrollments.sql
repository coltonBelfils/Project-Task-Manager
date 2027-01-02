-- PTM-1017: device-code enrollment for ptm-link (mint-on-claim; no plaintext tokens stored).
CREATE TABLE link_enrollments (
  id                  INTEGER PRIMARY KEY AUTOINCREMENT,
  user_code           TEXT NOT NULL UNIQUE,
  poll_token_hash     TEXT NOT NULL UNIQUE,
  machine             TEXT NOT NULL,
  os                  TEXT NOT NULL DEFAULT '',
  arch                TEXT NOT NULL DEFAULT '',
  client_addr         TEXT NOT NULL DEFAULT '',
  status              TEXT NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'approved', 'denied', 'claimed', 'expired')),
  approved_by_user_id INTEGER REFERENCES users(id) ON DELETE CASCADE,
  token_name          TEXT NOT NULL DEFAULT '',
  issued_token_id     INTEGER REFERENCES api_tokens(id) ON DELETE SET NULL,
  created_at          TEXT NOT NULL,
  expires_at          TEXT NOT NULL,
  decided_at          TEXT NOT NULL DEFAULT '',
  claimed_at          TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_link_enrollments_status_expires ON link_enrollments(status, expires_at);
CREATE INDEX idx_link_enrollments_addr_created ON link_enrollments(client_addr, created_at);
