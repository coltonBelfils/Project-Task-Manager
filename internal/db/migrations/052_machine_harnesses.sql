-- PTM-277: per-machine agent harness MCP status reported by ptm-link.
ALTER TABLE machines ADD COLUMN harnesses_json TEXT NOT NULL DEFAULT '[]';
