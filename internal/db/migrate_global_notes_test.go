package db

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMigration051GlobalNotes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre051.db")
	conn := openRawAt(t, path, 50)
	const now = "2026-12-30T00:00:00Z"
	mustExec(t, conn, `INSERT INTO users(id, handle, created_at, updated_at) VALUES (2, 'alice', ?, ?), (3, 'bob', ?, ?)`, now, now, now, now)
	mustExec(t, conn, `INSERT INTO projects(id, owner_id, key, slug, name, next_task_num, created_at, updated_at) VALUES (1, 2, 'AL', 'al', 'Alice', 1, ?, ?), (2, 3, 'BO', 'bo', 'Bob', 1, ?, ?)`, now, now, now, now)
	mustExec(t, conn, `INSERT INTO notes(id, project_id, title, summary, body, tags, file_refs, pinned, archived, user_id, author_role, author_name, created_at, updated_at)
		VALUES (10, 1, 'Alice note', 'sum', 'body', '["go"]', '["a.go"]', 1, 0, 2, 'user', 'alice', ?, ?)`, now, now)
	_ = conn.Close()

	conn2, err := Open(path)
	if err != nil {
		t.Fatalf("Open (migrate to latest): %v", err)
	}
	defer conn2.Close()

	var projectID, ownerID, pinned, archived, customized int64
	var audience, builtinKey, title, summary, body string
	if err := conn2.QueryRow(`SELECT project_id, owner_id, audience, builtin_key, customized, title, summary, body, pinned, archived FROM notes WHERE id = 10`).
		Scan(&projectID, &ownerID, &audience, &builtinKey, &customized, &title, &summary, &body, &pinned, &archived); err != nil {
		t.Fatalf("read migrated note: %v", err)
	}
	if projectID != 1 || ownerID != 2 || audience != "all" || builtinKey != "" || customized != 0 || title != "Alice note" || summary != "sum" || body != "body" || pinned != 1 || archived != 0 {
		t.Fatalf("unexpected migrated note: project=%d owner=%d aud=%q builtin=%q custom=%d title=%q", projectID, ownerID, audience, builtinKey, customized, title)
	}

	// Global note (project_id IS NULL) is allowed.
	mustExec(t, conn2, `INSERT INTO notes(id, project_id, owner_id, audience, builtin_key, title, created_at, updated_at) VALUES (20, NULL, 2, 'lead', 'engineering-craft', 'Craft', ?, ?)`, now, now)

	// Cross-owner project note must be rejected.
	if _, err := conn2.Exec(`INSERT INTO notes(project_id, owner_id, title, created_at, updated_at) VALUES (1, 3, 'bad', ?, ?)`, now, now); err == nil || !strings.Contains(err.Error(), "owner") {
		t.Fatalf("expected owner mismatch trigger error, got %v", err)
	}

	// Same-owner override succeeds; cross-owner override aborts; deleting note cascades override.
	mustExec(t, conn2, `INSERT INTO project_note_overrides(project_id, note_id, muted, updated_at) VALUES (1, 20, 1, ?)`, now)
	if _, err := conn2.Exec(`INSERT INTO project_note_overrides(project_id, note_id, muted, updated_at) VALUES (2, 20, 1, ?)`, now); err == nil || !strings.Contains(err.Error(), "crosses owners") {
		t.Fatalf("expected cross-owner override trigger error, got %v", err)
	}
	mustExec(t, conn2, `DELETE FROM notes WHERE id = 20`)
	var left int
	if err := conn2.QueryRow(`SELECT COUNT(*) FROM project_note_overrides`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("expected override cascade delete, got %d rows", left)
	}
}
