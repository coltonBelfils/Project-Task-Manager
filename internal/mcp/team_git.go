package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// The git side of ptm_team: programmatic git through ptm-link, and the manual merge turn.

const gitFlowAdvice = `On: work in your own git worktree and branch, and merge it yourself with ptm_team merge_start. If this project is not a git repository yet, recommend initializing git to the user rather than disabling git_flow; turn it off (ptm_team {action: "settings", git_flow: false}) only if the user explicitly opts out. See ptm_guide {topic: "git"}.`

const gitFlowAdviceLinked = `On (ptm-link): use ptm_team git_branch, git_commit, and git_merge (git_resume on conflicts).`

func (s *Server) hasProgrammaticGit(ctx context.Context) bool {
	if s.opts.RunLinkCommand == nil {
		return false
	}
	if connected, _ := s.linkState(); connected {
		return true
	}
	if me := store.AgentFrom(ctx); me != "" {
		if ag, err := s.store.GetAgent(ctx, me); err == nil && ag.Machine != "" && (s.opts.MachineLinked == nil || s.opts.MachineLinked(ag.Machine)) {
			return true
		}
	}
	return false
}

func (s *Server) gitFlowAdvice(ctx context.Context) string {
	if s.hasProgrammaticGit(ctx) {
		return gitFlowAdviceLinked
	}
	return gitFlowAdvice
}

func mergeSteps(agent, branch string) []string {
	return []string{
		fmt.Sprintf("Fetch, then read what landed on %s since your branch started: the commits, and the resolutions of their tasks in ptm.", branch),
		fmt.Sprintf("Merge %s into your branch. In a conflict keep what both sides were trying to do. If that is unclear, message the agent that wrote the other side. Never settle it by dropping their change.", branch),
		"Run the project's full tests on the merged result.",
		fmt.Sprintf("Read the diff of your branch against %s. It must hold only your task's changes: an unexpected deletion means someone's work was lost.", branch),
		fmt.Sprintf("Fast-forward %s to your branch and push. Never force-push or reset a shared branch. If the push is refused because %s moved, start again from the first step. If uncommitted changes in the main checkout are in the way, stop and ask the user.", branch, branch),
		fmt.Sprintf("ptm_team {action: \"merge_done\", agent: %q, branch: %q, task, commit, files}. Then ptm_done, and remove your worktree.", agent, branch),
		"If tests fail and the fix will take a while, give the turn up with merge_done {gave_up: true} and come back. If your merge turns out to break something, fix it or revert your own merge.",
	}
}

// teamMergeStart takes a merge turn, or says who is ahead.
func (s *Server) teamMergeStart(ctx context.Context, in teamActionInput, me string) (any, error) {
	ahead, expired, err := s.store.MergeStart(ctx, me, in.Branch)
	if err != nil {
		return nil, err
	}
	branch := strings.TrimSpace(in.Branch)
	if branch == "" {
		branch = "main"
	}
	if len(ahead) > 0 {
		_, canWake := s.callerDelivery(ctx, me)
		note := "Do not merge yet. This session cannot be woken after ending its turn; do other work and check ptm_team {action: \"read\"} or merge_start again later."
		if canWake {
			note = "Do not merge yet. You will get a message when it is your turn; end your turn or do other work meanwhile."
		}
		return map[string]any{"your_turn": false, "ahead_of_you": ahead, "note": note}, nil
	}
	out := map[string]any{"your_turn": true, "branch": branch, "steps": mergeSteps(me, branch)}
	if expired != "" {
		out["warning"] = fmt.Sprintf("%s's turn expired part-way. Check the state of %s before you start.", expired, branch)
	}
	return out, nil
}

// taskBranchChain resolves where taskKey's branch forks from and merges into: the
// nearest parent task's branch, or the explicit parent branch (model.ResolveBranchChain).
func (s *Server) taskBranchChain(ctx context.Context, projectKey, taskKey, explicitParent string) (model.BranchChain, error) {
	if taskKey == "" {
		return model.BranchChain{ParentBranch: strings.TrimSpace(explicitParent)}, nil
	}
	ancestors, err := s.store.TaskAncestors(ctx, projectKey, taskKey)
	if err != nil {
		return model.BranchChain{}, err
	}
	return model.ResolveBranchChain(model.BranchAncestors(ancestors), explicitParent), nil
}

func (s *Server) runGitAction(ctx context.Context, me string, in teamActionInput) (any, error) {
	ag, err := s.store.GetAgent(ctx, me)
	if err != nil {
		return nil, err
	}
	if s.opts.RunLinkCommand == nil {
		return nil, model.NewAppError(
			model.ErrCodeConflict,
			"programmatic git actions require an active ptm-link connection",
			`Use manual git steps with ptm_team {action: "merge_start"}, or connect over a server with ptm-link enabled.`,
		)
	}
	if ag.Machine == "" {
		return nil, model.NewAppError(
			model.ErrCodeConflict,
			fmt.Sprintf("agent %q has no ptm-link machine registered", ag.Name),
			`Restart this session after installing ptm-link, or use manual git steps with ptm_team {action: "merge_start"}.`,
		)
	}
	if s.opts.MachineLinked != nil && !s.opts.MachineLinked(ag.Machine) {
		return nil, model.NewAppError(
			model.ErrCodeConflict,
			fmt.Sprintf("ptm-link is not connected on %s", ag.Machine),
			`Check "ptm-link status" on that machine, or fall back to manual git steps with ptm_team {action: "merge_start"}.`,
		)
	}

	taskKey, taskTitle, taskDesc, taskCreated := "", "", "", ""
	guessed := false // no task was named: taskKey is the one the agent holds, which need not be the branch's
	if ref := strings.TrimSpace(in.Task); ref != "" {
		d, err := s.store.GetTask(ctx, ag.ProjectKey, ref)
		if err != nil {
			return nil, err
		}
		taskKey, taskTitle, taskDesc, taskCreated = d.Task.Key, d.Task.Title, d.Task.Description, d.Task.CreatedAt
	} else if agents, err := s.store.ListAgents(ctx, ag.ProjectKey); err == nil {
		for _, a := range agents {
			if a.Name == ag.Name && len(a.Tasks) == 1 {
				taskKey, taskTitle, guessed = a.Tasks[0].Key, a.Tasks[0].Title, true
				if d, err := s.store.GetTask(ctx, ag.ProjectKey, taskKey); err == nil {
					taskDesc, taskCreated = d.Task.Description, d.Task.CreatedAt
				}
				break
			}
		}
	}

	// Hierarchical task branches (PTM-529): a child task branches from and merges into
	// its parent task's integration branch, which ptm-link creates from its own parent.
	// git_branch defaults its parent branch to the chain's; a merge keeps the branch's
	// recorded parent (so branches cut before this keep their target) and uses the chain
	// to sync ancestor branches.
	var chain model.BranchChain
	if in.Action == "git_branch" || in.Action == "git_merge" || in.Action == "git_resume" {
		chain, err = s.taskBranchChain(ctx, ag.ProjectKey, taskKey, in.ParentBranch)
		if err != nil {
			return nil, err
		}
	}

	// The project's merge strategy (PTM-472): pr pushes the task branch and opens a pull
	// request, and the task then waits on it, so it needs to know the task.
	strategy, prTitle, prBody := model.MergeDirect, "", ""
	if in.Action == "git_merge" || in.Action == "git_resume" {
		if strategy, err = s.store.MergeStrategy(ctx, ag.ProjectKey); err != nil {
			return nil, err
		}
		if strategy == model.MergePR {
			if taskKey == "" && !(in.Action == "git_resume" && in.GaveUp) {
				return nil, model.NewAppError(model.ErrCodeValidation, "this project merges through pull requests, so "+in.Action+" needs the task",
					`Pass task: ptm_team {action: "`+in.Action+`", agent, task}.`)
			}
			if taskKey != "" {
				// The pull request would block the task under its run, so refuse before opening it.
				if err := s.store.RefuseActiveDispatch(ctx, ag.ProjectKey, taskKey); err != nil {
					return nil, err
				}
			}
			prTitle, prBody = model.PullRequestText(taskKey, taskTitle, taskDesc)
		}
	}

	dir := strings.TrimSpace(in.Worktree)
	if dir == "" {
		dir = strings.TrimSpace(ag.Worktree)
	}
	if dir == "" {
		if proj, err := s.store.GetProject(ctx, ag.ProjectKey); err == nil {
			dir = strings.TrimSpace(proj.RootPath)
		}
	}

	var kind string
	var payload any
	switch in.Action {
	case "git_branch":
		kind = model.LinkCmdGitBranch
		payload = model.GitBranchPayload{
			Agent:         ag.Name,
			RepoDir:       dir,
			TaskKey:       taskKey,
			TaskCreatedAt: taskCreated,
			Branch:        strings.TrimSpace(in.Branch),
			ParentBranch:  chain.ParentBranch,
			Ancestors:     chain.Ancestors,
			BaseBranch:    chain.BaseBranch,
			Fetch:         true,
		}
	case "git_commit":
		kind = model.LinkCmdGitCommit
		payload = model.GitCommitPayload{
			Agent:       ag.Name,
			WorktreeDir: dir,
			Message:     strings.TrimSpace(in.Message),
			TaskKey:     taskKey,
			TaskTitle:   taskTitle,
			Files:       in.Files,
		}
	case "git_merge", "git_resume":
		merge := model.GitMergePayload{
			Agent:        ag.Name,
			WorktreeDir:  dir,
			Branch:       strings.TrimSpace(in.Branch),
			ParentBranch: strings.TrimSpace(in.ParentBranch),
			Ancestors:    chain.Ancestors,
			BaseBranch:   chain.BaseBranch,
			TaskKey:      taskKey,
			TaskGuessed:  guessed,
			Strategy:     strategy,
			PRTitle:      prTitle,
			PRBody:       prBody,
		}
		kind, payload = model.LinkCmdGitMerge, merge
		if in.Action == "git_resume" {
			kind, payload = model.LinkCmdGitResume, model.GitResumePayload{GitMergePayload: merge, Abort: in.GaveUp}
		}
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	res, err := s.opts.RunLinkCommand(ctx, ag.Machine, model.LinkCommand{
		Kind:       kind,
		ProjectKey: ag.ProjectKey,
		TaskKey:    taskKey,
		Payload:    rawPayload,
	})
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, linkCommandAppError(res)
	}
	out, err := s.formatGitActionResult(ctx, ag.Name, in.Action, res.Result)
	if err != nil {
		return nil, err
	}
	if reply, ok := out.(map[string]any); ok && reply["status"] == "pr_opened" {
		return s.awaitPullRequest(ctx, ag, taskKey, reply)
	}
	return out, nil
}

// awaitPullRequest blocks the task on the pull request git_merge opened (merge strategy pr,
// PTM-472) and tells the agent what happens next.
func (s *Server) awaitPullRequest(ctx context.Context, ag model.Agent, taskKey string, reply map[string]any) (any, error) {
	repo, _ := reply["pr_repo"].(string)
	number, _ := reply["pr_number"].(int)
	url, _ := reply["pr_url"].(string)
	if taskKey == "" {
		reply["note"] = "Pull request opened. No task was named, so nothing waits on it: block your task on it with ptm_update {task, action: \"block\", wait_kind: \"gh_pr\", wait_target: \"" + fmt.Sprintf("%s#%d", repo, number) + "\"}."
		return reply, nil
	}
	if _, err := s.store.AwaitPullRequest(store.WithAgent(ctx, ag.Name), ag.ProjectKey, taskKey, repo, number, url, "", s.opts.ActorRole, ag.Name); err != nil {
		return nil, err
	}
	reply["task"] = taskKey
	reply["task_status"] = "blocked"
	reply["note"] = "Do not call ptm_done. " + taskKey + " now waits on this pull request and ptm marks it done when it merges. " +
		"Record what you did now with ptm_update {task: \"" + taskKey + "\", resolution}. For review changes, commit in the same worktree and call git_merge again; it pushes to the same pull request. " +
		"If the pull request is closed without merging, the task shows up in due_for_review."
	if w := s.ghWaitWarning(taskKey, model.WaitGHPR); w != "" {
		reply["warning"] = w
	}
	return reply, nil
}

func linkCommandAppError(res model.LinkCommandResult) *model.AppError {
	code := model.ErrCodeGeneral
	switch res.ErrorCode {
	case model.ErrCodeValidation, "INVALID_PATH", "INVALID_REF", "MISSING_AUTHOR", "NOTHING_TO_COMMIT":
		code = model.ErrCodeValidation
	case model.ErrCodeConflict, "DIRTY_TREE", "WORKTREE_DIRTY", "PARENT_CHECKOUT_DIRTY",
		"BRANCH_IN_USE", "WORKTREE_MISMATCH", "MERGE_IN_PROGRESS", "MERGE_CONFLICT",
		"DIVERGED_PARENT", "NON_FAST_FORWARD", "PUSH_REJECTED", "UNMERGED_BRANCH", "SECRET_DETECTED", "REPO_BUSY":
		code = model.ErrCodeConflict
	}
	// ptm-link's error text ends with the hint, which the reply gives on its own.
	msg := strings.TrimSpace(strings.TrimSuffix(res.Error, " (hint: "+res.Hint+")"))
	if msg == "" {
		msg = "git command failed"
	}
	if res.ErrorCode != "" && !strings.Contains(msg, res.ErrorCode) {
		msg = res.ErrorCode + ": " + msg
	}
	return model.NewAppError(code, msg, res.Hint)
}

func (s *Server) formatGitActionResult(ctx context.Context, agent, action string, raw json.RawMessage) (any, error) {
	switch action {
	case "git_branch":
		var wt model.WorktreeResult
		if err := json.Unmarshal(raw, &wt); err != nil {
			return nil, err
		}
		out := map[string]any{
			"ok":            true,
			"worktree_path": wt.WorktreePath,
			"branch":        wt.Branch,
			"parent_branch": wt.ParentBranch,
			"base_commit":   wt.BaseCommit,
		}
		if wt.ReusedWorktree {
			out["reused_worktree"] = true
		}
		if wt.ReusedBranch && !wt.ReusedWorktree {
			out["reused_branch"] = true
		}
		if wt.ReusedRemote != "" {
			out["reused_remote"] = wt.ReusedRemote
		}
		if wt.Warning != "" {
			out["warning"] = wt.Warning
		}
		if wt.MainDirty {
			out["main_dirty"] = true
		}
		var created []string
		for _, a := range wt.Ancestors {
			if a.Created {
				created = append(created, a.Branch)
			}
		}
		if len(created) > 0 {
			out["created_parent_branches"] = created
		}
		return out, nil

	case "git_commit":
		var cr model.CommitResult
		if err := json.Unmarshal(raw, &cr); err != nil {
			return nil, err
		}
		out := map[string]any{
			"ok":         true,
			"branch":     cr.Branch,
			"commit":     cr.ShortSHA,
			"commit_sha": cr.CommitSHA,
			"message":    cr.Message,
			"files":      cr.Files,
		}
		if len(cr.Remaining) > 0 {
			out["remaining"] = cr.Remaining
		}
		if cr.FilesTotal > 0 {
			out["files_total"] = cr.FilesTotal
		}
		if cr.RemainingTotal > 0 {
			out["remaining_total"] = cr.RemainingTotal
		}
		if len(cr.Unscanned) > 0 {
			out["not_scanned_for_secrets"] = cr.Unscanned
		}
		if cr.UnscannedTotal > 0 {
			out["not_scanned_total"] = cr.UnscannedTotal
		}
		return out, nil

	default: // git_merge, git_resume
		var mr model.MergeResult
		if err := json.Unmarshal(raw, &mr); err != nil {
			return nil, err
		}
		switch mr.Status {
		case model.MergeStatusMerged:
			out := map[string]any{
				"ok":               true,
				"status":           "merged",
				"branch":           mr.Branch,
				"parent_branch":    mr.ParentBranch,
				"commit":           mr.ShortSHA,
				"commit_sha":       mr.CommitSHA,
				"pushed":           mr.Pushed,
				"files":            mr.Files,
				"worktree_removed": mr.Teardown != nil && mr.Teardown.WorktreeRemoved,
				"branch_deleted":   mr.Teardown != nil && mr.Teardown.BranchDeleted,
			}
			if mr.FilesTotal > 0 {
				out["files_total"] = mr.FilesTotal
			}
			if mr.Verify != nil && mr.Verify.Summary != "" {
				out["verify_summary"] = mr.Verify.Summary
			}
			if mr.CleanupWarning != "" {
				out["cleanup_warning"] = mr.CleanupWarning
			}
			return out, nil
		case model.MergeStatusQueued:
			_, canWake := s.callerDelivery(ctx, agent)
			note := `Do not merge yet. This session cannot be woken after ending its turn; do other work and check ptm_team {action: "read"} or call git_merge again later.`
			if canWake {
				note = "Do not merge yet. You will get a message when it is your turn; end your turn or do other work meanwhile."
			}
			return map[string]any{
				"ok":            true,
				"status":        "queued",
				"parent_branch": mr.ParentBranch,
				"ahead_of_you":  mr.AheadOfYou,
				"note":          note,
			}, nil
		case model.MergeStatusConflict:
			return map[string]any{
				"ok":            false,
				"status":        "conflict",
				"branch":        mr.Branch,
				"parent_branch": mr.ParentBranch,
				"worktree_path": mr.WorktreePath,
				"conflict":      mr.Conflict,
				"note":          `Resolve the conflicts in the worktree, then call ptm_team {action: "git_resume", agent, task} (or gave_up: true to abort).`,
			}, nil
		case model.MergeStatusVerifyFailed:
			return map[string]any{
				"ok":            false,
				"status":        "verify_failed",
				"branch":        mr.Branch,
				"parent_branch": mr.ParentBranch,
				"commit":        mr.ShortSHA,
				"verify":        mr.Verify,
				"note":          `Fix the failing checks, commit with ptm_team {action: "git_commit"}, and call git_merge again.`,
			}, nil
		case model.MergeStatusPROpened:
			out := map[string]any{
				"ok":            true,
				"status":        "pr_opened",
				"branch":        mr.Branch,
				"parent_branch": mr.ParentBranch,
				"commit":        mr.ShortSHA,
				"commit_sha":    mr.CommitSHA,
				"pushed":        mr.Pushed,
				"files":         mr.Files,
				"worktree_path": mr.WorktreePath,
				"pr_number":     mr.PRNumber,
				"pr_url":        mr.PRURL,
				"pr_repo":       mr.PRRepo,
			}
			if mr.PRExisting {
				out["pr_existing"] = true
			}
			if mr.FilesTotal > 0 {
				out["files_total"] = mr.FilesTotal
			}
			if mr.Verify != nil && mr.Verify.Summary != "" {
				out["verify_summary"] = mr.Verify.Summary
			}
			return out, nil
		case model.MergeStatusAborted:
			return map[string]any{
				"ok":            true,
				"status":        "aborted",
				"branch":        mr.Branch,
				"parent_branch": mr.ParentBranch,
			}, nil
		default:
			var fallback map[string]any
			if err := json.Unmarshal(raw, &fallback); err == nil {
				return fallback, nil
			}
			return map[string]any{"ok": true, "status": mr.Status}, nil
		}
	}
}
