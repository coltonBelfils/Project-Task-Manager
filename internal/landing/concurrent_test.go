package landing

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

// gatedRun records landings in order and holds each one until the test lets it finish.
type gatedRun struct {
	t       *testing.T
	started chan string
	gate    chan string // the JSON result of the landing that is waiting

	mu     sync.Mutex
	active int
}

func newGatedRun(t *testing.T) *gatedRun {
	return &gatedRun{t: t, started: make(chan string, 20), gate: make(chan string)}
}

func (g *gatedRun) run(ctx context.Context, _ string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
	g.mu.Lock()
	g.active++
	if g.active > 1 {
		g.t.Errorf("%s lands while another landing runs in the same project", cmd.TaskKey)
	}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.active--
		g.mu.Unlock()
	}()
	g.started <- cmd.TaskKey
	select {
	case res := <-g.gate:
		return model.LinkCommandResult{OK: true, Result: json.RawMessage(res)}, nil
	case <-ctx.Done():
		return model.LinkCommandResult{}, ctx.Err()
	}
}

// begun returns the task whose landing started next.
func (g *gatedRun) begun() string {
	g.t.Helper()
	select {
	case got := <-g.started:
		return got
	case <-time.After(5 * time.Second):
		g.t.Fatal("no landing started")
		return ""
	}
}

func (g *gatedRun) next(want string) {
	g.t.Helper()
	if got := g.begun(); got != want {
		g.t.Fatalf("landing %s, want %s", got, want)
	}
}

func (g *gatedRun) finish() {
	g.t.Helper()
	select {
	case g.gate <- `{"status":"merged","short_sha":"abc1234"}`:
	case <-time.After(5 * time.Second):
		g.t.Fatal("no landing waits to finish")
	}
}

// tracked runs a Lander's background work so a test can wait for all of it.
type tracked struct {
	ctx context.Context
	wg  sync.WaitGroup
}

func (tr *tracked) spawn(f func(context.Context)) {
	tr.wg.Add(1)
	go func() { defer tr.wg.Done(); f(tr.ctx) }()
}

func (tr *tracked) wait(t *testing.T) {
	t.Helper()
	ended := make(chan struct{})
	go func() { tr.wg.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("landings still run")
	}
}

func request(key string) Request {
	return Request{Project: "LD", Task: key, Machine: "mac", RepoDir: "/repo"}
}

// twoParents is a grandparent with two parents, each with one open child.
func twoParents(t *testing.T, st *store.Store) (gp, p1, a, p2, b model.Task) {
	gp = mk(t, st, "Grandparent", "")
	p1, p2 = mk(t, st, "P1", gp.Key), mk(t, st, "P2", gp.Key)
	return gp, p1, mk(t, st, "A", p1.Key), p2, mk(t, st, "B", p2.Key)
}

func TestGrandparentLandsAfterAllItsParents(t *testing.T) {
	st := newStore(t)
	gp, p1, a, p2, b := twoParents(t, st)
	g, tr := newGatedRun(t), &tracked{ctx: t.Context()}
	l := &Lander{Store: st, Run: g.run, Spawn: tr.spawn}

	done(t, st, a.Key)
	l.Go(request(a.Key))
	g.next(p1.Key)
	// The second parent closes, and the grandparent with it, while the first still lands.
	done(t, st, b.Key)
	l.Go(request(b.Key))
	g.finish()
	g.next(p2.Key)
	g.finish()
	g.next(gp.Key)
	g.finish()
	tr.wait(t)
}

// Whichever cascade runs last lands the grandparent, also when it is not the one whose
// completion closed it. A second request for the same parent adds no second landing.
func TestLastWaitingCascadeLandsTheGrandparent(t *testing.T) {
	st := newStore(t)
	other := mk(t, st, "Other epic", "")
	c := mk(t, st, "C", other.Key)
	gp, p1, a, p2, b := twoParents(t, st)
	g, tr := newGatedRun(t), &tracked{ctx: t.Context()}
	l := &Lander{Store: st, Run: g.run, Spawn: tr.spawn}

	done(t, st, c.Key)
	l.Go(request(c.Key))
	g.next(other.Key)

	done(t, st, a.Key)
	l.Go(request(a.Key)) // its snapshot has the grandparent open
	done(t, st, b.Key)
	l.Go(request(b.Key))
	l.Go(request(b.Key))
	g.finish()

	first := g.begun()
	second := map[string]string{p1.Key: p2.Key, p2.Key: p1.Key}[first]
	if second == "" {
		t.Fatalf("landed %s before its parents", first)
	}
	g.finish()
	g.next(second)
	g.finish()
	g.next(gp.Key)
	g.finish()
	tr.wait(t)
	if len(g.started) != 0 {
		t.Fatalf("landed again: %s", <-g.started)
	}
}

// A parent reopened while something below it lands is not landed on an old status.
func TestReopenedAncestorIsNotLanded(t *testing.T) {
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	mid := mk(t, st, "Middle", epic.Key)
	a := mk(t, st, "A", mid.Key)
	g, tr := newGatedRun(t), &tracked{ctx: t.Context()}
	l := &Lander{Store: st, Run: g.run, Spawn: tr.spawn}
	done(t, st, a.Key)
	l.Go(request(a.Key))
	g.next(mid.Key)
	mk(t, st, "More work", epic.Key)
	g.finish()
	tr.wait(t)
	if len(g.started) != 0 {
		t.Fatalf("landed the open %s", <-g.started)
	}
}

func TestStoppingTheServerEndsLandingsQuietly(t *testing.T) {
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	a := mk(t, st, "A", epic.Key)
	other := mk(t, st, "Other", "")
	b := mk(t, st, "B", other.Key)
	ctx, cancel := context.WithCancel(t.Context())
	g, tr := newGatedRun(t), &tracked{ctx: ctx}
	l := &Lander{Store: st, Run: g.run, Spawn: tr.spawn}
	done(t, st, a.Key)
	l.Go(request(a.Key))
	g.next(epic.Key)
	done(t, st, b.Key)
	l.Go(request(b.Key)) // waits its turn
	cancel()
	tr.wait(t)
	if status(t, st, epic.Key) != model.StatusDone || status(t, st, other.Key) != model.StatusDone {
		t.Fatal("a stopped landing was reported as failed")
	}
}

// A landing that runs out of time still files its bug.
func TestLandingTimeoutIsReported(t *testing.T) {
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	a := mk(t, st, "A", epic.Key)
	g := newGatedRun(t)
	l := &Lander{Store: st, Run: g.run, Timeout: time.Nanosecond} // gone before the first landing starts
	done(t, st, a.Key)
	out, err := l.AfterDone(t.Context(), request(a.Key))
	if err != nil || len(out) != 1 || out[0].Status != "error" || out[0].Bug == "" {
		t.Fatalf("timed out landing: %+v %v", out, err)
	}
}

func lastComment(t *testing.T, st *store.Store, key string) string {
	t.Helper()
	d, err := st.GetTask(t.Context(), "LD", key)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Comments) == 0 {
		return ""
	}
	return d.Comments[len(d.Comments)-1].Body
}

func TestUnreadableLandingResultsAreReported(t *testing.T) {
	for name, result := range map[string]string{
		"not json":       `"merged"`,
		"unknown status": `{"status":"teleported"}`,
		"no status":      `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			st := newStore(t)
			epic := mk(t, st, "Epic", "")
			a := mk(t, st, "A", epic.Key)
			f := &fakeRun{results: map[string]string{epic.Key: result}}
			l := &Lander{Store: st, Run: f.run}
			done(t, st, a.Key)
			out, err := l.AfterDone(t.Context(), request(a.Key))
			if err != nil || len(out) != 1 || out[0].Status != "error" || out[0].Bug == "" {
				t.Fatalf("%+v %v", out, err)
			}
			bug, err := st.GetTask(t.Context(), "LD", out[0].Bug)
			if err != nil || !strings.Contains(bug.Description, result) {
				t.Fatalf("the bug does not show the result: %q %v", bug.Description, err)
			}
		})
	}
}

func TestMergedLandingPassesOnTheCleanupWarning(t *testing.T) {
	st := newStore(t)
	epic := mk(t, st, "Epic", "")
	a := mk(t, st, "A", epic.Key)
	f := &fakeRun{results: map[string]string{epic.Key: `{"status":"merged","short_sha":"abc","cleanup_warning":"main checkout is behind"}`}}
	l := &Lander{Store: st, Run: f.run}
	done(t, st, a.Key)
	if out, err := l.AfterDone(t.Context(), request(a.Key)); err != nil || len(out) != 1 || out[0].Status != model.LandMerged {
		t.Fatalf("%+v %v", out, err)
	}
	if c := lastComment(t, st, epic.Key); !strings.Contains(c, "main checkout is behind") {
		t.Fatalf("comment: %q", c)
	}
}

// When ptm cannot wait on a landing's pull request, the parent stays done and the comment says so.
func TestLandingPRThatCannotBeAwaited(t *testing.T) {
	for name, result := range map[string]string{
		"bad repo": `{"status":"pr_opened","pr_number":5,"pr_repo":"not a repo","pr_url":"https://x/pull/5"}`,
		"no repo":  `{"status":"pr_opened","pr_url":"https://x/pull/5"}`,
	} {
		t.Run(name, func(t *testing.T) {
			st := newStore(t)
			epic := mk(t, st, "Epic", "")
			a := mk(t, st, "A", epic.Key)
			f := &fakeRun{results: map[string]string{epic.Key: result}}
			l := &Lander{Store: st, Run: f.run}
			done(t, st, a.Key)
			if out, err := l.AfterDone(t.Context(), request(a.Key)); err != nil || len(out) != 1 || out[0].Status != model.LandPROpened {
				t.Fatalf("%+v %v", out, err)
			}
			if s := status(t, st, epic.Key); s != model.StatusDone {
				t.Fatalf("epic is %s", s)
			}
			c := lastComment(t, st, epic.Key)
			if !strings.Contains(c, "https://x/pull/5") || !strings.Contains(c, "cannot wait") || strings.Contains(c, "completes when") {
				t.Fatalf("comment: %q", c)
			}
		})
	}
}

// Cascades that meet at different heights: whichever runs last lands what they share.
func TestCascadesOfDifferentDepthsLandEverythingOnce(t *testing.T) {
	st := newStore(t)
	other := mk(t, st, "Other epic", "")
	c := mk(t, st, "C", other.Key)
	gp := mk(t, st, "Grandparent", "")
	p1, mid := mk(t, st, "P1", gp.Key), mk(t, st, "Middle", gp.Key)
	p2, p3 := mk(t, st, "P2", mid.Key), mk(t, st, "P3", mid.Key)
	a, b, d := mk(t, st, "A", p1.Key), mk(t, st, "B", p2.Key), mk(t, st, "D", p3.Key)
	parents := map[string][]string{gp.Key: {p1.Key, mid.Key}, mid.Key: {p2.Key, p3.Key}}
	for range 20 { // the order in which waiting cascades get their turn varies
		g, tr := newGatedRun(t), &tracked{ctx: t.Context()}
		l := &Lander{Store: st, Run: g.run, Spawn: tr.spawn}
		done(t, st, c.Key)
		l.Go(request(c.Key))
		g.next(other.Key)
		for _, leaf := range []model.Task{b, d, a} { // D closes Middle, A closes Grandparent
			done(t, st, leaf.Key)
			l.Go(request(leaf.Key))
		}
		g.finish()
		landed := map[string]bool{}
		for range 5 {
			k := g.begun()
			for _, below := range parents[k] {
				if !landed[below] {
					t.Fatalf("%s landed before %s", k, below)
				}
			}
			if landed[k] {
				t.Fatalf("%s landed twice", k)
			}
			landed[k] = true
			g.finish()
		}
		tr.wait(t)
		for _, leaf := range []model.Task{a, b, c, d} {
			if _, err := st.ReopenTask(t.Context(), "LD", leaf.Key, model.OwnerAgent, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
}
