package dispatch

import (
	"context"
	"sync"

	"ptm/internal/model"
)

// Locks lets one goroutine at a time work on a task's runs (PTM-865). A worker, its reviewers and
// consults, and the runs that follow it change each other, so they share their task's lock: an
// event, a sweep and the user's controls never see a run half way through a step. Task ids are
// unique across users, so one Locks serves every Orchestrator of a process; its zero value is
// ready to use.
type Locks struct {
	mu sync.Mutex
	m  map[int64]*taskLock
}

type taskLock struct {
	sync.Mutex
	refs int
}

// ref returns task's lock with a reference taken, so it stays in the map until unref.
func (l *Locks) ref(task int64) *taskLock {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[int64]*taskLock{}
	}
	t := l.m[task]
	if t == nil {
		t = &taskLock{}
		l.m[task] = t
	}
	t.refs++
	return t
}

func (l *Locks) unref(task int64, t *taskLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t.refs--; t.refs == 0 {
		delete(l.m, task)
	}
}

func (l *Locks) unlocker(task int64, t *taskLock) func() {
	return func() {
		t.Unlock()
		l.unref(task, t)
	}
}

func (l *Locks) lock(task int64) (unlock func()) {
	t := l.ref(task)
	t.Lock()
	return l.unlocker(task, t)
}

func (l *Locks) tryLock(task int64) (unlock func(), ok bool) {
	t := l.ref(task)
	if !t.TryLock() {
		l.unref(task, t)
		return nil, false
	}
	return l.unlocker(task, t), true
}

// heldTask is the context key that says its holder has the task's lock, which is not reentrant:
// a step of a run can come back to the orchestrator through a consult that ends at once.
type heldTask int64

func holding(ctx context.Context, task int64) bool { return ctx.Value(heldTask(task)) != nil }

func (o *Orchestrator) locks() *Locks {
	if o.Locks != nil {
		return o.Locks
	}
	return &o.ownLocks
}

// hold waits until the caller alone works on task, and returns the context to work with.
func (o *Orchestrator) hold(ctx context.Context, task int64) (context.Context, func()) {
	if holding(ctx, task) {
		return ctx, func() {}
	}
	unlock := o.locks().lock(task)
	return context.WithValue(ctx, heldTask(task), true), unlock
}

// tryHold is hold for a sweep, which comes back later: ok is false when something else is
// working on the task, such as a verification that takes minutes.
func (o *Orchestrator) tryHold(ctx context.Context, task int64) (_ context.Context, release func(), ok bool) {
	if holding(ctx, task) {
		return ctx, func() {}, true
	}
	unlock, ok := o.locks().tryLock(task)
	if !ok {
		return ctx, nil, false
	}
	return context.WithValue(ctx, heldTask(task), true), unlock, true
}

// enter holds run id's task and returns the run as it is then.
func (o *Orchestrator) enter(ctx context.Context, id int64) (context.Context, model.DispatchRun, func(), error) {
	run, err := o.Store.Run(ctx, id)
	if err != nil {
		return ctx, run, func() {}, err
	}
	ctx, release := o.hold(ctx, run.TaskID)
	run, err = o.Store.Run(ctx, id)
	return ctx, run, release, err
}
