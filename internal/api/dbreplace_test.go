package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ptm/internal/db"
	"ptm/internal/store"
)

func TestServerReopensReplacedDatabase(t *testing.T) { testServerReopensReplacedDatabase(t, false) }

// The store has one pooled connection. If something else holds it (a request, the
// data_version poller) when the replacement is noticed, it must still be dropped once it is
// returned, not go back to the pool bound to the old file for good (PTM-462 review).
func TestServerReopensReplacedDatabaseWhileItsConnectionIsBusy(t *testing.T) {
	testServerReopensReplacedDatabase(t, true)
}

func testServerReopensReplacedDatabase(t *testing.T, busy bool) {
	ctx := context.Background()
	dir := t.TempDir()
	open := func(name, project string) (*store.Store, string) {
		path := filepath.Join(dir, name)
		conn, err := db.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		st := store.NewLocal(conn)
		if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: project, Name: project}); err != nil {
			t.Fatal(err)
		}
		return st, path
	}
	st, path := open("live.db", "OLD")
	_, next := open("next.db", "NEW")

	srv := NewServer(st, nil)
	srv.noAuth = true
	closeWatch, err := srv.watchDBFile(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWatch()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	status := func(key string) int {
		resp, _ := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/projects/"+key, nil)
		return resp.StatusCode
	}
	if got := status("OLD"); got != http.StatusOK {
		t.Fatalf("before replace: OLD = %d", got)
	}

	// Same steps as PUT /v1/admin/db: rename over the live file, drop its journals.
	// next.db is still open here, so checkpoint it into the main file first.
	nextConn, err := db.Open(next)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nextConn.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	_ = nextConn.Close()
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(path + suffix)
	}

	if busy {
		c, err := st.DB().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		go func() { time.Sleep(200 * time.Millisecond); _ = c.Close() }()
	}
	for i := 0; i < 3; i++ { // the first request after the swap, and the ones after it
		if got := status("NEW"); got != http.StatusOK {
			t.Fatalf("request %d after replace: NEW = %d", i, got)
		}
		if got := status("OLD"); got != http.StatusNotFound {
			t.Fatalf("request %d after replace: OLD = %d", i, got)
		}
	}
}
