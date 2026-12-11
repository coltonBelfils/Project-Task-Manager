package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

func TestDispatchRequestLifecycle(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, s)

	if _, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{ProjectKey: "DSP", TaskKey: task.Key, Action: "launch"}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("bad action: %v", err)
	}
	if _, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{ProjectKey: "DSP", TaskKey: task.Key, Action: "dispatch",
		Payload: model.DispatchRequestPayload{Band: 12}}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("bad band: %v", err)
	}
	if _, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{ProjectKey: "DSP", TaskKey: task.Key, Action: "dispatch",
		Payload: model.DispatchRequestPayload{Provider: "claude"}}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("provider without model: %v", err)
	}
	req, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{ProjectKey: "DSP", TaskKey: task.Key, Action: "Dispatch",
		Payload: model.DispatchRequestPayload{ParentBranch: "main", Band: 3}, RequestedBy: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if req.State != model.RequestPending || req.TaskKey != task.Key || req.Action != model.RequestDispatch || req.Payload.Band != 3 || req.Payload.ParentBranch != "main" {
		t.Fatalf("request = %+v", req)
	}
	if _, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{ProjectKey: "DSP", TaskKey: task.Key, Action: "dispatch"}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("second open request for the task: %v", err)
	}

	got, err := s.ClaimDispatchRequests(ctx, 0, 10)
	if err != nil || len(got) != 1 || got[0].ID != req.ID || got[0].State != model.RequestWorking {
		t.Fatalf("claim = %+v, %v", got, err)
	}
	if again, _ := s.ClaimDispatchRequests(ctx, 0, 10); len(again) != 0 {
		t.Fatalf("claimed twice: %+v", again)
	}
	if stale, _ := s.ClaimDispatchRequests(ctx, -time.Second, 10); len(stale) != 1 {
		t.Fatalf("a stale working request is not reclaimed: %+v", stale)
	}

	run, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	done, err := s.CompleteDispatchRequest(ctx, req.ID, &run.ID, "")
	if err != nil || done.State != model.RequestDone || done.ResultRunID == nil || *done.ResultRunID != run.ID {
		t.Fatalf("complete = %+v, %v", done, err)
	}

	// The run is active: no new dispatch, no retry; cancel and redirect are allowed.
	if _, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{ProjectKey: "DSP", TaskKey: task.Key, Action: "dispatch"}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("dispatch over an active run: %v", err)
	}
	if _, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{RunID: run.ID, Action: "retry"}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("retry of an active run: %v", err)
	}
	if _, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{RunID: run.ID, Action: "redirect"}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("redirect without a target: %v", err)
	}
	if _, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{ProjectKey: "OTHER", RunID: run.ID, Action: "cancel"}); err == nil {
		t.Fatal("cancel through another project")
	}
	cancel, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{ProjectKey: "DSP", RunID: run.ID, Action: "cancel",
		Payload: model.DispatchRequestPayload{Reason: "wrong approach, key " + "sk" + "-abcdefghijklmnopqrstuvwxyz"}})
	if err != nil {
		t.Fatal(err)
	}
	if cancel.RunID == nil || *cancel.RunID != run.ID || cancel.TaskKey != task.Key || strings.Contains(cancel.Payload.Reason, "abcdefghij") {
		t.Fatalf("cancel = %+v", cancel)
	}
	failed, err := s.CompleteDispatchRequest(ctx, cancel.ID, nil, "link offline: token " + "ptm" + "_0123456789abcdef0123")
	if err != nil || failed.State != model.RequestFailed || strings.Contains(failed.Error, "0123456789abcdef") {
		t.Fatalf("failed = %+v, %v", failed, err)
	}

	if _, err := s.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunFailed)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{RunID: run.ID, Action: "cancel"}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("cancel of a finished run: %v", err)
	}
	if _, err := s.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{RunID: run.ID, Action: "retry"}); err != nil {
		t.Fatalf("retry of a failed run: %v", err)
	}

	list, err := s.ListDispatchRequests(ctx, DispatchRequestFilter{ProjectKey: "DSP"})
	if err != nil || len(list) != 3 || list[0].Action != model.RequestRetry {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if open, _ := s.ListDispatchRequests(ctx, DispatchRequestFilter{OpenOnly: true}); len(open) != 1 {
		t.Fatalf("open = %+v", open)
	}
}

func TestDispatchRequestOwnerIsolation(t *testing.T) {
	_, alice, bob := twoOwners(t)
	ctx := context.Background()
	_, task := dispatchFixture(t, alice)
	run, err := alice.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: task.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := alice.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{RunID: run.ID, Action: "cancel"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bob.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{RunID: run.ID, Action: "cancel"}); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob cancelled alice's run: %v", err)
	}
	if _, err := bob.EnqueueDispatchRequest(ctx, model.NewDispatchRequest{ProjectKey: "DSP", TaskKey: task.Key, Action: "dispatch"}); err == nil {
		t.Fatal("bob dispatched alice's task")
	}
	if got, _ := bob.ClaimDispatchRequests(ctx, -time.Second, 10); len(got) != 0 {
		t.Fatalf("bob claimed alice's requests: %+v", got)
	}
	if got, _ := bob.ListDispatchRequests(ctx, DispatchRequestFilter{}); len(got) != 0 {
		t.Fatalf("bob listed alice's requests: %+v", got)
	}
	if _, err := bob.CompleteDispatchRequest(ctx, req.ID, nil, ""); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("bob completed alice's request: %v", err)
	}
}
