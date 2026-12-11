package db

import (
	"path/filepath"
	"testing"
)

// PTM-431: migration 029 lowers the seeded Groq free quota to 10 RPM / 100 RPD, but only on a
// seeded row still carrying the old 30 / 1000; a quota the user edited is left alone.
func TestMigration029LowersUntouchedGroqQuota(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre029.db")
	conn := openRawAt(t, path, 28)
	now := "2026-12-10T00:00:00Z"
	old := `{"quota":{"rpm":30,"rpd":1000,"tpm":8000,"tpd":200000,"reset":"UTC","cooldown_scope":"per_model"}}`
	edited := `{"quota":{"rpm":30,"rpd":500,"tpm":8000,"tpd":200000,"reset":"UTC","cooldown_scope":"per_model"}}`
	mustExec(t, conn, `INSERT INTO users(id, handle, created_at, updated_at) VALUES (2, 'bob', ?, ?)`, now, now)
	ins := `INSERT INTO model_profiles(owner_id, band, provider, model_slug, capabilities_json, source, created_at, updated_at)
		VALUES (?, 1, ?, ?, ?, ?, ?, ?)`
	mustExec(t, conn, ins, 1, "groq", "openai/gpt-oss-20b", old, "default", now, now)
	mustExec(t, conn, ins, 2, "groq", "openai/gpt-oss-20b", edited, "default", now, now)
	mustExec(t, conn, ins, 2, "groq", "llama-x", old, "user", now, now)
	_ = conn.Close()

	conn2, err := Open(path)
	if err != nil {
		t.Fatalf("Open (migrate to latest): %v", err)
	}
	defer conn2.Close()
	q := func(owner int, slug, field string) int {
		return scalar[int](t, conn2, `SELECT json_extract(capabilities_json, '$.quota.`+field+`') FROM model_profiles WHERE owner_id = ? AND model_slug = ?`, owner, slug)
	}
	for _, c := range []struct {
		owner       int
		slug, field string
		want        int
	}{
		{1, "openai/gpt-oss-20b", "rpm", 10}, {1, "openai/gpt-oss-20b", "rpd", 100},
		{1, "openai/gpt-oss-20b", "tpm", 8000}, {1, "openai/gpt-oss-20b", "tpd", 200000},
		{2, "openai/gpt-oss-20b", "rpm", 30}, {2, "openai/gpt-oss-20b", "rpd", 500},
		{2, "llama-x", "rpm", 30}, {2, "llama-x", "rpd", 1000},
	} {
		if got := q(c.owner, c.slug, c.field); got != c.want {
			t.Errorf("owner %d %s %s = %d, want %d", c.owner, c.slug, c.field, got, c.want)
		}
	}
	if got := scalar[string](t, conn2, `SELECT json_extract(capabilities_json, '$.quota.cooldown_scope') FROM model_profiles WHERE owner_id = 1`); got != "per_model" {
		t.Errorf("cooldown_scope = %q, want per_model", got)
	}
}
