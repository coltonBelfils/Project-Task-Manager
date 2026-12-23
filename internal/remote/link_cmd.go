package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/httpcore"
	"ptm/internal/model"
	"ptm/internal/store"
)

const (
	defaultLinkCmdRedeliverAfter = 30 * time.Second
	defaultLinkCmdTimeoutSec     = 60
	defaultLongLinkCmdTimeoutSec = 300
	maxLinkCmdTimeoutSec         = 1800
	linkCmdFallbackPollInterval  = 150 * time.Millisecond
	// linkCmdStopWindow is how long after a command ended a ptm-link that connects again is still
	// told to stop it. It is longer than any command may take there.
	linkCmdStopWindow = time.Hour
)

type linkCmdWaiter struct {
	userID int64
	ch     chan model.LinkCommandResult
}

func (a *App) redeliverAfter() time.Duration {
	if a != nil && a.linkCmdRedeliverAfter > 0 {
		return a.linkCmdRedeliverAfter
	}
	return defaultLinkCmdRedeliverAfter
}

func (a *App) registerLinkWake(userID int64, machine string) (chan struct{}, func()) {
	mk := linkMachine{user: userID, machine: strings.TrimSpace(machine)}
	ch := make(chan struct{}, 1)
	a.cmdMu.Lock()
	if a.cmdWake == nil {
		a.cmdWake = map[linkMachine][]chan struct{}{}
	}
	a.cmdWake[mk] = append(a.cmdWake[mk], ch)
	a.cmdMu.Unlock()
	return ch, func() {
		a.cmdMu.Lock()
		defer a.cmdMu.Unlock()
		list := a.cmdWake[mk]
		idx := slices.Index(list, ch)
		if idx >= 0 {
			list = slices.Delete(list, idx, idx+1)
		}
		if len(list) == 0 {
			delete(a.cmdWake, mk)
		} else {
			a.cmdWake[mk] = list
		}
	}
}

func (a *App) wakeLinkStreams(userID int64, machine string) {
	mk := linkMachine{user: userID, machine: strings.TrimSpace(machine)}
	a.cmdMu.Lock()
	list := slices.Clone(a.cmdWake[mk])
	a.cmdMu.Unlock()
	for _, ch := range list {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (a *App) registerCmdWaiter(cmdID string, userID int64) *linkCmdWaiter {
	w := &linkCmdWaiter{userID: userID, ch: make(chan model.LinkCommandResult, 1)}
	a.cmdMu.Lock()
	if a.cmdWaiters == nil {
		a.cmdWaiters = map[string]*linkCmdWaiter{}
	}
	a.cmdWaiters[cmdID] = w
	a.cmdMu.Unlock()
	return w
}

func (a *App) unregisterCmdWaiter(cmdID string, w *linkCmdWaiter) {
	a.cmdMu.Lock()
	if a.cmdWaiters[cmdID] == w {
		delete(a.cmdWaiters, cmdID)
	}
	a.cmdMu.Unlock()
}

func (a *App) notifyCmdWaiter(userID int64, res model.LinkCommandResult) {
	a.cmdMu.Lock()
	w := a.cmdWaiters[res.CommandID]
	a.cmdMu.Unlock()
	if w == nil || w.userID != userID {
		return
	}
	select {
	case w.ch <- res:
	default:
	}
}

func defaultLinkCommandTimeoutSec(kind string) int {
	switch kind {
	case model.LinkCmdGitBranch, model.LinkCmdGitCommit, model.LinkCmdGitMerge, model.LinkCmdGitResume, model.LinkCmdVerifyRun, model.LinkCmdGitLand, model.LinkCmdGitEnsureBranches,
		model.LinkCmdScriptRun, model.LinkCmdRunnerLaunch:
		return defaultLongLinkCmdTimeoutSec
	default:
		return defaultLinkCmdTimeoutSec
	}
}

// RunLinkCommand enqueues a command for userID's machine in SQLite, wakes the stream,
// and waits for ptm-link's result or timeout.
func (a *App) RunLinkCommand(ctx context.Context, userID int64, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
	machine = strings.TrimSpace(machine)
	cmd.Kind = strings.TrimSpace(cmd.Kind)
	if machine == "" || cmd.Kind == "" {
		return model.LinkCommandResult{}, model.NewAppError(model.ErrCodeValidation, "machine and command kind are required", "")
	}
	if !a.machineLinked(userID, machine) {
		return model.LinkCommandResult{}, model.NewAppError(
			model.ErrCodeConflict,
			fmt.Sprintf("ptm-link is not connected on %s", machine),
			`Check "ptm-link status" on that machine, or fall back to manual git steps (ptm_team {action: "merge_start"}).`,
		)
	}

	if cmd.TimeoutSec <= 0 {
		cmd.TimeoutSec = defaultLinkCommandTimeoutSec(cmd.Kind)
	}
	if cmd.TimeoutSec > maxLinkCmdTimeoutSec {
		cmd.TimeoutSec = maxLinkCmdTimeoutSec
	}
	cmd.Machine = machine
	if len(bytes.TrimSpace(cmd.Payload)) == 0 {
		cmd.Payload = json.RawMessage("{}")
	}

	st := store.ForUser(a.conn, userID)
	if err := checkDispatchAllowed(ctx, st, machine, cmd.Kind); err != nil {
		return model.LinkCommandResult{}, err
	}
	enqueued, err := st.EnqueueLinkCommand(ctx, cmd)
	if err != nil {
		return model.LinkCommandResult{}, err
	}

	waiter := a.registerCmdWaiter(enqueued.ID, userID)
	defer a.unregisterCmdWaiter(enqueued.ID, waiter)
	a.wakeLinkStreams(userID, machine)

	timeout := time.Duration(enqueued.TimeoutSec) * time.Second
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	poll := time.NewTicker(linkCmdFallbackPollInterval)
	defer poll.Stop()

	for {
		select {
		case res := <-waiter.ch:
			return res, nil
		case <-poll.C:
			stored, err := st.GetLinkCommand(ctx, enqueued.ID)
			if err == nil && stored.Status != model.CommandQueued && stored.Status != model.CommandDispatched {
				return stored.Outcome(), nil
			}
		case <-timer.C:
			a.completeCommandBestEffort(userID, enqueued.ID, model.CommandTimedOut, nil,
				fmt.Sprintf("%s on %s timed out after %s", enqueued.Kind, machine, timeout),
				int64(timeout/time.Millisecond))
			a.stopLinkCommands(userID, machine)
			return model.LinkCommandResult{}, model.NewAppError(
				model.ErrCodeGeneral,
				fmt.Sprintf("%s on %s timed out after %s", enqueued.Kind, machine, timeout),
				`Check "ptm-link status" and local git/verify state on that machine.`,
			)
		case <-ctx.Done():
			// The server is stopping: a dispatch run's step stays open, so ptm-link's result is
			// still stored and the run continues from it after the restart (PTM-911).
			if cmd.RunID != 0 && model.OutlivesServer(cmd.Kind) {
				return model.LinkCommandResult{}, ctx.Err()
			}
			a.completeCommandBestEffort(userID, enqueued.ID, model.CommandCancelled, nil, "caller cancelled", 0)
			a.stopLinkCommands(userID, machine)
			return model.LinkCommandResult{}, ctx.Err()
		}
	}
}

// stopLinkCommands has machine's streams look for commands that ended without their result, so
// that ptm-link stops them (PTM-918).
func (a *App) stopLinkCommands(userID int64, machine string) {
	a.cmdStops.Add(1)
	a.wakeLinkStreams(userID, machine)
}

// lateResultText says on the task how a command ended whose caller had stopped waiting.
func lateResultText(cmd model.LinkCommand, res model.LinkCommandResult) string {
	head := fmt.Sprintf("%s on %s ended after its caller had stopped waiting: ", cmd.Kind, cmd.Machine)
	if !res.OK {
		return head + "it failed: " + orDefault(res.Error, "no reason given")
	}
	switch cmd.Kind {
	case model.LinkCmdGitBranch:
		var r model.WorktreeResult
		_ = json.Unmarshal(payloadOrEmpty(res.Result), &r)
		return head + fmt.Sprintf("the worktree %s on %s is ready.", r.WorktreePath, r.Branch)
	case model.LinkCmdGitCommit:
		var r model.CommitResult
		_ = json.Unmarshal(payloadOrEmpty(res.Result), &r)
		return head + fmt.Sprintf("committed %s on %s.", r.ShortSHA, r.Branch)
	}
	var r model.MergeResult
	_ = json.Unmarshal(payloadOrEmpty(res.Result), &r)
	switch r.Status {
	case model.MergeStatusMerged:
		where := "not pushed: there is no remote"
		if r.Pushed {
			where = "pushed"
		}
		text := head + fmt.Sprintf("%s is merged, %s at %s (%s).", r.Branch, r.ParentBranch, r.ShortSHA, where)
		if r.CleanupWarning != "" {
			text += " Warning: " + r.CleanupWarning
		}
		return text
	case model.MergeStatusPROpened:
		return head + fmt.Sprintf("the pull request %s is open. Call git_merge again so that the task waits on it.", r.PRURL)
	case model.MergeStatusConflict:
		return head + fmt.Sprintf("merging %s into %s stopped at a conflict. Call git_resume to see it.", r.ParentBranch, r.Branch)
	case model.MergeStatusVerifyFailed:
		text := head + r.Branch + " was not merged, its checks failed."
		if r.Verify != nil {
			text += "\n\n" + r.Verify.Summary
		}
		return text
	case model.MergeStatusQueued:
		return head + r.Branch + " was not merged, another agent has the merge turn."
	}
	return head + orDefault(r.Status, "done") + "."
}

func (a *App) completeCommandBestEffort(userID int64, cmdID, status string, result json.RawMessage, errText string, durationMs int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = store.ForUser(a.conn, userID).CompleteLinkCommand(ctx, cmdID, status, result, errText, durationMs)
}

// stopStrayWorker stops the worker of a launch nobody waits for any more: ptm-link reported its
// success after the command had timed out, or after its run ended.
func (a *App) stopStrayWorker(user int64, cmd model.LinkCommand, res model.LinkCommandResult) {
	var p model.RunnerLaunchPayload
	var h model.RunnerHandle
	if json.Unmarshal(payloadOrEmpty(cmd.Payload), &p) != nil || json.Unmarshal(payloadOrEmpty(res.Result), &h) != nil || h.ExternalID == "" {
		return
	}
	h.Adapter = orDefault(h.Adapter, p.Adapter)
	payload, err := json.Marshal(model.RunnerCancelPayload{Handle: h, Reason: model.StopUser})
	if err != nil {
		return
	}
	a.background(user, "stop a worker launched too late", func(ctx context.Context, _ *dispatch.Orchestrator) error {
		out, err := a.RunLinkCommand(ctx, user, cmd.Machine, model.LinkCommand{Kind: model.LinkCmdRunnerCancel, ProjectKey: cmd.ProjectKey, TaskKey: cmd.TaskKey, RunID: cmd.RunID, Payload: payload})
		if err == nil && !out.OK {
			err = fmt.Errorf("%s on %s: %s", h.ExternalID, cmd.Machine, out.Error)
		}
		return err
	}, nil, nil)
}

// serveLinkCommandResult records a finished LinkCommand result from ptm-link (POST /v1/link/command-result).
func (a *App) serveLinkCommandResult(w http.ResponseWriter, r *http.Request) {
	var in model.LinkCommandResult
	if err := decodeLinkBody(w, r, &in); err != nil {
		a.writeErr(w, err)
		return
	}
	in.CommandID = strings.TrimSpace(in.CommandID)
	if in.CommandID == "" {
		a.writeErr(w, model.NewAppError(model.ErrCodeValidation, "command_id is required", ""))
		return
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		if in.OK {
			status = model.CommandSucceeded
		} else {
			status = model.CommandFailed
		}
	}
	in.Status = status

	storedResult := in.Result
	if !in.OK && len(bytes.TrimSpace(storedResult)) == 0 && (in.ErrorCode != "" || in.Hint != "") {
		if b, err := json.Marshal(struct {
			ErrorCode string `json:"error_code,omitempty"`
			Hint      string `json:"hint,omitempty"`
		}{ErrorCode: in.ErrorCode, Hint: in.Hint}); err == nil {
			storedResult = b
		}
	}

	user := principal(r.Context())
	st := store.ForUser(a.conn, user.ID)
	stored, err := st.CompleteLinkCommand(r.Context(), in.CommandID, status, storedResult, in.Error, in.DurationMs)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	if stored.Kind == model.LinkCmdRunnerLaunch && in.OK && stored.Status != model.CommandSucceeded {
		a.stopStrayWorker(user.ID, stored, in)
	} else if err := bindLaunchedSession(r.Context(), st, stored, in); err != nil {
		a.logf("%v", err)
	}
	if unheard := stored.Status == model.CommandTimedOut || stored.Status == model.CommandCancelled; unheard && model.FinishesAlone(stored.Kind) &&
		(in.Status == model.CommandSucceeded || in.Status == model.CommandFailed) {
		if err := st.RecordLateLinkResult(r.Context(), stored.ID, in.OK, storedResult, lateResultText(stored, in)); err != nil {
			a.logf("late result of %s %s: %v", stored.Kind, stored.ID, err)
		}
	}
	a.notifyCmdWaiter(user.ID, in)
	httpcore.WriteData(w, http.StatusOK, map[string]any{"ok": true})
}
