package dispatch

import (
	"context"
	"errors"
	"testing"

	"ptm/internal/model"
)

var allSteps = []Step{stepQueued, stepLinkUpdating, stepApproval, stepLaunching, stepRunning, stepVerifying, stepReviewing,
	stepAwaitingReview, stepMerging, stepMergeQueued, stepConflict, stepEscalating, stepFailingOver, stepPaused, stepOrphaned,
	stepSucceeded, stepFailed, stepCancelled}

func TestStepsAreConsistent(t *testing.T) {
	for _, s := range allSteps {
		if !model.ValidRunState(s.State) || s.Phase != "" && model.PhaseState(s.Phase) != s.State {
			t.Errorf("%s: not a step a run can be in", s)
		}
		if _, listed := nextSteps[s]; listed == model.RunStateTerminal(s.State) {
			t.Errorf("%s: final %v, but has next steps %v", s, model.RunStateTerminal(s.State), listed)
		}
		if !CanMove(s, s) {
			t.Errorf("%s: a run cannot stay where it is", s)
		}
		if !model.RunStateTerminal(s.State) && !CanMove(s, stepCancelled) {
			t.Errorf("%s: the user cannot cancel it", s)
		}
	}
}

func TestIllegalMoves(t *testing.T) {
	for _, m := range [][2]Step{
		{stepApproval, stepLaunching}, {stepApproval, stepRunning}, {stepApproval, stepFailed}, // the user's approval comes first
		{stepQueued, stepRunning}, {stepQueued, stepVerifying}, {stepLinkUpdating, stepRunning},
		{stepRunning, stepMerging}, {stepRunning, stepReviewing}, {stepRunning, stepMergeQueued}, // unverified work
		{stepReviewing, stepMerging}, {stepReviewing, stepSucceeded}, {stepAwaitingReview, stepVerifying},
		{stepAwaitingReview, stepReviewing}, {stepAwaitingReview, stepFailingOver}, {stepReviewing, stepFailingOver},
		{stepVerifying, stepSucceeded}, {stepMergeQueued, stepSucceeded}, {stepConflict, stepVerifying}, {stepConflict, stepRunning},
		{stepEscalating, stepRunning}, {stepEscalating, stepFailingOver}, {stepFailingOver, stepRunning}, {stepPaused, stepRunning},
		{stepOrphaned, stepVerifying}, {stepOrphaned, stepLaunching},
	} {
		if CanMove(m[0], m[1]) {
			t.Errorf("%s -> %s is allowed", m[0], m[1])
		}
	}
	for _, end := range []Step{stepSucceeded, stepFailed, stepCancelled} {
		for _, s := range allSteps {
			if s != end && CanMove(end, s) {
				t.Errorf("%s -> %s is allowed", end, s)
			}
		}
	}
}

// patchStore records updates; nothing else is called.
type patchStore struct {
	Store
	patches []model.DispatchRunPatch
}

func (s *patchStore) UpdateRun(_ context.Context, _ int64, p model.DispatchRunPatch) (model.DispatchRun, error) {
	s.patches = append(s.patches, p)
	return model.DispatchRun{State: *p.State, Phase: *p.Phase}, nil
}

func TestTransitionIsACompareAndSetOnTheStep(t *testing.T) {
	st := &patchStore{}
	o := &Orchestrator{Store: st}
	run := model.DispatchRun{ID: 7, State: model.RunVerifying, Phase: model.PhaseAwaitingReview,
		Meta: model.RunMeta{AwaitCommand: "cmd_x", OfflineSince: "now", ReviewRound: 2}}
	_, err := o.transition(context.Background(), run, Transition{To: stepFailingOver})
	if !errors.Is(err, ErrIllegalMove) || moved(err) || len(st.patches) != 0 {
		t.Fatalf("illegal move: %v, %d updates", err, len(st.patches))
	}
	if _, err := o.transition(context.Background(), run, Transition{To: stepMerging, Set: withNote("x")}); err != nil {
		t.Fatal(err)
	}
	p := st.patches[0]
	if p.ExpectState != model.RunVerifying || *p.ExpectPhase != model.PhaseAwaitingReview || *p.State != model.RunMerging || *p.Phase != "" || *p.StatusNote != "x" {
		t.Fatalf("patch: %+v", p)
	}
	if want := (model.RunMeta{ReviewRound: 2}); p.Meta == nil || *p.Meta != want {
		t.Fatalf("what the old step waited for is kept: %+v", p.Meta)
	}
	if _, err := o.transition(context.Background(), run, Transition{Set: withNote("y")}); err != nil {
		t.Fatal(err)
	}
	if p = st.patches[1]; *p.State != run.State || *p.Phase != run.Phase || p.Meta != nil {
		t.Fatalf("a note moved the run: %+v", p)
	}
}

func TestLocks(t *testing.T) {
	var l Locks
	one := l.lock(1)
	if _, ok := l.tryLock(1); ok {
		t.Fatal("two holders of one task")
	}
	two, ok := l.tryLock(2)
	if !ok {
		t.Fatal("one task's lock keeps another waiting")
	}
	got := make(chan func())
	go func() { got <- l.lock(1) }()
	select {
	case <-got:
		t.Fatal("a second lock did not wait")
	default:
	}
	one()
	(<-got)()
	two()
	if len(l.m) != 0 {
		t.Fatalf("locks left: %d", len(l.m))
	}
}
