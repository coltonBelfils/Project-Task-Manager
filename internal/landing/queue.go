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
}

// cascade is one Request on its way up the task tree.
type cascade struct {
	req   Request
	queue *projectQueue
	// ancestors are the keys above req.Task, nearest first, when the request came.
	ancestors []string
	// closed are the ancestors this cascade may land: those that were done when it was asked
	// for. One that closes later was closed by another completion, whose own cascade lands it
	// after the work it closed with.
	closed map[string]bool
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
	ancestors, err := l.Store.TaskAncestors(ctx, req.Project, req.Task)
	if err != nil {
		return nil, err
	}
	c := &cascade{req: req, closed: map[string]bool{}}
	open := false
	for _, a := range ancestors {
		c.ancestors = append(c.ancestors, a.Key)
		if open = open || a.Status != model.StatusDone; !open {
			c.closed[a.Key] = true
		}
	}
	if len(c.closed) == 0 {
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
	for _, w := range q.waiting {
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
	return func() { <-c.queue.turn }, nil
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
