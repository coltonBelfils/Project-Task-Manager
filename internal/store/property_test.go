package store

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/db"
	"ptm/internal/model"
)

// checkGraph asserts what must hold after any sequence of operations.
func checkGraph(t *testing.T, s *Store, trace []string) {
	t.Helper()
	tasks, err := s.ListTasks(t.Context(), ListTasksFilter{ProjectKey: "RV"})
	if err != nil {
		t.Fatal(err)
	}
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nafter: %v", fmt.Sprintf(format, args...), trace)
	}
	byKey := map[string]model.Task{}
	waits := map[string][]string{} // a task waits for its dependencies and, as a parent, its subtasks
	total, done, open := map[string]int{}, map[string]int{}, map[string]int{}
	for _, tk := range tasks {
		byKey[tk.Key] = tk
	}
	for _, tk := range tasks {
		d := status(t, s, t.Context(), tk.Key)
		if !tk.Status.IsTerminal() {
			for _, dep := range d.Dependencies {
				if dep.Status != model.StatusDone { // a cancelled prerequisite still blocks
					waits[tk.Key] = append(waits[tk.Key], dep.Key)
				}
			}
		}
		if tk.ParentKey != "" {
			if tk.Status != model.StatusCancelled {
				total[tk.ParentKey]++ // cancelled subtasks do not count
			}
			switch {
			case tk.Status == model.StatusDone:
				done[tk.ParentKey]++
			case !tk.Status.IsTerminal():
				open[tk.ParentKey]++
				waits[tk.ParentKey] = append(waits[tk.ParentKey], tk.Key)
			}
		}
	}
	for _, tk := range tasks {
		if tk.ChildrenDone != done[tk.Key] || tk.ChildrenOpen != open[tk.Key] || tk.IsLeaf != (total[tk.Key] == 0) {
			fail("%s rollup is done=%d open=%d leaf=%v, want done=%d open=%d of %d", tk.Key, tk.ChildrenDone, tk.ChildrenOpen, tk.IsLeaf, done[tk.Key], open[tk.Key], total[tk.Key])
		}
		if tk.Status.IsTerminal() && open[tk.Key] > 0 {
			fail("%s is %s with open subtasks", tk.Key, tk.Status)
		}
		if tk.EffectiveState == model.EffectiveReady && len(waits[tk.Key]) > 0 {
			fail("%s is ready but waits for %v", tk.Key, waits[tk.Key])
		}
		if tk.NeedsUpdate && tk.NeedsUpdateReason == "" {
			fail("%s needs an update without a reason", tk.Key)
		}
	}
	state := map[string]int{}
	var visit func(string)
	visit = func(k string) {
		if state[k] == 1 {
			fail("cycle through %s", k)
		}
		if state[k] == 2 {
			return
		}
		state[k] = 1
		for _, n := range waits[k] {
			visit(n)
		}
		state[k] = 2
	}
	for k := range byKey {
		visit(k)
	}
}

// runRandomOps applies random operations. Most may be refused; the graph must stay sound.
func runRandomOps(t *testing.T, seed int64, steps int) {
	s, ctx := setupProject(t)
	r := rand.New(rand.NewSource(seed))
	trace := []string{fmt.Sprintf("seed %d", seed)}
	n := 0
	pick := func() string { return fmt.Sprintf("RV-%d", 1+r.Intn(n)) }
	for i := 0; i < steps; i++ {
		op := r.Intn(12)
		if n < 4 {
			op = 0
		}
		var a, b string
		if n > 0 {
			a, b = pick(), pick()
		}
		var err error
		switch op {
		case 0:
			in := CreateTaskInput{ProjectKey: "RV", Title: "t"}
			if n > 0 && r.Intn(2) == 0 {
				in.ParentRef = a
			}
			if _, err = s.CreateTask(ctx, in); err == nil {
				n++
			}
		case 1:
			_, err = s.MoveTask(ctx, "", a, b, agent, "")
		case 2:
			_, err = s.MoveTask(ctx, "", a, "none", agent, "")
		case 3, 4:
			_, _, err = s.AddDependency(ctx, "", a, b, agent, "")
		case 5:
			_, _, err = s.RemoveDependency(ctx, "", a, b, agent, "")
		case 6, 7:
			_, err = s.CompleteTask(ctx, "", a, "ok", false, r.Intn(3) == 0, r.Intn(2) == 0, agent, "")
		case 8:
			_, _, err = s.CancelTask(ctx, "", a, "no", r.Intn(2) == 0, agent, "")
		case 9:
			_, err = s.ReopenTask(ctx, "", a, agent, "")
		case 10:
			_, err = s.FlagNeedsUpdate(ctx, "", a, "changed", r.Intn(2) == 0, r.Intn(2) == 0, agent, "")
		case 11:
			_, err = s.ClearNeedsUpdate(ctx, "", a, r.Intn(2) == 0, r.Intn(2) == 0, "", agent, "")
		}
		if err != nil {
			if model.ExitCodeFor(err) == model.ExitGeneral {
				t.Fatalf("op %d %s %s: internal error %v\nafter: %v", op, a, b, err, trace)
			}
			continue
		}
		trace = append(trace, fmt.Sprintf("%d(%s,%s)", op, a, b))
		if i%5 == 4 {
			checkGraph(t, s, trace)
		}
	}
	checkGraph(t, s, trace)
}

func TestRandomOperationsKeepGraphSound(t *testing.T) {
	for seed := int64(1); seed <= 12; seed++ {
		runRandomOps(t, seed, 80)
	}
}

func FuzzOperations(f *testing.F) {
	f.Add(int64(100))
	f.Fuzz(func(t *testing.T, seed int64) { runRandomOps(t, seed, 60) })
}

func FuzzSearch(f *testing.F) {
	for _, q := range []string{"", "alpha", `"`, `"a" OR`, "NEAR(", "a*", "-x", "col:val", "(", "é\x00", "%_", "AND", "RV-1", "^a + b"} {
		f.Add(q)
	}
	f.Fuzz(func(t *testing.T, q string) {
		s, ctx := setupProject(t)
		add(t, s, ctx, CreateTaskInput{Title: "alpha beta"})
		for _, match := range []string{"word", "prefix", "substring"} {
			if _, err := s.SearchWithOptions(ctx, SearchOptions{ProjectKey: "RV", Query: q, Mode: match}); err != nil && model.ExitCodeFor(err) == model.ExitGeneral {
				t.Fatalf("%s search %q: %v", match, q, err)
			}
		}
	})
}

// retryBusy retries fn while SQLite reports the database locked. SQLite's busy handler is not
// fair: with six connections contending on a slow machine (a macOS CI runner with -race, where
// one transaction takes ~50ms), one connection can lose every retry for the whole 5s
// busy_timeout (PTM-483). A failed write transaction commits nothing, so retrying it is what a
// separate ptm process would do; what these tests check is that no write is lost or doubled.
func retryBusy(fn func() error) error {
	deadline := time.Now().Add(time.Minute)
	for {
		err := fn()
		if err == nil || time.Now().After(deadline) || !strings.Contains(err.Error(), "SQLITE_BUSY") {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestConcurrentConnections has several connections (like separate ptm processes) create,
// start and complete tasks in one database at the same time.
func TestConcurrentConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ptm.db")
	open := func() *Store {
		conn, err := db.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return NewLocal(conn)
	}
	first := open()
	if _, err := first.CreateProject(t.Context(), CreateProjectInput{Key: "CC", Name: "Concurrent"}); err != nil {
		t.Fatal(err)
	}
	const workers, each = 6, 12
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		s := open()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				var tk model.Task
				err := retryBusy(func() (err error) {
					tk, err = s.CreateTask(t.Context(), CreateTaskInput{ProjectKey: "CC", Title: fmt.Sprintf("needle w%d i%d", w, i)})
					return err
				})
				if err == nil {
					err = retryBusy(func() error { _, err := s.StartTask(t.Context(), "", tk.Key, false, agent, ""); return err })
				}
				if err == nil {
					err = retryBusy(func() error {
						_, err := s.CompleteTask(t.Context(), "", tk.Key, "ok", false, false, false, agent, "")
						return err
					})
				}
				if err != nil {
					t.Errorf("worker %d: %v", w, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	doneStatus := model.StatusDone
	tasks, err := first.ListTasks(t.Context(), ListTasksFilter{ProjectKey: "CC", Status: &doneStatus})
	if err != nil || len(tasks) != workers*each {
		t.Fatalf("%d done tasks, want %d (%v)", len(tasks), workers*each, err)
	}
	seen := map[int64]bool{}
	for _, tk := range tasks {
		if seen[tk.TaskNum] || tk.TaskNum > workers*each {
			t.Fatalf("bad or duplicate number %d", tk.TaskNum)
		}
		seen[tk.TaskNum] = true
	}
	hits, err := first.Search(t.Context(), "CC", false, "needle")
	if err != nil || len(hits) == 0 {
		t.Fatalf("search index after concurrent writes: %d hits, %v", len(hits), err)
	}
}
