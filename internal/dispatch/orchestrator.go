package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ptm/internal/model"
)

// The orchestrator drives dispatch_runs through the lifecycle of spec §5.5–5.6
// (docs/archive/2026-12-10-ptm-dispatch-design.md): gate, route, pre-claim, launch,
// then, from the harness side, checkpoint commit, zero-token verify, merge into the recorded
// parent branch and ptm_done. It is event driven and keeps its state in dispatch_runs, so any
// Pi process can drive a run: Dispatch starts one, WorkerFinished and RateLimited report what a
// worker did, Reconnected reconciles a machine's runs, and Tick advances runs that wait on time
// or on the user (approvals, merge turns, cooldowns, orphans) and, in mode auto, starts ready
// tasks.
//
// The files follow a run: schedule.go (gate, route, start; auto.go, router.go), launch.go,
// verify.go, review.go, merge.go, and escalation.go for one that failed. fsm.go holds the steps
// and the only way to change them; controls.go is the user's side; recovery.go, interrupted.go
// and turn_end.go pick up runs whose machine or worker went quiet. store.go is what all of it
// needs from the database and ptm-link.

// Orchestrator timing defaults (spec "Calls to Check" 5).
const (
	DefaultReconnectGrace = 90 * time.Second
	DefaultOrphanAfter    = 10 * time.Minute
	DefaultAskAfter       = 24 * time.Hour
	// MaxDeliverBytes caps failure excerpts and conflict packets sent back to a worker.
	MaxDeliverBytes = 4096
)

// Orchestrator drives dispatch runs for one user.
type Orchestrator struct {
	Store Store
	Link  Link
	// Dossier reads a task's context (store.GetContext), whose dossier.WorkerBrief is the body of
	// the worker's launch prompt; prompt adds the adapter's "When finished" section (WorkerStop).
	Dossier func(ctx context.Context, project, task string) (model.ContextDossier, error)
	// Now defaults to time.Now.
	Now func() time.Time
	// Online reports whether a machine's ptm-link is connected and, if not, since when it has
	// been gone. nil means every machine is online, except that routing goes by what the store
	// says of it (MachineCapabilities.DisconnectedAt).
	Online func(machine string) (online bool, since time.Time)
	// ReconnectGrace and OrphanAfter default to DefaultReconnectGrace and DefaultOrphanAfter.
	ReconnectGrace time.Duration
	OrphanAfter    time.Duration
	// AskAfter is how long a run's machine may stay away before the user is asked whether to go
	// on waiting; it defaults to DefaultAskAfter.
	AskAfter time.Duration
	// Locks serializes the work on each task. Orchestrators that share a database must share it;
	// nil gives this one its own.
	Locks    *Locks
	ownLocks Locks
	// SettleDelay is the pause between reads of a thread still running when its turn ended
	// (TurnEnded); 0 = 2s.
	SettleDelay time.Duration
	// WorkerToken mints a worker token bound to run (PTM-494), for an adapter whose machine
	// reports worker_mcp. nil: no adapter gets one.
	WorkerToken func(ctx context.Context, run model.DispatchRun) (model.WorkerMCP, error)
	Hooks       LifecycleHooks
}

// LifecycleHooks tell the host what happened to a run. Each may be nil, runs while the task is
// locked, and must not block.
type LifecycleHooks struct {
	// TaskCompleted: the run's work landed and its task was closed. A task that waits for its
	// pull request is closed later, by the host itself.
	TaskCompleted func(ctx context.Context, run model.DispatchRun)
}

// Request asks for one task to be dispatched.
type Request struct {
	Project string
	Task    string
	// ParentBranch is where the work merges; default the machine checkout's default branch.
	ParentBranch string
	// Script runs this argv as a zero-token script (band 0) instead of a model.
	Script []string
	// Target pins the band or model (PTM-397); the zero Target lets the router choose.
	Target Target
	// ReadOnly runs verification without editing or merging the repository.
	ReadOnly bool
	// RequestedByAgent records the calling user agent that spawned this run.
	RequestedByAgent string
	// AsyncLaunch returns immediately after creating and claiming the queued run so the caller
	// can invoke LaunchQueued in the background (with Tick as fallback).
	AsyncLaunch bool
}

func (o *Orchestrator) now() time.Time {
	if o.Now != nil {
		return o.Now().UTC()
	}
	return time.Now().UTC()
}

func ptr[T any](v T) *T { return &v }

// moved reports whether err is the store refusing a run update because the run is no longer
// in the step the caller read: something else, such as another process, moved it first. Every
// transition is such a compare-and-set; a sweep that loses one skips the run.
func moved(err error) bool {
	var ae *model.AppError
	return errors.As(err, &ae) && ae.Code == model.ErrCodeConflict
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// handle rebuilds the runner handle of a launched run.
func handle(run model.DispatchRun) model.RunnerHandle {
	h := model.RunnerHandle{Adapter: run.Adapter, ExternalID: run.ThreadID, ThreadURL: run.ThreadURL,
		WorktreePath: run.WorktreePath, Branch: run.TaskBranch}
	if run.Adapter == model.AdapterT3 && run.ThreadID != "" {
		h.SessionKey = "t3:" + run.ThreadID
	}
	return h
}

// cmd runs one link command for run on its machine and decodes a successful result into out.
func (o *Orchestrator) cmd(ctx context.Context, run model.DispatchRun, kind string, payload, out any) (model.LinkCommandResult, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return model.LinkCommandResult{}, err
	}
	res, err := o.Link.Run(ctx, run.Machine, model.LinkCommand{Kind: kind, ProjectKey: run.ProjectKey, TaskKey: run.TaskKey,
		RunID: run.ID, Payload: raw})
	if err != nil {
		return res, err
	}
	if res.OK && out != nil && len(res.Result) > 0 {
		if err := json.Unmarshal(res.Result, out); err != nil {
			return res, fmt.Errorf("%s result: %w", kind, err)
		}
	}
	return res, nil
}

func cmdError(res model.LinkCommandResult) string {
	msg := strings.TrimSpace(res.Error)
	if res.ErrorCode != "" {
		msg = res.ErrorCode + ": " + msg
	}
	if msg == "" {
		msg = "failed (" + orDefault(res.Status, "no status") + ")"
	}
	return msg
}
