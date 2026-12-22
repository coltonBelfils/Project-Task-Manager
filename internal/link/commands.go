package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	linkgit "ptm/internal/link/git"
	linkverify "ptm/internal/link/verify"
	"ptm/internal/model"
)

const (
	maxLinkCommandWorkers   = 4
	maxCachedCommandResults = 256
	defaultCmdExecTimeout   = 60 * time.Second
	defaultLongCmdTimeout   = 300 * time.Second
	maxCmdExecTimeout       = 1800 * time.Second
)

type cachedCommandResult struct {
	inFlight bool
	result   model.LinkCommandResult
}

type commandError struct {
	Code    string
	Message string
	Hint    string
}

func (e *commandError) Error() string { return e.Message }

func newCmdError(code, msg, hint string) *commandError {
	return &commandError{Code: code, Message: msg, Hint: hint}
}

// dispatchCommandLocked schedules cmd asynchronously in a bounded worker goroutine,
// deduplicating duplicate deliveries of the same command ID. Caller holds d.mu.
func (d *Daemon) dispatchCommandLocked(ctx context.Context, cmd model.LinkCommand) {
	id := strings.TrimSpace(cmd.ID)
	if id == "" {
		return
	}
	cmd.ID = id

	d.cmdMu.Lock()
	if d.cmdSem == nil {
		d.cmdSem = make(chan struct{}, maxLinkCommandWorkers)
	}
	if d.dispatchSem == nil {
		d.dispatchSem = make(chan struct{}, maxDispatchWorkers)
	}
	if d.cmdCache == nil {
		d.cmdCache = make(map[string]cachedCommandResult)
	}
	if prev, ok := d.cmdCache[id]; ok {
		if prev.inFlight {
			d.cmdMu.Unlock()
			return
		}
		cached := prev.result
		d.cmdMu.Unlock()
		go d.postCommandResult(ctx, cached)
		return
	}
	if d.draining && longDispatchCommand(cmd.Kind) {
		d.cmdMu.Unlock()
		// Not cached: nothing ran, so the same command may be sent again.
		go d.postCommandResult(ctx, model.LinkCommandResult{CommandID: id, Status: model.CommandFailed,
			ErrorCode: model.ErrCodeLinkUpdating, Error: fmt.Sprintf("ptm-link on %s is updating and takes no new work", d.Machine),
			Hint: "Send it again in a few minutes."})
		return
	}
	d.cmdCache[id] = cachedCommandResult{inFlight: true}
	if d.inflight == nil {
		d.inflight = map[string]inflightCommand{}
	}
	runCtx, cancel := context.WithCancel(ctx)
	d.inflight[id] = inflightCommand{what: strings.TrimSpace(cmd.Kind + " " + cmd.TaskKey), cancel: cancel}
	d.cmdOrder = append(d.cmdOrder, id)
	d.pruneCommandCacheLocked()
	sem := d.cmdSem
	switch {
	case longDispatchCommand(cmd.Kind):
		sem = d.dispatchSem
	case controlCommand(cmd.Kind):
		sem = make(chan struct{}, 1) // its own: it never waits
	}
	d.cmdMu.Unlock()

	go d.executeAndReportCommand(ctx, runCtx, sem, cmd)
}

func (d *Daemon) pruneCommandCacheLocked() {
	if len(d.cmdOrder) <= maxCachedCommandResults {
		return
	}
	kept := d.cmdOrder[:0]
	excess := len(d.cmdOrder) - maxCachedCommandResults
	for _, oldID := range d.cmdOrder {
		entry, ok := d.cmdCache[oldID]
		if !ok {
			continue
		}
		if excess > 0 && !entry.inFlight {
			delete(d.cmdCache, oldID)
			excess--
			continue
		}
		kept = append(kept, oldID)
	}
	d.cmdOrder = kept
}

func (d *Daemon) finishCommandCache(id string, res model.LinkCommandResult) {
	d.cmdMu.Lock()
	if d.cmdCache == nil {
		d.cmdCache = make(map[string]cachedCommandResult)
	}
	d.cmdCache[id] = cachedCommandResult{inFlight: false, result: res}
	d.cmdMu.Unlock()
}

// executeAndReportCommand runs cmd under runCtx, which a drain may cancel, and posts its
// result under ctx.
func (d *Daemon) executeAndReportCommand(ctx, runCtx context.Context, sem chan struct{}, cmd model.LinkCommand) {
	defer func() {
		d.cmdMu.Lock()
		d.inflight[cmd.ID].cancel()
		delete(d.inflight, cmd.ID)
		d.cmdMu.Unlock()
	}()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-runCtx.Done():
		res := model.LinkCommandResult{
			CommandID: cmd.ID,
			OK:        false,
			Status:    model.CommandCancelled,
			ErrorCode: "CANCELLED",
			Error:     "daemon stopped before command started",
		}
		d.finishCommandCache(cmd.ID, res)
		if ctx.Err() == nil {
			d.postCommandResult(ctx, res)
		}
		return
	}

	res := d.runCommand(runCtx, cmd)
	d.finishCommandCache(cmd.ID, res)
	d.postCommandResult(ctx, res)
}

// postCommandResult reports a command's result, trying again when the server cannot be reached
// or fails. A result the server refuses is replaced by a small failure that says so: without
// it the caller would wait for its timeout, and the command would be sent again and again.
func (d *Daemon) postCommandResult(ctx context.Context, res model.LinkCommandResult) {
	if strings.TrimSpace(d.Client.Server) == "" {
		return
	}
	for try := range 3 {
		postCtx := ctx
		var cancel context.CancelFunc
		if postCtx.Err() != nil {
			postCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		}
		err := d.Client.PostCommandResult(postCtx, res)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			return
		}
		var app *model.AppError
		if errors.As(err, &app) && app.Code != model.ErrCodeGeneral {
			d.Logf("command result %s (%s, %d bytes) refused: %v", res.CommandID, res.Status, len(res.Result), err)
			if app.Code == model.ErrCodeValidation && res.ErrorCode != model.ErrCodeResultRejected {
				d.postCommandResult(ctx, model.LinkCommandResult{CommandID: res.CommandID, Status: model.CommandFailed,
					ErrorCode: model.ErrCodeResultRejected, DurationMs: res.DurationMs,
					Error: fmt.Sprintf("the command ended on %s (%s), but the server refused its result: %s", d.Machine, res.Status, app.Message),
					Hint:  "What the command did stands: look at the repository there before you run it again."})
			}
			return
		}
		if try == 2 {
			d.Logf("command result %s (%s): %v", res.CommandID, res.Status, err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func commandTimeout(cmd model.LinkCommand) time.Duration {
	if cmd.TimeoutSec > 0 {
		t := time.Duration(cmd.TimeoutSec) * time.Second
		if t > maxCmdExecTimeout {
			return maxCmdExecTimeout
		}
		return t
	}
	switch cmd.Kind {
	case model.LinkCmdGitMerge, model.LinkCmdGitResume, model.LinkCmdVerifyRun,
		model.LinkCmdScriptRun, model.LinkCmdRunnerLaunch:
		return defaultLongCmdTimeout
	default:
		return defaultCmdExecTimeout
	}
}

func (d *Daemon) runCommand(ctx context.Context, cmd model.LinkCommand) model.LinkCommandResult {
	cmdCtx, cancel := context.WithTimeout(ctx, commandTimeout(cmd))
	defer cancel()

	start := time.Now()
	val, err := d.executeCommandKind(cmdCtx, cmd)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		return buildCommandErrorResult(cmd.ID, err, cmdCtx.Err(), dur)
	}
	raw, mErr := json.Marshal(val)
	if mErr != nil {
		return buildCommandErrorResult(cmd.ID, mErr, nil, dur)
	}
	return model.LinkCommandResult{
		CommandID:  cmd.ID,
		OK:         true,
		Status:     model.CommandSucceeded,
		Result:     raw,
		DurationMs: dur,
	}
}

// decodeCmdPayload decodes a command's payload; label names the command in the error.
func decodeCmdPayload[T any](cmd model.LinkCommand, label string) (T, error) {
	var p T
	if err := json.Unmarshal(payloadBytes(cmd.Payload), &p); err != nil {
		return p, newCmdError(model.ErrCodeValidation, fmt.Sprintf("invalid %s payload: %v", label, err), "")
	}
	return p, nil
}

func (d *Daemon) executeCommandKind(ctx context.Context, cmd model.LinkCommand) (any, error) {
	switch cmd.Kind {
	case model.LinkCmdGitBranch:
		return d.runGitBranchCmd(ctx, cmd)
	case model.LinkCmdGitEnsureBranches:
		return d.runGitEnsureBranchesCmd(ctx, cmd)
	case model.LinkCmdGitLand:
		return d.runGitLandCmd(ctx, cmd)
	case model.LinkCmdGitCommit:
		return d.runGitCommitCmd(ctx, cmd)
	case model.LinkCmdGitMerge:
		return d.runGitMergeCmd(ctx, cmd)
	case model.LinkCmdGitResume:
		return d.runGitResumeCmd(ctx, cmd)
	case model.LinkCmdGitStatus:
		return d.runGitStatusCmd(ctx, cmd)
	case model.LinkCmdGitTeardown:
		return d.runGitTeardownCmd(ctx, cmd)
	case model.LinkCmdWaitGH:
		return d.runWaitGHCmd(ctx, cmd)
	case model.LinkCmdVerifyRun:
		return d.runVerifyRunCmd(ctx, cmd)
	default:
		if model.IsDispatchCommand(cmd.Kind) {
			return d.executeDispatch(ctx, cmd)
		}
		return nil, newCmdError("UNSUPPORTED_COMMAND", fmt.Sprintf("unsupported link command %q", cmd.Kind), "")
	}
}

// runGitBranchCmd runs a git.branch command.
func (d *Daemon) runGitBranchCmd(ctx context.Context, cmd model.LinkCommand) (any, error) {
	p, err := decodeCmdPayload[model.GitBranchPayload](cmd, "git.branch")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.TaskKey) == "" {
		p.TaskKey = strings.TrimSpace(cmd.TaskKey)
	}
	opts := linkgit.PrepareWorktreeOptions{
		RepoDir:      p.RepoDir,
		TaskKey:      p.TaskKey,
		Branch:       p.Branch,
		ParentBranch: p.ParentBranch,
		Remote:       p.Remote,
		Fetch:        p.Fetch,
		WorktreeDir:  p.WorktreeDir,
		BindExisting: p.BindExisting,
		Ancestors:    p.Ancestors,
		BaseBranch:   p.BaseBranch,
	}
	if opts.RepoDir == "" && p.Agent != "" {
		opts.RepoDir = d.sessionCheckout(p.Agent)
	}
	if !opts.BindExisting && strings.TrimSpace(opts.Branch) == "" && opts.RepoDir != "" {
		if info, err := d.gitEngine().InspectRepo(ctx, opts.RepoDir); err == nil && info.IsLinkedWorktree && !info.Detached && info.Branch != "" {
			opts.BindExisting = true
			if opts.WorktreeDir == "" {
				opts.WorktreeDir = info.CheckoutRoot
			}
		}
	}
	return d.GitPrepareWorktree(ctx, p.Agent, opts)
}

// runGitEnsureBranchesCmd runs a git.ensure_branches command.
func (d *Daemon) runGitEnsureBranchesCmd(ctx context.Context, cmd model.LinkCommand) (any, error) {
	p, err := decodeCmdPayload[model.GitEnsureBranchesPayload](cmd, "git.ensure_branches")
	if err != nil {
		return nil, err
	}
	dir := p.RepoDir
	if dir == "" && p.Agent != "" {
		dir = d.sessionCheckout(p.Agent)
	}
	eng := d.gitEngine()
	if p.Fetch {
		if _, err := eng.Fetch(ctx, dir, linkgit.FetchOptions{Remote: p.Remote, AllowMissingRemote: true}); err != nil {
			return nil, err
		}
	}
	chain, err := eng.EnsureAncestorBranches(ctx, dir, p.Ancestors, p.BaseBranch, p.Remote)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ancestors": chain}, nil
}

// runGitLandCmd runs a git.land command.
func (d *Daemon) runGitLandCmd(ctx context.Context, cmd model.LinkCommand) (any, error) {
	p, err := decodeCmdPayload[model.GitLandPayload](cmd, "git.land")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.TaskKey) == "" {
		p.TaskKey = strings.TrimSpace(cmd.TaskKey)
	}
	res, err := d.GitLand(ctx, p)
	return trimMerge(res), err
}

// runGitCommitCmd runs a git.commit command.
func (d *Daemon) runGitCommitCmd(ctx context.Context, cmd model.LinkCommand) (any, error) {
	p, err := decodeCmdPayload[model.GitCommitPayload](cmd, "git.commit")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.TaskKey) == "" {
		p.TaskKey = strings.TrimSpace(cmd.TaskKey)
	}
	res, err := d.GitCommit(ctx, p.Agent, linkgit.CommitOptions{
		WorktreeDir: p.WorktreeDir,
		Files:       p.Files,
		Message:     p.Message,
		TaskKey:     p.TaskKey,
		TaskTitle:   p.TaskTitle,
	})
	return trimCommit(res), err
}

// runGitMergeCmd runs a git.merge command.
func (d *Daemon) runGitMergeCmd(ctx context.Context, cmd model.LinkCommand) (any, error) {
	p, err := decodeCmdPayload[model.GitMergePayload](cmd, "git.merge")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.TaskKey) == "" {
		p.TaskKey = strings.TrimSpace(cmd.TaskKey)
	}
	if p.TaskGuessed {
		if err := d.dropWrongGuess(ctx, p.Agent, p.WorktreeDir, p.Branch, p.Strategy == model.MergePR, &p.TaskKey, &p.Ancestors, &p.BaseBranch); err != nil {
			return nil, err
		}
	}
	res, err := d.GitMerge(ctx, p.Agent, linkgit.MergeOptions{
		WorktreeDir:     p.WorktreeDir,
		Branch:          p.Branch,
		ParentBranch:    p.ParentBranch,
		Remote:          p.Remote,
		TaskKey:         p.TaskKey,
		Agent:           p.Agent,
		SkipVerify:      p.SkipVerify,
		KeepWorktree:    p.KeepWorktree,
		KeepBranch:      p.KeepBranch,
		RemoveUnmanaged: p.RemoveUnmanaged,
		MaxPushRetries:  p.MaxPushRetries,
		Strategy:        p.Strategy,
		PRTitle:         p.PRTitle,
		PRBody:          p.PRBody,
		Ancestors:       p.Ancestors,
		BaseBranch:      p.BaseBranch,
		RepoDir:         p.RepoDir,
		Head:            p.Head,
	})
	return trimMerge(res), err
}

// runGitResumeCmd runs a git.resume command.
func (d *Daemon) runGitResumeCmd(ctx context.Context, cmd model.LinkCommand) (any, error) {
	p, err := decodeCmdPayload[model.GitResumePayload](cmd, "git.resume")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.TaskKey) == "" {
		p.TaskKey = strings.TrimSpace(cmd.TaskKey)
	}
	if p.TaskGuessed {
		if err := d.dropWrongGuess(ctx, p.Agent, p.WorktreeDir, p.Branch, p.Strategy == model.MergePR && !p.Abort, &p.TaskKey, &p.Ancestors, &p.BaseBranch); err != nil {
			return nil, err
		}
	}
	res, err := d.GitResumeMerge(ctx, p.Agent, linkgit.ResumeMergeOptions{
		WorktreeDir:     p.WorktreeDir,
		Branch:          p.Branch,
		ParentBranch:    p.ParentBranch,
		Remote:          p.Remote,
		TaskKey:         p.TaskKey,
		Agent:           p.Agent,
		Abort:           p.Abort,
		SkipVerify:      p.SkipVerify,
		KeepWorktree:    p.KeepWorktree,
		KeepBranch:      p.KeepBranch,
		RemoveUnmanaged: p.RemoveUnmanaged,
		MaxPushRetries:  p.MaxPushRetries,
		Strategy:        p.Strategy,
		PRTitle:         p.PRTitle,
		PRBody:          p.PRBody,
		Ancestors:       p.Ancestors,
		BaseBranch:      p.BaseBranch,
		RepoDir:         p.RepoDir,
		Head:            p.Head,
	})
	return trimMerge(res), err
}

// runGitStatusCmd runs a git.status command.
func (d *Daemon) runGitStatusCmd(ctx context.Context, cmd model.LinkCommand) (any, error) {
	p, err := decodeCmdPayload[model.GitStatusPayload](cmd, "git.status")
	if err != nil {
		return nil, err
	}
	return d.GitStatus(ctx, p.Agent, p.Dir)
}

// runGitTeardownCmd runs a git.teardown command.
func (d *Daemon) runGitTeardownCmd(ctx context.Context, cmd model.LinkCommand) (any, error) {
	p, err := decodeCmdPayload[model.GitTeardownPayload](cmd, "git.teardown")
	if err != nil {
		return nil, err
	}
	return d.GitTeardown(ctx, p.Agent, linkgit.TeardownOptions{
		RepoDir:         p.RepoDir,
		Branch:          p.Branch,
		WorktreePath:    p.WorktreePath,
		KeepBranch:      p.KeepBranch,
		Force:           p.Force,
		RemoveUnmanaged: p.RemoveUnmanaged,
	})
}

// runWaitGHCmd runs a wait.gh command.
func (d *Daemon) runWaitGHCmd(ctx context.Context, cmd model.LinkCommand) (any, error) {
	p, err := decodeCmdPayload[model.WaitGHPayload](cmd, "wait.gh")
	if err != nil {
		return nil, err
	}
	return d.WaitGH(ctx, p)
}

// runVerifyRunCmd runs a verify.run command.
func (d *Daemon) runVerifyRunCmd(ctx context.Context, cmd model.LinkCommand) (any, error) {
	p, err := decodeCmdPayload[model.VerifyRunPayload](cmd, "verify.run")
	if err != nil {
		return nil, err
	}
	dir := strings.TrimSpace(p.Dir)
	if dir == "" && p.Agent != "" {
		dir = d.sessionCheckout(p.Agent)
	}
	if dir == "" {
		return nil, newCmdError(model.ErrCodeValidation, "dir is required for verify.run", "")
	}
	taskKey := strings.TrimSpace(p.TaskKey)
	if taskKey == "" {
		taskKey = strings.TrimSpace(cmd.TaskKey)
	}
	commands, fileRefs, policy := p.Commands, p.FileRefs, p.Policy
	if taskKey != "" && len(commands) == 0 && len(fileRefs) == 0 && policy == "" && strings.TrimSpace(d.Client.Server) != "" {
		spec, err := d.Client.VerifySpec(ctx, taskKey)
		if err != nil {
			return nil, err
		}
		taskKey = spec.Key
		commands, fileRefs, policy = spec.VerifyCmds, spec.FileRefs, string(spec.FileScopePolicy)
	}
	res := linkverify.Run(ctx, linkverify.Spec{
		TaskKey:   taskKey,
		Dir:       dir,
		Commands:  commands,
		FileRefs:  fileRefs,
		Policy:    policy,
		Base:      p.Base,
		KeepGoing: p.KeepGoing,
	}, linkverify.ShellExec, d.gitEngine())
	if !p.NoReport && taskKey != "" && res.Ran() && strings.TrimSpace(d.Client.Server) != "" {
		_, _ = d.Client.ReportVerify(ctx, taskKey, res.Passed)
	}
	return res, nil
}

func (d *Daemon) sessionCheckout(agent string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.sessionByAgentLocked(agent); s != nil {
		if s.root != "" {
			return s.root
		}
		return s.repo
	}
	return ""
}

func payloadBytes(raw json.RawMessage) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return []byte("{}")
	}
	return trimmed
}

func buildCommandErrorResult(cmdID string, err error, ctxErr error, durMs int64) model.LinkCommandResult {
	res := model.LinkCommandResult{
		CommandID:  cmdID,
		OK:         false,
		Status:     model.CommandFailed,
		ErrorCode:  "COMMAND_FAILED",
		Error:      err.Error(),
		DurationMs: durMs,
	}

	var ce *commandError
	var ge *linkgit.Error
	var ae *model.AppError
	switch {
	case errors.As(err, &ce):
		res.ErrorCode = ce.Code
		res.Error = ce.Message
		res.Hint = ce.Hint
	case errors.As(err, &ge):
		res.ErrorCode = string(ge.Code)
		res.Error = ge.Error()
		res.Hint = ge.Hint
		if len(ge.Findings) > 0 {
			if raw, mErr := json.Marshal(struct {
				Findings []linkgit.SecretFinding `json:"findings"`
			}{Findings: ge.Findings}); mErr == nil {
				res.Result = raw
			}
		}
	case errors.As(err, &ae):
		res.ErrorCode = ae.Code
		res.Error = ae.Message
		res.Hint = ae.Hint
	}

	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		res.Status = model.CommandTimedOut
		res.ErrorCode = "TIMEOUT"
	} else if errors.Is(ctxErr, context.Canceled) || errors.Is(err, context.Canceled) {
		res.Status = model.CommandCancelled
		res.ErrorCode = "CANCELLED"
	}
	return res
}

// maxResultFiles is how many paths a merge or commit result names.
const maxResultFiles = 200

// trimFiles shortens files for a result; total is how many there were, or 0 if all are named.
func trimFiles(files []string) (short []string, total int) {
	if len(files) <= maxResultFiles {
		return files, 0
	}
	return files[:maxResultFiles:maxResultFiles], len(files)
}

// trimMerge is res with its file list shortened: what reads it wants a few names and a count.
func trimMerge(res *linkgit.MergeResult) *linkgit.MergeResult {
	if res == nil {
		return nil
	}
	out := *res
	out.Files, out.FilesTotal = trimFiles(res.Files)
	return &out
}

// trimCommit is trimMerge for a commit.
func trimCommit(res *linkgit.CommitResult) *linkgit.CommitResult {
	if res == nil {
		return nil
	}
	out := *res
	out.Files, out.FilesTotal = trimFiles(res.Files)
	out.Remaining, out.RemainingTotal = trimFiles(res.Remaining)
	return &out
}
