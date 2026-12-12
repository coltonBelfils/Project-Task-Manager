-- PTM-336/PTM-488: an optional one-line summary of a note (at most 160 characters), written by
-- whoever adds or updates it. A worker packet lists every active note it does not show in full
-- by its summary, or its title when there is none, within about 2 KB.
ALTER TABLE notes ADD COLUMN summary TEXT NOT NULL DEFAULT '';
