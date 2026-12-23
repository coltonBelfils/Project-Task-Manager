package git

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"ptm/internal/model"
)

const defaultMaxPushRetries = 3

// Merge strategies (model.MergeDirect, model.MergePR).
const (
	StrategyDirect = model.MergeDirect
	StrategyPR     = model.MergePR
)

// MergeTurnResult mirrors the server's merge-start response.
type MergeTurnResult struct {
	YourTurn bool     `json:"your_turn"`
	Branch   string   `json:"branch"`
	Ahead    []string `json:"ahead_of_you,omitempty"`
	Expired  string   `json:"expired,omitempty"`
}

// MergeDoneInfo describes a completed or yielded merge turn.
type MergeDoneInfo struct {
	Agent  string   `json:"agent"`
	Branch string   `json:"branch,omitempty"`
	Commit string   `json:"commit,omitempty"`
	Task   string   `json:"task,omitempty"`
	Files  []string `json:"files,omitempty"`
	GaveUp bool     `json:"gave_up,omitempty"`
}

// MergeTurnClient serializes merges across agents working against the same parent branch.
type MergeTurnClient interface {
	MergeStart(ctx context.Context, agent, branch string) (MergeTurnResult, error)
	MergeDone(ctx context.Context, info MergeDoneInfo) error
}

// VerifyFunc runs verification on the merged result in worktreeDir against baseSHA.
type VerifyFunc func(ctx context.Context, worktreeDir, baseSHA string) (*VerifyOutcome, error)

// MergeOptions configures Engine.Merge.
type MergeOptions struct {
	WorktreeDir     string
	Branch          string
	ParentBranch    string
	Remote          string
	TaskKey         string
	Agent           string
	Author          Author
	TurnClient      MergeTurnClient
	TaskLookup      TaskContextClient
	Verify          VerifyFunc
	SkipVerify      bool
	KeepWorktree    bool
	KeepBranch      bool
	RemoveUnmanaged bool
	MaxPushRetries  int
	// Ancestors are the task's parent tasks' integration branches, nearest first, and
	// BaseBranch what the outermost forks from (PTM-529). When the task's parent branch
	// is one of them, that branch and those above it first take in their own parents.
	Ancestors  []model.BranchAncestor
	BaseBranch string
	// RepoDir is the main checkout and Head a commit of the task branch: a merge whose worktree
	// is gone counts as merged if Head is in the parent branch (landedMerge).
	RepoDir string
	Head    string
	// Strategy is StrategyDirect ("" too) or StrategyPR. With StrategyPR the pipeline still
	// merges the parent into the task branch and verifies it, then pushes the task branch and
	// opens a pull request (PRTitle, PRBody) instead of landing on the parent branch.
	Strategy string
	PRTitle  string
	PRBody   string
}

// ResumeMergeOptions configures Engine.ResumeMerge. What is left empty comes from the paused merge.
type ResumeMergeOptions struct {
	MergeOptions
	Abort bool
}

// addWarning appends msg to the result's cleanup warning.
func addWarning(r *MergeResult, msg string) {
	r.CleanupWarning = strings.TrimPrefix(r.CleanupWarning+"; "+msg, "; ")
}

type mergeContext struct {
	info         *RepoInfo
	worktreePath string
	branch       string
	parentBranch string
	remote       string
	explicitRem  bool
	taskKey      string
	agent        string
	rec          *BranchRecord
}

// mergeTurn is the merge turn Merge may hold on the parent branch.
type mergeTurn struct {
	client  MergeTurnClient
	agent   string
	branch  string
	held    bool
	expired string
	stop    func() // ends renew
}

// turnRenewEvery is well below the time after which the server ends a quiet agent's turn.
var turnRenewEvery = 5 * time.Minute

// renew keeps the held turn from expiring while the merge runs. Starting a turn again that
// one holds only shows that its agent is still there.
func (t *mergeTurn) renew(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	t.stop = func() { cancel(); <-done }
	go func() {
		defer close(done)
		tick := time.NewTicker(turnRenewEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				_, _ = t.client.MergeStart(ctx, t.agent, t.branch)
			}
		}
	}()
}

// stopRenew must come before the turn is ended, or a late renewal would start another.
func (t *mergeTurn) stopRenew() {
	if t.stop != nil {
		t.stop()
	}
}

// release gives the turn up (GaveUp) if it is held. It still reaches the server when ctx
// has been cancelled.
func (t *mergeTurn) release(ctx context.Context) {
	if !t.held || t.client == nil {
		return
	}
	t.held = false
	t.stopRenew()
	relCtx := ctx
	if relCtx.Err() != nil {
		var cancel context.CancelFunc
		relCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	_ = t.client.MergeDone(relCtx, MergeDoneInfo{Agent: t.agent, Branch: t.branch, GaveUp: true})
}

// mergeProgress is what the merge attempts have established so far.
type mergeProgress struct {
	mergedSHA    string
	shortSHA     string
	changedFiles []string
	pushed       bool
	pushAttempts int
	lastVerify   *VerifyOutcome
	// behind says that the push landed but the local parent branch could not follow it.
	behind string
}

// result is a MergeResult with mc's repository, worktree and branches filled in.
func (mc *mergeContext) result(status string) *MergeResult {
	return &MergeResult{
		Status:       status,
		MainRoot:     mc.info.MainRoot,
		WorktreePath: mc.worktreePath,
		Branch:       mc.branch,
		ParentBranch: mc.parentBranch,
		Remote:       mc.remote,
	}
}

// authorEnv makes git commit as author.
func authorEnv(author Author) []string {
	return []string{
		"GIT_AUTHOR_NAME=" + author.Name,
		"GIT_AUTHOR_EMAIL=" + author.Email,
		"GIT_COMMITTER_NAME=" + author.Name,
		"GIT_COMMITTER_EMAIL=" + author.Email,
	}
}

// Merge runs the deterministic merge, conflict-packet, verify gate, fast-forward,
// non-force push with retry, merge_done, and teardown pipeline.
func (e *Engine) Merge(ctx context.Context, opts MergeOptions) (*MergeResult, error) {
	ctx, unlock, err := e.lockRepo(ctx, opts.WorktreeDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	prMode, err := normalizeStrategy(opts.Strategy)
	if err != nil {
		return nil, err
	}
	if prMode {
		// A pull request lands nothing on the parent branch here, so no merge turn is needed.
		opts.TurnClient = nil
	}
	mc, err := e.resolveMergeContext(ctx, opts.WorktreeDir, opts.Branch, opts.ParentBranch, opts.Remote, opts.TaskKey, opts.Agent, opts.Ancestors)
	if err != nil {
		if res := e.landedMerge(ctx, opts); res != nil {
			return res, nil
		}
		return nil, err
	}
	if opts.TurnClient != nil && mc.agent == "" {
		return nil, newError(ErrValidation, "agent is required to acquire a merge turn", "")
	}
	if err := e.checkReadyToMerge(ctx, mc.worktreePath); err != nil {
		return nil, err
	}
	if err := e.checkPausedMerge(ctx, mc); err != nil {
		return nil, err
	}
	author, err := e.ResolveAuthor(ctx, mc.worktreePath, opts.Author)
	if err != nil {
		return nil, err
	}
	if !prMode {
		if err := e.ensureParentCheckoutClean(ctx, mc.info.MainRoot, mc.parentBranch); err != nil {
			return nil, err
		}
	}

	turn := &mergeTurn{client: opts.TurnClient, agent: mc.agent, branch: mc.parentBranch}
	if opts.TurnClient != nil {
		t, err := opts.TurnClient.MergeStart(ctx, mc.agent, mc.parentBranch)
		if err != nil {
			return nil, err
		}
		if !t.YourTurn {
			res := mc.result(MergeStatusQueued)
			res.AheadOfYou, res.ExpiredTurn = t.Ahead, t.Expired
			return res, nil
		}
		turn.held, turn.expired = true, t.Expired
		turn.renew(ctx)
		defer turn.stopRenew()
	}

	maxRetries := opts.MaxPushRetries
	if maxRetries <= 0 {
		maxRetries = defaultMaxPushRetries
	}
	env := authorEnv(author)
	p := &mergeProgress{}
	for attempt := 1; attempt <= maxRetries; attempt++ {
		res, retry, err := e.mergeAttempt(ctx, mc, opts, prMode, turn, env, p, attempt < maxRetries)
		if err != nil || res != nil {
			return res, err
		}
		if !retry {
			break
		}
	}
	return e.finishMerge(context.WithoutCancel(ctx), mc, opts, turn, p)
}

// landedMerge recognizes a merge that an earlier try landed and whose result was lost: that
// try removed the worktree, and opts.Head, a commit of the task branch, is in the parent
// branch. It returns nil when that cannot be shown.
func (e *Engine) landedMerge(ctx context.Context, opts MergeOptions) *MergeResult {
	head, parent := strings.TrimSpace(opts.Head), strings.TrimSpace(opts.ParentBranch)
	if prMode, err := normalizeStrategy(opts.Strategy); err != nil || prMode {
		return nil // opening a pull request keeps the worktree
	}
	if opts.RepoDir == "" || opts.WorktreeDir == "" || !commitID.MatchString(head) || parent == "" {
		return nil
	}
	if _, err := os.Stat(opts.WorktreeDir); !os.IsNotExist(err) {
		return nil
	}
	info, err := e.InspectRepo(ctx, opts.RepoDir)
	if err != nil || info.Unborn {
		return nil
	}
	remote := cmp.Or(strings.TrimSpace(opts.Remote), "origin")
	hasRemote, err := e.checkRemoteConfigured(ctx, info.MainRoot, remote, opts.Remote != "")
	if err != nil {
		return nil
	}
	ref := "refs/heads/" + parent
	if hasRemote { // landing means pushed: the local branch alone does not show that
		if _, err := e.Fetch(ctx, info.MainRoot, FetchOptions{Remote: remote}); err != nil {
			return nil
		}
		ref = "refs/remotes/" + remote + "/" + parent
	}
	if !e.isAncestor(ctx, info.MainRoot, head, ref) {
		return nil
	}
	res := &MergeResult{Status: MergeStatusMerged, MainRoot: info.MainRoot, WorktreePath: opts.WorktreeDir, Branch: opts.Branch,
		ParentBranch: parent, CommitSHA: head, ShortSHA: head[:min(len(head), 7)], Pushed: hasRemote}
	if hasRemote {
		res.Remote = remote
	}
	// The earlier try may have stopped between removing the worktree and deleting the branch.
	if branch := strings.TrimSpace(opts.Branch); !opts.KeepBranch && branch != "" && e.refExists(ctx, info.MainRoot, "refs/heads/"+branch) {
		td, err := e.Teardown(ctx, TeardownOptions{RepoDir: info.MainRoot, Branch: branch, WorktreePath: opts.WorktreeDir})
		if err != nil {
			res.CleanupWarning = err.Error()
		} else {
			res.Teardown = td
		}
	}
	return res
}

// commitID matches a full commit hash.
var commitID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// checkReadyToMerge refuses a worktree with a merge or rebase in progress or uncommitted changes.
func (e *Engine) checkReadyToMerge(ctx context.Context, worktreePath string) error {
	st, err := e.Status(ctx, worktreePath)
	if err != nil {
		return err
	}
	switch {
	case st.MergeInProgress:
		return newError(ErrMergeInProgress, "a merge is already in progress in this worktree", "resolve the conflicts, then call git_resume (gave_up: true to abort)")
	case st.RebaseInProgress:
		return newError(ErrMergeInProgress, "a rebase is currently in progress in this worktree", "finish or abort the rebase before merging")
	case st.Dirty:
		return newError(
			ErrWorktreeDirty,
			fmt.Sprintf("worktree %s has uncommitted changes (%s)", worktreePath, summarizePaths(st.ChangedPaths())),
			"create a checkpoint commit before merging",
		)
	}
	return nil
}

// checkPausedMerge refuses a merge while an earlier one is still to be resumed: a sync conflict
// is in another worktree, so checkReadyToMerge does not see it, and an agent may have committed
// a conflict with its markers.
func (e *Engine) checkPausedMerge(ctx context.Context, mc *mergeContext) error {
	ms, err := loadMergeState(mc.info.GitCommonDir, mc.branch)
	if err != nil || ms == nil {
		return err
	}
	if ms.SyncWorktree != "" {
		if st, err := e.Status(ctx, ms.SyncWorktree); err == nil && (st.MergeInProgress || st.Dirty) {
			return newError(ErrMergeInProgress, fmt.Sprintf("the merge of %s into %s is still being resolved in %s", ms.SyncParent, ms.SyncBranch, ms.SyncWorktree),
				"resolve the conflicts there, then call git_resume (gave_up: true to abort)")
		}
	}
	dir := cmp.Or(ms.SyncWorktree, mc.worktreePath)
	marked, err := markedFiles(dir, ms.Conflicted)
	if err != nil || len(marked) == 0 {
		return err
	}
	return newError(ErrMergeInProgress, fmt.Sprintf("conflict markers remain in %s in %s", strings.Join(marked, ", "), dir),
		"resolve them, then call git_resume")
}

// mergeAttempt is one pass of the merge pipeline: fetch, sync the ancestor chain, merge the
// parent branch in, verify, then open a pull request or publish to the parent branch. It
// returns a result to hand back as is (queued work, a conflict, failed checks, an opened
// pull request), retry when the parent branch moved and another attempt may succeed
// (canRetry), or neither once the merge has landed.
func (e *Engine) mergeAttempt(ctx context.Context, mc *mergeContext, opts MergeOptions, prMode bool, turn *mergeTurn,
	env []string, p *mergeProgress, canRetry bool) (*MergeResult, bool, error) {
	fail := func(err error) (*MergeResult, bool, error) {
		turn.release(ctx)
		return nil, false, err
	}
	hasRemote, err := e.checkRemoteConfigured(ctx, mc.info.MainRoot, mc.remote, mc.explicitRem)
	if err != nil {
		return fail(err)
	}
	if prMode && !hasRemote {
		return nil, false, newError(ErrRemoteFailed, fmt.Sprintf("the pr merge strategy needs a remote, and %q is not configured", mc.remote),
			"add the GitHub remote, or set the project's merge_strategy back to direct")
	}
	if hasRemote {
		if _, err := e.Fetch(ctx, mc.info.MainRoot, FetchOptions{Remote: mc.remote}); err != nil {
			return fail(err)
		}
	}
	if chain := chainFrom(opts.Ancestors, mc.parentBranch); len(chain) > 0 {
		_, sc, err := e.syncAncestorChain(ctx, mc.info, chain, opts.BaseBranch, mc.remote, hasRemote, env)
		if err != nil {
			return fail(err)
		}
		if sc != nil {
			res, err := e.syncConflictResult(ctx, mc, sc, turn.held, turn.expired, opts.TaskLookup)
			if err != nil { // nobody was told about the conflict, so nobody would resolve it
				if sc.Temp {
					e.removeSyncWorktree(context.WithoutCancel(ctx), mc.info.MainRoot, sc.WorktreePath)
				} else {
					e.abortMerge(ctx, sc.WorktreePath)
				}
				return fail(err)
			}
			return res, false, nil
		}
	}
	_, targetSHA, err := e.resolveTargetParent(ctx, mc.info.MainRoot, mc.parentBranch, mc.remote, hasRemote)
	if err != nil {
		return fail(err)
	}
	if conflict, err := e.mergeParentIn(ctx, mc, opts, turn, env, targetSHA); err != nil || conflict != nil {
		return conflict, false, err
	}
	if err := e.recordMergedHead(ctx, mc, targetSHA, p); err != nil {
		return fail(err)
	}

	if !opts.SkipVerify && opts.Verify != nil {
		// The checks can take minutes: other operations may use the repository meanwhile.
		// publishToParent then looks again whether the parent branch moved.
		var vOut *VerifyOutcome
		err := withoutRepoLock(ctx, func(ctx context.Context) (err error) {
			vOut, err = opts.Verify(ctx, mc.worktreePath, targetSHA)
			return err
		})
		if err != nil {
			return fail(err)
		}
		p.lastVerify = vOut
		if vOut != nil && !vOut.Passed && vOut.Status != "no_checks" {
			turn.release(ctx)
			res := mc.result(MergeStatusVerifyFailed)
			res.CommitSHA, res.ShortSHA, res.Files, res.ExpiredTurn, res.Verify = p.mergedSHA, p.shortSHA, p.changedFiles, turn.expired, vOut
			return res, false, nil
		}
	}

	if prMode {
		pr, err := e.pushAndOpenPR(ctx, mc, opts.PRTitle, opts.PRBody)
		if err != nil {
			return nil, false, err
		}
		_, _ = deleteMergeState(mc.info.GitCommonDir, mc.branch)
		res := mc.result(MergeStatusPROpened)
		res.CommitSHA, res.ShortSHA, res.Files, res.Pushed, res.PushAttempts, res.Verify = p.mergedSHA, p.shortSHA, p.changedFiles, true, 1, p.lastVerify
		res.PRNumber, res.PRURL, res.PRRepo, res.PRExisting = pr.Number, pr.URL, pr.Repo, pr.Existing
		return res, false, nil
	}

	retry, err := e.publishToParent(ctx, mc, turn, p, hasRemote, canRetry)
	return nil, retry, err
}

// mergeParentIn merges the parent branch (at targetSHA) into the task branch unless it is
// already in. A conflict saves the merge state and returns a conflict result; the merge
// turn stays held while the agent resolves it.
func (e *Engine) mergeParentIn(ctx context.Context, mc *mergeContext, opts MergeOptions, turn *mergeTurn, env []string, targetSHA string) (*MergeResult, error) {
	if e.isAncestor(ctx, mc.worktreePath, targetSHA, "HEAD") {
		return nil, nil
	}
	baseSHA := ""
	if mbOut, _, mbErr := e.run(ctx, mc.worktreePath, 0, nil, "merge-base", "HEAD", targetSHA); mbErr == nil {
		baseSHA = strings.TrimSpace(mbOut)
	}
	msg := fmt.Sprintf("Merge branch '%s' into %s", mc.parentBranch, mc.branch)
	_, mergeStderr, mergeErr := e.run(ctx, mc.worktreePath, 0, env, mergeArgs(msg, targetSHA)...)
	if mergeErr == nil {
		return nil, nil
	}
	if ranOutOfTime(mergeErr) {
		e.abortMerge(ctx, mc.worktreePath)
	}
	st, stErr := e.Status(ctx, mc.worktreePath)
	if stErr != nil || (!st.MergeInProgress && len(st.Conflicted) == 0) {
		turn.release(ctx)
		return nil, &Error{
			Code:    ErrGitCommand,
			Message: fmt.Sprintf("git merge %s into %s failed", mc.parentBranch, mc.branch),
			Stderr:  mergeStderr,
			Err:     mergeErr,
		}
	}
	packet, err := e.buildConflictPacket(ctx, mc.worktreePath, mc.branch, mc.parentBranch, baseSHA, targetSHA, opts.TaskLookup)
	if err != nil {
		turn.release(ctx)
		return nil, err
	}
	if err := saveMergeState(mc.info.GitCommonDir, MergeState{
		TaskKey:      mc.taskKey,
		Branch:       mc.branch,
		ParentBranch: mc.parentBranch,
		Remote:       mc.remote,
		BaseCommit:   baseSHA,
		TargetCommit: targetSHA,
		WorktreePath: mc.worktreePath,
		Agent:        mc.agent,
		TurnHeld:     turn.held,
		Conflicted:   conflictPaths(packet),
	}); err != nil {
		turn.release(ctx)
		return nil, err
	}
	// Keep the merge turn while the agent resolves conflicts and resumes.
	res := mc.result(MergeStatusConflict)
	res.ExpiredTurn, res.Conflict = turn.expired, packet
	return res, nil
}

// abortMerge drops a half-done merge in dir, which was clean before it, also when ctx has
// ended. It is git merge --abort, which refuses when git was stopped before it recorded the
// merge but after it had staged the result (a pre-merge-commit hook runs then).
func (e *Engine) abortMerge(ctx context.Context, dir string) {
	_, _, _ = e.run(context.WithoutCancel(ctx), dir, 0, nil, "reset", "--merge")
}

// mergeArgs are the arguments that merge commit whatever the user's merge.ff and
// branch.<name>.mergeOptions say.
func mergeArgs(msg, commit string) []string {
	return []string{"merge", "--ff", "--commit", "--no-squash", "--no-edit", "-m", msg, commit}
}

// recordMergedHead notes the merged HEAD and the files changed relative to targetSHA.
func (e *Engine) recordMergedHead(ctx context.Context, mc *mergeContext, targetSHA string, p *mergeProgress) error {
	var err error
	if p.mergedSHA, err = e.revParseCommit(ctx, mc.worktreePath, "HEAD"); err != nil {
		return err
	}
	shortOut, stderr, err := e.run(ctx, mc.worktreePath, 0, nil, "rev-parse", "--short", "HEAD")
	if err != nil {
		return &Error{Code: ErrGitCommand, Message: "git rev-parse --short HEAD failed", Stderr: stderr, Err: err}
	}
	p.shortSHA = strings.TrimSpace(shortOut)
	ch, err := e.ChangedSince(ctx, mc.worktreePath, targetSHA)
	if err != nil {
		return err
	}
	p.changedFiles = ch.Paths
	return nil
}

// publishToParent pushes the merged branch to the remote parent branch (non-force) and
// fast-forwards the local parent branch. retry means the parent moved meanwhile and
// canRetry allows another attempt. It is the last point where a cancelled ctx stops the merge:
// a push that has begun may land whatever happens to git, so from there the merge finishes.
func (e *Engine) publishToParent(ctx context.Context, mc *mergeContext, turn *mergeTurn, p *mergeProgress, hasRemote, canRetry bool) (bool, error) {
	if err := e.ensureParentCheckoutClean(ctx, mc.info.MainRoot, mc.parentBranch); err != nil {
		turn.release(ctx)
		return false, err
	}
	localParentRef := "refs/heads/" + mc.parentBranch
	if e.refExists(ctx, mc.info.MainRoot, localParentRef) {
		if !e.isAncestor(ctx, mc.info.MainRoot, localParentRef, p.mergedSHA) {
			if canRetry {
				return true, nil
			}
			turn.release(ctx)
			return false, newError(ErrNonFastForward, fmt.Sprintf("local %s moved and %s cannot fast-forward", mc.parentBranch, mc.branch), "merge again against the updated parent branch")
		}
	}
	if ctx.Err() != nil {
		turn.release(ctx)
		return false, ctx.Err()
	}
	ctx = context.WithoutCancel(ctx)
	if hasRemote {
		p.pushAttempts++
		// The merged commit, not the branch, which may have gone on while the checks ran.
		refspec := p.mergedSHA + ":refs/heads/" + mc.parentBranch
		if _, pushStderr, pushErr := e.run(ctx, mc.worktreePath, e.fetchTimeout(), nil, "push", "--", mc.remote, refspec); pushErr != nil {
			if isPushNonFastForward(pushStderr) {
				if canRetry {
					return true, nil
				}
				turn.release(ctx)
				return false, &Error{
					Code:    ErrPushRejected,
					Message: fmt.Sprintf("non-force push to %s/%s rejected after %d attempts", mc.remote, mc.parentBranch, p.pushAttempts),
					Stderr:  pushStderr,
					Err:     pushErr,
				}
			}
			turn.release(ctx)
			return false, &Error{
				Code:    ErrRemoteFailed,
				Message: fmt.Sprintf("git push to %s/%s failed", mc.remote, mc.parentBranch),
				Stderr:  pushStderr,
				Err:     pushErr,
			}
		}
		p.pushed = true
	}
	if err := e.fastForwardParent(ctx, mc.info.MainRoot, mc.parentBranch, p.mergedSHA); err != nil {
		if !p.pushed {
			turn.release(ctx)
			return false, err
		}
		// The work has landed: finish the merge, and leave the local branch to the user.
		p.behind = fmt.Sprintf("local %s is behind %s/%s (%v); to catch up run: %s",
			mc.parentBranch, mc.remote, mc.parentBranch, err, e.catchUpCommand(ctx, mc))
	}
	return false, nil
}

// catchUpCommand is the git command that brings the local parent branch up to its remote.
func (e *Engine) catchUpCommand(ctx context.Context, mc *mergeContext) string {
	worktrees, _ := e.listWorktrees(ctx, mc.info.MainRoot)
	for _, wt := range worktrees {
		if !wt.Bare && wt.Branch == mc.parentBranch {
			return fmt.Sprintf("git -C %q merge --ff-only %s/%s", wt.Path, mc.remote, mc.parentBranch)
		}
	}
	return fmt.Sprintf("git -C %q fetch %s %s:%s", mc.info.MainRoot, mc.remote, mc.parentBranch, mc.parentBranch)
}

// finishMerge runs after the merge landed: it clears the merge state, reports merge_done
// (which releases the turn), and tears the worktree down unless asked to keep it.
func (e *Engine) finishMerge(ctx context.Context, mc *mergeContext, opts MergeOptions, turn *mergeTurn, p *mergeProgress) (*MergeResult, error) {
	_, _ = deleteMergeState(mc.info.GitCommonDir, mc.branch)
	res := mc.result(MergeStatusMerged)
	res.CleanupWarning = p.behind
	if opts.TurnClient != nil {
		turn.stopRenew()
		if err := opts.TurnClient.MergeDone(ctx, MergeDoneInfo{
			Agent:  mc.agent,
			Branch: mc.parentBranch,
			Commit: p.mergedSHA,
			Task:   mc.taskKey,
			Files:  p.changedFiles,
		}); err != nil {
			// The work has landed all the same.
			addWarning(res, fmt.Sprintf("ptm could not record the merge (%v), so the other agents were not told about it", err))
			turn.release(ctx)
		}
		turn.held = false
	}
	res.CommitSHA, res.ShortSHA, res.Files = p.mergedSHA, p.shortSHA, p.changedFiles
	res.Pushed, res.PushAttempts, res.ExpiredTurn, res.Verify = p.pushed, p.pushAttempts, turn.expired, p.lastVerify
	if !opts.KeepWorktree {
		td, err := e.Teardown(ctx, TeardownOptions{
			RepoDir:         mc.info.MainRoot,
			Branch:          mc.branch,
			WorktreePath:    mc.worktreePath,
			KeepBranch:      opts.KeepBranch,
			RemoveUnmanaged: opts.RemoveUnmanaged,
		})
		if err != nil {
			addWarning(res, err.Error())
		} else {
			res.Teardown = td
		}
	}
	return res, nil
}

// resumeTarget is the paused merge ResumeMerge works on.
type resumeTarget struct {
	info         *RepoInfo
	branch       string
	worktreePath string
	ms           *MergeState
	parentBranch string
	remote       string
	taskKey      string
	agent        string
}

func (t *resumeTarget) result(status string) *MergeResult {
	return &MergeResult{
		Status:       status,
		MainRoot:     t.info.MainRoot,
		WorktreePath: t.worktreePath,
		Branch:       t.branch,
		ParentBranch: t.parentBranch,
		Remote:       t.remote,
	}
}

// ResumeMerge finalizes or aborts a paused conflict merge and runs the rest of the merge pipeline.
func (e *Engine) ResumeMerge(ctx context.Context, opts ResumeMergeOptions) (*MergeResult, error) {
	ctx, unlock, err := e.lockRepo(ctx, opts.WorktreeDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	t, err := e.resolveResumeTarget(ctx, opts)
	if err != nil {
		if !opts.Abort {
			if res := e.landedMerge(ctx, opts.MergeOptions); res != nil {
				return res, nil
			}
		}
		return nil, err
	}
	st, err := e.Status(ctx, t.worktreePath)
	if err != nil {
		return nil, err
	}
	if prMode, err := normalizeStrategy(opts.Strategy); err != nil {
		return nil, err
	} else if prMode {
		opts.TurnClient = nil
	}

	if opts.Abort {
		return e.abortPausedMerge(ctx, t, st, opts)
	}

	// The conflict is in the task's worktree or, when the parent branch's sync with its own
	// parent stopped, in that branch's.
	c := conflictedMerge{dir: t.worktreePath, branch: t.branch, parent: t.parentBranch}
	if t.ms != nil {
		c.base, c.target, c.conflicted = t.ms.BaseCommit, t.ms.TargetCommit, t.ms.Conflicted
	}
	inSync := t.ms != nil && t.ms.SyncBranch != ""
	if inSync {
		c.dir, c.branch, c.parent = t.ms.SyncWorktree, t.ms.SyncBranch, t.ms.SyncParent
		c.where = fmt.Sprintf(" (sync of %s with %s in %s)", c.branch, c.parent, c.dir)
	}
	packet, err := e.finishConflictedMerge(ctx, c, opts.Author, opts.TaskLookup)
	if err != nil {
		return nil, err
	}
	if packet != nil {
		res := t.result(MergeStatusConflict)
		res.Conflict = packet
		return res, nil
	}
	if inSync {
		if err := e.publishSync(ctx, t.info, t.ms); err != nil {
			return nil, err
		}
	}
	_, _ = deleteMergeState(t.info.GitCommonDir, t.branch)

	// For a sync, this syncs the rest of the chain too.
	mo := opts.MergeOptions
	mo.WorktreeDir, mo.Branch, mo.ParentBranch, mo.TaskKey, mo.Agent = t.worktreePath, t.branch, t.parentBranch, t.taskKey, t.agent
	if strings.TrimSpace(mo.Remote) == "" {
		// Merge refuses a remote that is named but missing, and t.remote may be only the default.
		if ok, err := e.checkRemoteConfigured(ctx, t.info.MainRoot, t.remote, false); err == nil && ok {
			mo.Remote = t.remote
		}
	}
	return e.Merge(ctx, mo)
}

// resolveResumeTarget finds the branch and worktree of the paused merge and fills in its
// parent branch, remote, task and agent from opts, the saved merge state and the branch
// record, in that order.
func (e *Engine) resolveResumeTarget(ctx context.Context, opts ResumeMergeOptions) (*resumeTarget, error) {
	info, err := e.InspectRepo(ctx, opts.WorktreeDir)
	if err != nil {
		return nil, err
	}
	if info.Unborn {
		return nil, newError(ErrUnbornRepo, "repository has no commits yet", "")
	}
	t := &resumeTarget{info: info, branch: strings.TrimSpace(opts.Branch)}
	if t.branch == "" {
		if info.Detached || info.Branch == "" {
			return nil, newError(ErrDetachedHead, "cannot determine branch from detached HEAD", "pass Branch explicitly")
		}
		t.branch, t.worktreePath = info.Branch, info.CheckoutRoot
	} else if t.worktreePath, err = e.findBranchWorktree(ctx, info, t.branch); err != nil {
		return nil, err
	}
	if t.worktreePath == info.MainRoot {
		return nil, newError(ErrWorktreeMismatch, fmt.Sprintf("%s is the main checkout, not a task worktree", t.worktreePath), "")
	}
	if t.ms, err = loadMergeState(info.GitCommonDir, t.branch); err != nil {
		return nil, err
	}
	rec, err := loadBranchRecord(info.GitCommonDir, t.branch)
	if err != nil {
		return nil, err
	}
	t.parentBranch, t.remote = strings.TrimSpace(opts.ParentBranch), strings.TrimSpace(opts.Remote)
	t.taskKey, t.agent = strings.TrimSpace(opts.TaskKey), strings.TrimSpace(opts.Agent)
	if ms := t.ms; ms != nil {
		t.parentBranch = cmp.Or(t.parentBranch, ms.ParentBranch)
		t.remote = cmp.Or(t.remote, ms.Remote)
		t.taskKey = cmp.Or(t.taskKey, ms.TaskKey)
		t.agent = cmp.Or(t.agent, ms.Agent)
	}
	if rec != nil {
		t.parentBranch = cmp.Or(t.parentBranch, rec.ParentBranch)
		t.remote = cmp.Or(t.remote, rec.Remote)
		t.taskKey = cmp.Or(t.taskKey, rec.TaskKey)
	}
	t.remote = cmp.Or(t.remote, "origin")
	if t.parentBranch == "" {
		if t.parentBranch, err = e.resolveExistingParentBranch(ctx, info, rec, "", t.branch, t.remote); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// abortPausedMerge aborts the paused merge, drops its state and gives the merge turn up.
func (e *Engine) abortPausedMerge(ctx context.Context, t *resumeTarget, st *TreeStatus, opts ResumeMergeOptions) (*MergeResult, error) {
	if t.ms != nil && t.ms.SyncBranch != "" {
		if err := e.abortSyncConflict(ctx, t.info, t.ms); err != nil {
			return nil, err
		}
	} else if st.MergeInProgress {
		if _, stderr, abortErr := e.run(ctx, t.worktreePath, 0, nil, "merge", "--abort"); abortErr != nil {
			return nil, &Error{
				Code:    ErrGitCommand,
				Message: "git merge --abort failed",
				Stderr:  stderr,
				Err:     abortErr,
			}
		}
	}
	_, _ = deleteMergeState(t.info.GitCommonDir, t.branch)
	if opts.TurnClient != nil && t.agent != "" {
		_ = opts.TurnClient.MergeDone(ctx, MergeDoneInfo{
			Agent:  t.agent,
			Branch: t.parentBranch,
			GaveUp: true,
		})
	}
	return t.result(MergeStatusAborted), nil
}

// conflictedMerge is a merge that stopped on conflicts: of parent into branch, in dir.
type conflictedMerge struct {
	dir, branch, parent string
	base, target        string
	conflicted          []string // the files that had conflicts when it stopped
	where               string   // for messages, when dir is not the task's worktree
}

// finishConflictedMerge commits the resolution of c. If files still hold conflict markers, also
// when the agent staged or committed them, it returns the conflict again instead.
func (e *Engine) finishConflictedMerge(ctx context.Context, c conflictedMerge, author Author, lookup TaskContextClient) (*ConflictPacket, error) {
	st, err := e.Status(ctx, c.dir)
	if err != nil {
		return nil, err
	}
	marked, err := markedFiles(c.dir, st.Conflicted, c.conflicted)
	if err != nil {
		return nil, err
	}
	if len(marked) > 0 {
		packet, err := e.buildConflictPacket(ctx, c.dir, c.branch, c.parent, c.base, c.target, lookup, marked...)
		if err != nil {
			return nil, err
		}
		packet.Summary = fmt.Sprintf("Unresolved conflict markers remain in %s%s; resolve all markers before calling resume", strings.Join(marked, ", "), c.where)
		return packet, nil
	}
	if len(st.Conflicted) > 0 {
		if err := e.stageResolved(ctx, c.dir, st.Conflicted); err != nil {
			return nil, err
		}
		if st, err = e.Status(ctx, c.dir); err != nil {
			return nil, err
		}
	}
	if st.MergeInProgress {
		return nil, e.commitResolvedMerge(ctx, c.dir, st, author)
	}
	if st.Dirty { // the agent committed the merge itself, but not all of its edits
		return nil, newError(ErrWorktreeDirty, fmt.Sprintf("worktree %s has uncommitted changes (%s)", c.dir, summarizePaths(st.ChangedPaths())),
			"commit the ones the merge needs and drop the rest, then call git_resume")
	}
	return nil, nil
}

// commitResolvedMerge commits the staged merge resolution, refusing unrelated unstaged or
// untracked changes and secrets.
func (e *Engine) commitResolvedMerge(ctx context.Context, worktreePath string, st *TreeStatus, authorOverride Author) error {
	var dirtyLeft []string
	for _, c := range st.Unstaged {
		dirtyLeft = append(dirtyLeft, c.Path)
	}
	dirtyLeft = append(dirtyLeft, st.Untracked...)
	if len(dirtyLeft) > 0 {
		return newError(
			ErrWorktreeDirty,
			fmt.Sprintf("worktree %s still has unstaged or untracked changes (%s)", worktreePath, summarizePaths(dirtyLeft)),
			"stage/commit or clean unrelated changes before resuming merge",
		)
	}
	findings, err := e.checkMergedSecrets(ctx, worktreePath, st.ChangedPaths())
	if err != nil {
		return err
	}
	if len(findings) > 0 {
		return &Error{
			Code:     ErrSecretDetected,
			Message:  formatSecretMessage(findings),
			Hint:     "remove the secret before committing merge resolution; if the line only holds a made-up test value, say so in a comment on it: " + allowSecretMarker,
			Findings: findings,
		}
	}
	author, err := e.ResolveAuthor(ctx, worktreePath, authorOverride)
	if err != nil {
		return err
	}
	if _, stderr, err := e.run(ctx, worktreePath, 0, authorEnv(author), "commit", "--no-edit"); err != nil {
		return &Error{
			Code:    ErrGitCommand,
			Message: "failed to commit resolved merge",
			Stderr:  stderr,
			Err:     err,
		}
	}
	return nil
}

// chainFrom returns the part of ancestors (nearest first) that starts at parentBranch,
// or nil when the task's parent branch is not one of them (a top-level task, or a branch
// cut before its parent task had one).
func chainFrom(ancestors []model.BranchAncestor, parentBranch string) []model.BranchAncestor {
	for i, a := range ancestors {
		if a.Branch == parentBranch {
			return ancestors[i:]
		}
	}
	return nil
}

// syncConflictResult saves the paused ancestor sync and reports its conflict packet. The
// merge turn stays held while the agent resolves it and calls ResumeMerge.
func (e *Engine) syncConflictResult(ctx context.Context, mc *mergeContext, sc *syncConflict, turnHeld bool, expiredTurn string, lookup TaskContextClient) (*MergeResult, error) {
	packet, err := e.buildConflictPacket(ctx, sc.WorktreePath, sc.Branch, sc.ParentBranch, sc.BaseCommit, sc.TargetCommit, lookup)
	if err != nil {
		return nil, err
	}
	packet.Summary = fmt.Sprintf("Bringing parent branch %s up to date with %s conflicted, before %s can land. Resolve the conflicts in %s (not in your task worktree), then call git_resume. %s",
		sc.Branch, sc.ParentBranch, mc.branch, sc.WorktreePath, packet.Summary)
	if err := saveMergeState(mc.info.GitCommonDir, MergeState{
		TaskKey:      mc.taskKey,
		Branch:       mc.branch,
		ParentBranch: mc.parentBranch,
		Remote:       mc.remote,
		BaseCommit:   sc.BaseCommit,
		TargetCommit: sc.TargetCommit,
		WorktreePath: mc.worktreePath,
		Agent:        mc.agent,
		TurnHeld:     turnHeld,
		Conflicted:   conflictPaths(packet),
		SyncBranch:   sc.Branch,
		SyncParent:   sc.ParentBranch,
		SyncWorktree: sc.WorktreePath,
		SyncTemp:     sc.Temp,
	}); err != nil {
		return nil, err
	}
	res := mc.result(MergeStatusConflict)
	res.ExpiredTurn, res.Conflict = expiredTurn, packet
	return res, nil
}

func (e *Engine) resolveMergeContext(ctx context.Context, dir, explicitBranch, explicitParent, explicitRemote, explicitTask, explicitAgent string, ancestors []model.BranchAncestor) (*mergeContext, error) {
	info, err := e.InspectRepo(ctx, dir)
	if err != nil {
		return nil, err
	}
	if info.Unborn {
		return nil, newError(ErrUnbornRepo, "repository has no commits yet", "create an initial commit before merging")
	}

	branch := strings.TrimSpace(explicitBranch)
	worktreePath := ""
	if branch == "" {
		if info.Detached || info.Branch == "" {
			return nil, newError(ErrDetachedHead, "cannot merge from detached HEAD", "pass Branch explicitly")
		}
		branch = info.Branch
		worktreePath = info.CheckoutRoot
	} else {
		worktreePath, err = e.findBranchWorktree(ctx, info, branch)
		if err != nil {
			return nil, err
		}
	}
	if worktreePath == info.MainRoot {
		return nil, newError(ErrWorktreeMismatch, fmt.Sprintf("%s is the main checkout, not a task worktree", worktreePath), "run merge from the task worktree")
	}

	rec, err := loadBranchRecord(info.GitCommonDir, branch)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		if rec, err = branchRecordForWorktree(info.GitCommonDir, worktreePath); err != nil {
			return nil, err
		}
	}

	rec = recordForTask(rec, explicitTask, "")

	remote := strings.TrimSpace(explicitRemote)
	explicitRem := remote != ""
	if remote == "" && rec != nil {
		remote = strings.TrimSpace(rec.Remote)
	}
	if remote == "" {
		remote = "origin"
	}
	if strings.HasPrefix(remote, "-") {
		return nil, newError(ErrInvalidRef, fmt.Sprintf("invalid remote name %q", remote), "")
	}

	parentBranch := ""
	if strings.TrimSpace(explicitParent) == "" && (rec == nil || rec.ParentBranch == "") && len(ancestors) > 0 {
		// Nothing recorded: the parent task's branch, as for git_branch. mergeAttempt creates it
		// if it is missing.
		parentBranch = strings.TrimSpace(ancestors[0].Branch)
	}
	if parentBranch == "" || parentBranch == branch {
		if parentBranch, err = e.resolveExistingParentBranch(ctx, info, rec, explicitParent, branch, remote); err != nil {
			return nil, err
		}
	}

	taskKey := strings.TrimSpace(explicitTask)
	if taskKey == "" && rec != nil {
		taskKey = strings.TrimSpace(rec.TaskKey)
	}

	return &mergeContext{
		info:         info,
		worktreePath: worktreePath,
		branch:       branch,
		parentBranch: parentBranch,
		remote:       remote,
		explicitRem:  explicitRem,
		taskKey:      taskKey,
		agent:        strings.TrimSpace(explicitAgent),
		rec:          rec,
	}, nil
}

func (e *Engine) findBranchWorktree(ctx context.Context, info *RepoInfo, branch string) (string, error) {
	if err := e.validateBranch(ctx, info.MainRoot, branch); err != nil {
		return "", err
	}
	for _, wt := range info.Worktrees {
		if !wt.Bare && wt.Branch == branch {
			return wt.Path, nil
		}
	}
	if rec, err := loadBranchRecord(info.GitCommonDir, branch); err == nil && rec != nil && rec.WorktreePath != "" && pathExists(rec.WorktreePath) {
		wtInfo, iErr := e.InspectRepo(ctx, rec.WorktreePath)
		if iErr == nil && wtInfo.Branch == branch {
			return wtInfo.CheckoutRoot, nil
		}
	}
	if !info.Detached && info.Branch == branch {
		return info.CheckoutRoot, nil
	}
	return "", newError(ErrWorktreeMismatch, fmt.Sprintf("branch %q is not checked out in any worktree", branch), "prepare or check out the task worktree first")
}

func (e *Engine) ensureParentCheckoutClean(ctx context.Context, mainRoot, parentBranch string) error {
	worktrees, err := e.listWorktrees(ctx, mainRoot)
	if err != nil {
		return err
	}
	for _, wt := range worktrees {
		if wt.Bare || wt.Branch != parentBranch {
			continue
		}
		if cleared, err := e.clearMissing(ctx, mainRoot, wt); err != nil {
			return err
		} else if cleared {
			continue
		}
		st, err := e.Status(ctx, wt.Path)
		if err != nil {
			return err
		}
		if st.MergeInProgress || st.RebaseInProgress || st.Dirty {
			return newError(
				ErrParentCheckoutDirty,
				fmt.Sprintf("parent checkout %s (%s) has uncommitted changes (%s)", wt.Path, parentBranch, summarizePaths(st.ChangedPaths())),
				"commit, stash, or clean the parent checkout before merging",
			)
		}
	}
	return nil
}

func (e *Engine) checkRemoteConfigured(ctx context.Context, mainRoot, remote string, explicit bool) (bool, error) {
	if _, stderr, err := e.run(ctx, mainRoot, 0, nil, "remote", "get-url", "--", remote); err != nil {
		if !explicit {
			return false, nil
		}
		return false, &Error{
			Code:    ErrRemoteFailed,
			Message: fmt.Sprintf("remote %q is not configured", remote),
			Stderr:  stderr,
			Err:     err,
		}
	}
	return true, nil
}

func (e *Engine) resolveTargetParent(ctx context.Context, mainRoot, parentBranch, remote string, hasRemote bool) (ref, sha string, err error) {
	localRef := "refs/heads/" + parentBranch
	remoteRef := "refs/remotes/" + remote + "/" + parentBranch
	hasLocal := e.refExists(ctx, mainRoot, localRef)
	hasRemoteRef := hasRemote && e.refExists(ctx, mainRoot, remoteRef)

	switch {
	case hasLocal && hasRemoteRef:
		localSHA, errL := e.revParseCommit(ctx, mainRoot, localRef)
		if errL != nil {
			return "", "", errL
		}
		remoteSHA, errR := e.revParseCommit(ctx, mainRoot, remoteRef)
		if errR != nil {
			return "", "", errR
		}
		if localSHA == remoteSHA {
			return localRef, localSHA, nil
		}
		if e.isAncestor(ctx, mainRoot, localRef, remoteRef) {
			return remoteRef, remoteSHA, nil
		}
		if e.isAncestor(ctx, mainRoot, remoteRef, localRef) {
			return localRef, localSHA, nil
		}
		return "", "", newError(
			ErrDivergedParent,
			fmt.Sprintf("local %s (%s) and %s/%s (%s) have diverged", parentBranch, shortID(localSHA), remote, parentBranch, shortID(remoteSHA)),
			"reconcile the parent branch before merging",
		)
	case hasLocal:
		sha, err := e.revParseCommit(ctx, mainRoot, localRef)
		return localRef, sha, err
	case hasRemoteRef:
		sha, err := e.revParseCommit(ctx, mainRoot, remoteRef)
		return remoteRef, sha, err
	default:
		return "", "", newError(ErrInvalidRef, fmt.Sprintf("parent branch %q not found locally or on remote %q", parentBranch, remote), "")
	}
}

func (e *Engine) fastForwardParent(ctx context.Context, mainRoot, parentBranch, targetSHA string) error {
	worktrees, err := e.listWorktrees(ctx, mainRoot)
	if err != nil {
		return err
	}
	for _, wt := range worktrees {
		if wt.Bare || wt.Branch != parentBranch {
			continue
		}
		if _, ffStderr, ffErr := e.run(ctx, wt.Path, 0, nil, "merge", "--ff-only", targetSHA); ffErr != nil {
			return &Error{
				Code:    ErrNonFastForward,
				Message: fmt.Sprintf("failed to fast-forward %s in %s", parentBranch, wt.Path),
				Stderr:  ffStderr,
				Err:     ffErr,
			}
		}
		return nil
	}

	localRef := "refs/heads/" + parentBranch
	if e.refExists(ctx, mainRoot, localRef) {
		oldSHA, err := e.revParseCommit(ctx, mainRoot, localRef)
		if err != nil {
			return err
		}
		if !e.isAncestor(ctx, mainRoot, oldSHA, targetSHA) {
			return newError(ErrNonFastForward, fmt.Sprintf("cannot fast-forward local %s (%s -> %s)", parentBranch, shortID(oldSHA), shortID(targetSHA)), "")
		}
		if _, uStderr, uErr := e.run(ctx, mainRoot, 0, nil, "update-ref", localRef, targetSHA, oldSHA); uErr != nil {
			return &Error{Code: ErrNonFastForward, Message: fmt.Sprintf("failed to fast-forward %s", parentBranch), Stderr: uStderr, Err: uErr}
		}
		return nil
	}

	if _, uStderr, uErr := e.run(ctx, mainRoot, 0, nil, "update-ref", localRef, targetSHA, ""); uErr != nil {
		return &Error{Code: ErrGitCommand, Message: fmt.Sprintf("failed to create local %s at merged commit", parentBranch), Stderr: uStderr, Err: uErr}
	}
	return nil
}

func isPushNonFastForward(stderr string) bool {
	s := strings.ToLower(stderr)
	return strings.Contains(s, "non-fast-forward") ||
		strings.Contains(s, "fetch first") ||
		strings.Contains(s, "stale info") ||
		strings.Contains(s, "cannot lock ref")
}

func summarizePaths(paths []string) string {
	if len(paths) == 0 {
		return "dirty working tree"
	}
	const limit = 5
	if len(paths) <= limit {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(paths[:limit], ", "), len(paths)-limit)
}

func shortID(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
