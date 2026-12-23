-- PTM-936: feedback used to live in a database of its own, ptm-feedback.db beside this one. Its
-- reports are copied into this one once; the row says that it happened.
CREATE TABLE feedback_import (
  id          INTEGER PRIMARY KEY CHECK (id = 1),
  entries     INTEGER NOT NULL,
  imported_at TEXT    NOT NULL
);
