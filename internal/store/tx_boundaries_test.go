package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"

	"ptm/internal/model"
)

// sqlCounter is a SQLite driver connection that counts what the store asks of it.
type sqlCounter struct {
	dsn string

	mu      sync.Mutex
	writeTx int
	queries []string
}

func (c *sqlCounter) Driver() driver.Driver { return &sqlite.Driver{} }

func (c *sqlCounter) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &countedConn{sqliteConn: conn.(sqliteConn), c: c}, nil
}

type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.QueryerContext
	driver.ExecerContext
}

type countedConn struct {
	sqliteConn
	c *sqlCounter
}

func (c *countedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if !opts.ReadOnly {
		c.c.mu.Lock()
		c.c.writeTx++
		c.c.mu.Unlock()
	}
	return c.sqliteConn.BeginTx(ctx, opts)
}

func (c *countedConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.c.mu.Lock()
	c.c.queries = append(c.c.queries, q)
	c.c.mu.Unlock()
	return c.sqliteConn.QueryContext(ctx, q, args)
}

// ExecContext counts a write outside a transaction as a write transaction of its own.
func (c *countedConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.c.mu.Lock()
	c.c.writeTx++
	c.c.mu.Unlock()
	return c.sqliteConn.ExecContext(ctx, q, args)
}

// during runs f and returns the write transactions and writes it made, and its queries that
// contain match.
func (c *sqlCounter) during(f func(), match string) (writes, matching int) {
	c.mu.Lock()
	c.writeTx, c.queries = 0, nil
	c.mu.Unlock()
	f()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, q := range c.queries {
		if strings.Contains(q, match) {
			matching++
		}
	}
	return c.writeTx, matching
}

func openCountedDB(t *testing.T) (*sql.DB, *sqlCounter) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "counted.db")
	_ = openTestDB(t, path).Close()
	c := &sqlCounter{dsn: path + "?_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)&_txlock=immediate"}
	conn := sql.OpenDB(c)
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })
	return conn, c
}

// Reads that happen on every request must not take the write lock (PTM-862).
func TestHotReadsOpenNoWriteTransaction(t *testing.T) {
	conn, c := openCountedDB(t)
	ctx := context.Background()
	s := NewLocal(conn)
	list := func() {
		ps, err := s.ListModelProfiles(ctx, ModelProfileFilter{})
		if err != nil || len(ps) != len(seedProfiles()) {
			t.Fatalf("ListModelProfiles: %d profiles, %v", len(ps), err)
		}
	}
	if n, _ := c.during(list, ""); n == 0 {
		t.Fatal("the first ListModelProfiles seeds the ladder, which is a write")
	}
	if n, _ := c.during(list, ""); n != 0 {
		t.Errorf("a warm ListModelProfiles made %d writes", n)
	}
	// A default an older ladder did not have (a new rung) is still added.
	for _, q := range []string{`DELETE FROM model_profiles WHERE id = (SELECT MIN(id) FROM model_profiles)`,
		`UPDATE model_ladder_state SET version = 'older'`} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	list()

	acc := NewAccounts(conn)
	now := time.Now()
	acc.now = func() time.Time { return now }
	admin, err := acc.UserByID(ctx, LocalUserID)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := acc.CreateToken(ctx, admin, "local", CreateTokenInput{Name: "t"})
	if err != nil {
		t.Fatal(err)
	}
	auth := func() {
		if _, err := acc.Authenticate(ctx, tok.Token); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := c.during(auth, ""); n != 1 {
		t.Errorf("the first use of a token made %d writes, want 1", n)
	}
	if n, _ := c.during(auth, ""); n != 0 {
		t.Errorf("using the token again made %d writes", n)
	}
	now = now.Add(lastUsedGranularity)
	if n, _ := c.during(auth, ""); n != 1 {
		t.Errorf("after lastUsedGranularity: %d writes, want 1", n)
	}
}

// Pricing a list of attempts reads their usage with one query, and prices each as before.
func TestPriceAttemptsIsOneQuery(t *testing.T) {
	conn, c := openCountedDB(t)
	ctx := context.Background()
	s := NewLocal(conn)
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "RV", Name: "Review"}); err != nil {
		t.Fatal(err)
	}
	runAttempts(t, s, ctx, 3, haiku, "low", 1_000_000) // priced from telemetry
	rows := []struct {
		attempt       int
		provider, mdl string
		out           int
		charge        any
	}{
		{1, "claude", haiku, 1_000_000, nil},
		{1, "claude", sonnet, 1_000_000, nil},
		{2, "openrouter", "some/model", 5, 0.25},
	}
	atts, err := s.ListProjectAttempts(ctx, "RV", false, 0)
	if err != nil || len(atts) != 3 {
		t.Fatalf("attempts %+v, %v", atts, err)
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM model_usage WHERE attempt_id != ?`, atts[0].ID); err != nil {
		t.Fatal(err) // the rows below stand for what these attempts used
	}
	for _, r := range rows {
		if _, err := conn.ExecContext(ctx, `INSERT INTO model_usage(project_id, day, attempt_id, provider, model, output_tokens, charge_usd, updated_at)
			VALUES (?, '2026-12-11', ?, ?, ?, ?, ?, '2026-12-11T10:00:00Z')`, atts[r.attempt].ProjectID, atts[r.attempt].ID, r.provider, r.mdl, r.out, r.charge); err != nil {
			t.Fatal(err)
		}
	}
	_, n := c.during(func() { atts, err = s.ListProjectAttempts(ctx, "RV", false, 0) }, "model_usage")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d queries over model_usage for 3 attempts, want 1", n)
	}
	wantCost(t, "from telemetry", atts[0].CostUSD, atts[0].CostBasis, model.CostEstimate, 0.5)
	wantCost(t, "two models", atts[1].CostUSD, atts[1].CostBasis, model.CostEstimate, 10.5)
	wantCost(t, "charged", atts[2].CostUSD, atts[2].CostBasis, model.CostReported, 0.25)
}

// Checking a proposed dependency or move leaves the cached graph as it was, so it can be shared.
func TestValidateCombinedGraphLeavesGraphUnchanged(t *testing.T) {
	s, ctx := setupProject(t)
	epic := add(t, s, ctx, CreateTaskInput{Title: "Epic"})
	other := add(t, s, ctx, CreateTaskInput{Title: "Other epic"})
	a := add(t, s, ctx, CreateTaskInput{Title: "A", ParentRef: epic.Key})
	b := add(t, s, ctx, CreateTaskInput{Title: "B", ParentRef: epic.Key})
	c := add(t, s, ctx, CreateTaskInput{Title: "C", ParentRef: epic.Key, DependsOn: []string{a.Key}})
	err := s.withTx(ctx, func(tx *Tx) error {
		g, err := loadGraphTx(ctx, tx)
		if err != nil {
			return err
		}
		tx.graph = nil
		want, err := loadGraphTx(ctx, tx) // an independent copy
		if err != nil {
			return err
		}
		tx.graph = g
		for name, check := range map[string]func() error{
			"dependency":  func() error { return validateCombinedGraphTx(ctx, tx, &[2]int64{c.ID, b.ID}, nil) },
			"move":        func() error { return validateCombinedGraphTx(ctx, tx, nil, &[2]int64{a.ID, other.ID}) },
			"to the top":  func() error { return validateCombinedGraphTx(ctx, tx, nil, &[2]int64{b.ID, 0}) },
			"refused dep": func() error { _ = validateCombinedGraphTx(ctx, tx, &[2]int64{a.ID, c.ID}, nil); return nil },
		} {
			if err := check(); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if !reflect.DeepEqual(g, want) {
				t.Fatalf("%s: the check changed the graph it was given", name)
			}
			if tx.graph != g {
				t.Errorf("%s: the check dropped the cached graph", name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Two copies of one graph do not write into each other's lists.
func TestGraphClonesAreIndependent(t *testing.T) {
	children := append(make([]int64, 0, 8), 2, 3) // spare room, as a list built by append has
	parent := int64(1)
	g := &graphSnapshot{byID: map[int64]lightTask{1: {id: 1}, 2: {id: 2, parentID: &parent}, 3: {id: 3, parentID: &parent}, 4: {id: 4}, 5: {id: 5}},
		childrenOf: map[int64][]int64{1: children}, depsOf: map[int64][]int64{}, dependentsOf: map[int64][]int64{}}
	a, b := g.clone(), g.clone()
	a.setParent(4, 1)
	b.setParent(5, 1)
	b.setParent(2, 0)
	for name, c := range map[string]struct{ got, want []int64 }{
		"first copy":  {a.childrenOf[1], []int64{2, 3, 4}},
		"second copy": {b.childrenOf[1], []int64{3, 5}},
		"original":    {g.childrenOf[1], []int64{2, 3}},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s: children %v, want %v", name, c.got, c.want)
		}
	}
	if g.byID[2].parentID == nil || g.byID[4].parentID != nil || b.byID[2].parentID != nil {
		t.Error("a copy's parents are the original's")
	}
}

// WriteVersion moves with every committed write of any Store on the same database handle, and
// only then.
func TestWriteVersionCountsCommittedWrites(t *testing.T) {
	s, ctx := setupProject(t)
	other := ForUser(s.DB(), s.UserID())
	v := s.WriteVersion()
	step := func(what string, moved bool) {
		t.Helper()
		got := other.WriteVersion()
		if (got != v) != moved || got != s.WriteVersion() {
			t.Errorf("%s: version %d -> %d (other store %d)", what, v, s.WriteVersion(), got)
		}
		v = got
	}
	add(t, s, ctx, CreateTaskInput{Title: "A"})
	step("a write", true)
	if _, err := s.ListTasks(ctx, ListTasksFilter{ProjectKey: "RV"}); err != nil {
		t.Fatal(err)
	}
	step("a read", false)
	_ = s.RunInTx(ctx, func(ctx context.Context) error {
		add(t, s, ctx, CreateTaskInput{Title: "B"})
		return context.Canceled
	})
	step("a write that rolled back", false)
	_ = s.RunInTx(ctx, func(ctx context.Context) error {
		add(t, s, ctx, CreateTaskInput{Title: "C"})
		if s.WriteVersion() != v {
			t.Error("the version moved before the commit")
		}
		return nil
	})
	step("a grouped write", true)

	acc := NewAccounts(s.DB())
	admin, err := acc.UserByID(ctx, s.UserID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.CreateUser(ctx, admin, CreateUserInput{Handle: "carol"}); err != nil {
		t.Fatal(err)
	}
	step("a write to the accounts", true)

	unrelated, _ := setupProject(t)
	before := unrelated.WriteVersion()
	add(t, s, ctx, CreateTaskInput{Title: "D"})
	if unrelated.WriteVersion() != before {
		t.Error("a write to one database moved another's version")
	}
}
