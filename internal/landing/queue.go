package landing

import (
	"context"
	"slices"

	"ptm/internal/model"
)

// projectQueue lets one cascade at a time land in a project: every landing works in the same
// checkout, and siblings land in the same branch.
type projectQueue struct {
	turn    chan struct{} // holds a value while a cascade runs
	waiting []*cascade
	running *cascade
}

// cascade is one Request on its way up the task tree.
type cascade struct {
	req   Request
	queue *projectQueue
	// ancestors are the keys above req.Task (from it on, for a Pending request), nearest first,
	// when the request came.
	ancestors []string
	// closed are the ancestors this cascade may land: those that were done when it was asked
	// for. One that closes later was closed by another completion, whose own cascade lands it
	// after the work it closed with.
	closed map[string]bool
	// marked are those of closed that the database had as waiting to land: if one no longer is
	// when its turn comes, another cascade has landed it.
	marked map[string]bool
}

// chain is the parent tasks req may land, nearest first.
func (l *Lander) chain(ctx context.Context, req Request) ([]model.Task, error) {
	ancestors, err := l.Store.TaskAncestors(ctx, req.Project, req.Task)
	if err != nil || !req.Pending {
		return ancestors, err
	}
	d, err := l.Store.GetTask(ctx, req.Project, req.Task)
	if err != nil {
		return nil, err
	}
	return append([]model.Task{d.Task}, ancestors...), nil
}

// enqueue registers a request before its work starts, so a cascade that already runs sees it
// and leaves shared ancestors to it. It returns nil when there is nothing to do, or when a
// waiting cascade for the same parent does it.
func (l *Lander) enqueue(ctx context.Context, req Request) (*cascade, error) {
	if l == nil || l.Run == nil || req.Machine == "" {
		return nil, nil
	}
	ts, err := l.Store.TeamStatus(ctx, req.Project)
	if err != nil || !ts.GitFlow {
		return nil, err
	}
	ancestors, err := l.chain(ctx, req)
	if err != nil {
		return nil, err
	}
	c := &cascade{req: req, closed: map[string]bool{}, marked: map[string]bool{}}
	open := false
	for _, a := range ancestors {
		c.ancestors = append(c.ancestors, a.Key)
		if open = open || a.Status != model.StatusDone; !open {
			b, err := l.Store.IntegrationBranch(ctx, a.ID)
			if err != nil {
				return nil, err
			}
			marked := b != nil && b.Since != ""
			// A Pending request comes from a list that may be old: what is no longer marked
			// has landed since.
			if marked || !req.Pending {
				c.closed[a.Key] = true
			}
			if marked {
				c.marked[a.Key] = true
			}
		}
	}
	if len(c.closed) == 0 || (req.Pending && !c.closed[c.ancestors[0]]) {
		return nil, nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.queues == nil {
		l.queues = map[string]*projectQueue{}
	}
	project := ancestors[0].ProjectKey
	q := l.queues[project]
	if q == nil {
		q = &projectQueue{turn: make(chan struct{}, 1)}
		l.queues[project] = q
	}
	if req.Pending && q.running != nil && q.running.closed[req.Task] {
		return nil, nil // it is about to land there; if that fails, it is still pending
	}
	for _, w := range q.waiting {
		if req.Pending && w.closed[req.Task] {
			return nil, nil
		}
		if w.ancestors[0] == c.ancestors[0] {
			w.allow(c)
			return nil, nil
		}
	}
	c.queue = q
	q.waiting = append(q.waiting, c)
	return c, nil
}

// allow lets c land what from could.
func (c *cascade) allow(from *cascade) {
	for k := range from.closed {
		c.closed[k] = true
	}
	for k := range from.marked {
		c.marked[k] = true
	}
}

// begin waits for c's turn in its project. The returned func ends the turn.
func (l *Lander) begin(ctx context.Context, c *cascade) (func(), error) {
	var err error
	select {
	case c.queue.turn <- struct{}{}:
	case <-ctx.Done():
		err = ctx.Err()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	c.queue.waiting = slices.DeleteFunc(c.queue.waiting, func(w *cascade) bool { return w == c })
	if err != nil {
		return nil, err
	}
	c.queue.running = c
	return func() {
		l.mu.Lock()
		c.queue.running = nil
		l.mu.Unlock()
		<-c.queue.turn
	}, nil
}

// handOver reports whether waiting cascades will come to key: they have work below it that must
// land first. It lets each of them land what c could, as any may be the last to get there.
func (l *Lander) handOver(c *cascade, key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	found := false
	for _, w := range c.queue.waiting {
		if slices.Contains(w.ancestors, key) {
			w.allow(c)
			found = true
		}
	}
	return found
}
