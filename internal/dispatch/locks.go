package dispatch

import (
	"context"

	"ptm/internal/model"
)

type heldRunKey struct{}

type heldRun struct {
	id   int64
	next *heldRun
}

// HoldingRun marks ctx as running under run id's lock (Orchestrator.LockRun). Whoever takes a
// run's lock to hand the orchestrator an event must pass it a context marked so: a step of that
// run can come back to it through a consult or reviewer that ends at once, and the lock is not
// reentrant.
func HoldingRun(ctx context.Context, id int64) context.Context {
	next, _ := ctx.Value(heldRunKey{}).(*heldRun)
	return context.WithValue(ctx, heldRunKey{}, &heldRun{id: id, next: next})
}

// HoldsRun reports whether ctx runs under run id's lock (HoldingRun).
func HoldsRun(ctx context.Context, id int64) bool {
	h, _ := ctx.Value(heldRunKey{}).(*heldRun)
	for ; h != nil; h = h.next {
		if h.id == id {
			return true
		}
	}
	return false
}

// enter reads run id for an event about it. The end of a consult or reviewer also changes the
// worker run that waits for it, so for those enter takes that run's lock as well, and reads the
// run again under it. Locks are taken child first, then worker; nothing that holds a worker's
// lock waits for a child's.
func (o *Orchestrator) enter(ctx context.Context, id int64) (context.Context, model.DispatchRun, func(), error) {
	run, err := o.Store.Run(ctx, id)
	if err != nil || run.Role != model.RoleConsult || run.ParentRunID == nil || HoldsRun(ctx, *run.ParentRunID) {
		return ctx, run, func() {}, err
	}
	worker := *run.ParentRunID
	unlock := o.lockRun(worker)
	run, err = o.Store.Run(ctx, id)
	return HoldingRun(ctx, worker), run, unlock, err
}
