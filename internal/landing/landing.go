// Package landing lands a parent task's integration branch in its own parent branch once
// all its children are done, and cascades up the task tree (hierarchical task branches,
// PTM-529, PTM-533). ptm-link does the git work (git.land); this side decides what to land,
// records what happened, and turns a failed landing into a bug task for an agent.
package landing

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

// RunFunc runs one command on a ptm-link machine and waits for its result.
type RunFunc func(ctx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error)

// Lander lands done parents' integration branches.
type Lander struct {
	Store *store.Store
	Run   RunFunc
	// Timeout bounds one landing cascade (verify can take minutes); default 30 minutes.
	Timeout time.Duration
	// Sync makes Go run in the caller (tests).
	Sync bool

	mu      sync.Mutex
	running map[string]bool // project/task keys being landed, so a cascade never runs twice
}

// Request says where to land: the machine and checkout that finished the child task.
type Request struct {
	Project string
	// Task is the child task that was just completed.
	Task    string
	Machine string
	Agent   string
	RepoDir string
}

// Outcome reports what one landing did, for tests and logs.
type Outcome struct {
	Task   string `json:"task"`
	Branch string `json:"branch"`
	Status string `json:"status"`
	Bug    string `json:"bug,omitempty"`
	Note   string `json:"note,omitempty"`
}

type landResult struct {
	Status       string          `json:"status"`
	Branch       string          `json:"branch"`
	ParentBranch string          `json:"parent_branch"`
	CommitSHA    string          `json:"commit_sha"`
	ShortSHA     string          `json:"short_sha"`
	Files        []string        `json:"files"`
	FilesTotal   int             `json:"files_total"` // set when Files was shortened
	PRNumber     int             `json:"pr_number"`
	PRURL        string          `json:"pr_url"`
	PRRepo       string          `json:"pr_repo"`
	Verify       *verifyOutcome  `json:"verify"`
	Conflict     *conflictPacket `json:"conflict"`
	// CleanupWarning says what ptm-link could not undo, such as a failed land's merge
	// commit it could not drop without discarding someone's uncommitted changes.
	CleanupWarning string `json:"cleanup_warning"`
}

type verifyOutcome struct {
	Summary   string `json:"summary"`
	FailedCmd string `json:"failed_cmd"`
	Excerpt   string `json:"excerpt"`
}

type conflictPacket struct {
	Summary string `json:"summary"`
	Files   []struct {
		Path string `json:"path"`
	} `json:"files"`
}

// Go runs AfterDone in the background: ptm_done answers at once, and verify may take minutes.
func (l *Lander) Go(req Request) {
	if l == nil || l.Run == nil || req.Machine == "" {
		return
	}
	run := func() {
		timeout := l.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Minute
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_, _ = l.AfterDone(ctx, req)
	}
	if l.Sync {
		run()
		return
	}
	go run()
}

// AfterDone lands each done ancestor of req.Task, nearest first, and stops at the first
// one that is still open, has nothing to land, or fails to land. A parent whose children
// were all done was completed with them, so a done ancestor here is one this completion
// closed (adding a child reopens a done parent).
func (l *Lander) AfterDone(ctx context.Context, req Request) ([]Outcome, error) {
	if l == nil || l.Run == nil || req.Machine == "" {
		return nil, nil
	}
	ts, err := l.Store.TeamStatus(ctx, req.Project)
	if err != nil || !ts.GitFlow {
		return nil, err
	}
	ancestors, err := l.Store.TaskAncestors(ctx, req.Project, req.Task)
	if err != nil || len(ancestors) == 0 {
		return nil, err
	}
	key := req.Project + "/" + ancestors[0].Key
	l.mu.Lock()
	if l.running == nil {
		l.running = map[string]bool{}
	}
	if l.running[key] {
		l.mu.Unlock()
		return nil, nil
	}
	l.running[key] = true
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.running, key)
		l.mu.Unlock()
	}()

	strategy, _ := l.Store.MergeStrategy(ctx, req.Project)
	var out []Outcome
	for i, anc := range ancestors {
		if anc.Status != model.StatusDone {
			break
		}
		var keys []string
		for _, a := range ancestors[i+1:] {
			keys = append(keys, a.Key)
		}
		chain := model.ResolveBranchChain(keys, "")
		o := l.landOne(ctx, req, anc, chain.Ancestors, strategy)
		out = append(out, o)
		if o.Status != model.LandMerged && o.Status != model.LandNoBranch && o.Status != model.LandNothing {
			break
		}
	}
	return out, nil
}

func (l *Lander) landOne(ctx context.Context, req Request, anc model.Task, chain []model.BranchAncestor, strategy string) Outcome {
	branch := model.TaskBranchName(anc.Key)
	payload := model.GitLandPayload{Agent: req.Agent, RepoDir: req.RepoDir, TaskKey: anc.Key, Branch: branch, Ancestors: chain}
	if strategy == model.MergePR {
		payload.Strategy = model.MergePR
		payload.PRTitle, payload.PRBody = model.PullRequestText(anc.Key, anc.Title, anc.Description)
	}
	raw, _ := json.Marshal(payload)
	res, err := l.Run(ctx, req.Machine, model.LinkCommand{Kind: model.LinkCmdGitLand, ProjectKey: req.Project, TaskKey: anc.Key, Payload: raw})
	o := Outcome{Task: anc.Key, Branch: branch}
	if err == nil && !res.OK && res.ErrorCode == "UNSUPPORTED_COMMAND" {
		o.Status, o.Note = "unsupported", "ptm-link on "+req.Machine+" is too old to land branches"
		_, _ = l.Store.AddComment(ctx, req.Project, anc.Key, "ptm did not land "+branch+": "+o.Note+
			". Update ptm-link there, then land it with git_merge from a worktree on "+branch+".", model.OwnerAgent, "ptm")
		return o
	}
	if err == nil && !res.OK {
		err = fmt.Errorf("%s", strings.TrimSpace(strings.TrimSpace(res.ErrorCode+": ")+res.Error))
	}
	if err != nil {
		o.Status = "error"
		o.Bug = l.fileBug(ctx, req.Project, anc, branch, "",
			"Landing "+branch+" failed",
			"ptm could not land the integration branch `"+branch+"` of "+anc.Key+":\n\n```\n"+clip(err.Error(), 2000)+"\n```\n\n"+
				"Find out why (`git status`, `git log`, the error above), fix what blocks it, and finish this task. ptm tries again when it is done.")
		return o
	}
	var lr landResult
	_ = json.Unmarshal(res.Result, &lr)
	o.Status = lr.Status
	into := orDefault(lr.ParentBranch, "its parent branch")
	switch lr.Status {
	case model.LandMerged:
		o.Note = fmt.Sprintf("landed %s in %s at %s", branch, into, orDefault(lr.ShortSHA, lr.CommitSHA))
		_, _ = l.Store.AddComment(ctx, req.Project, anc.Key, "ptm "+o.Note+" (all of its children are done).", model.OwnerAgent, "ptm")
		body := fmt.Sprintf("ptm landed %s (%s) in %s (%s). If you work from %s, merge it into your branch before your own merge.",
			branch, anc.Key, into, orDefault(lr.ShortSHA, lr.CommitSHA), into)
		if n := max(len(lr.Files), lr.FilesTotal); n > 0 {
			body += " Files: " + strings.Join(lr.Files[:min(len(lr.Files), 20)], ", ")
			if n > 20 {
				body += fmt.Sprintf(" and %d more", n-20)
			}
			body += "."
		}
		_ = l.Store.PostEvent(ctx, req.Project, anc.Key, body)
	case model.LandPROpened:
		o.Note = "opened pull request " + orDefault(lr.PRURL, fmt.Sprintf("%s#%d", lr.PRRepo, lr.PRNumber)) + " for " + branch + " into " + into
		if lr.PRRepo != "" && lr.PRNumber > 0 {
			if err := l.awaitPR(ctx, req.Project, anc, lr); err != nil {
				o.Note += " (could not wait on it: " + err.Error() + ")"
			}
		}
		_, _ = l.Store.AddComment(ctx, req.Project, anc.Key, "ptm "+o.Note+". It completes when the pull request merges.", model.OwnerAgent, "ptm")
	case model.LandNoBranch, model.LandNothing:
	case model.LandConflict:
		var files []string
		if lr.Conflict != nil {
			for _, f := range lr.Conflict.Files {
				files = append(files, f.Path)
			}
		}
		o.Bug = l.fileBug(ctx, req.Project, anc, branch, into,
			"Resolve the conflicts between "+branch+" and "+into,
			"All of "+anc.Key+"'s children are done, but its integration branch `"+branch+"` conflicts with `"+into+"`, so ptm could not land it"+
				filesLine(files)+".\n\n"+
				"Start this task and call `git_branch`: your branch is cut from `"+branch+"`. Merge `"+into+"` into it (`git merge "+into+"`, "+
				"or `origin/"+into+"`), resolve the conflicts keeping both sides' intent, run the checks, commit and call `git_merge`. "+
				"When this task is done ptm lands `"+branch+"` again.")
	case model.LandVerifyFailed:
		detail := ""
		if lr.Verify != nil {
			detail = "\n\n" + orDefault(lr.Verify.FailedCmd, "verify") + ":\n```\n" + clip(orDefault(lr.Verify.Excerpt, lr.Verify.Summary), 2000) + "\n```"
		}
		if lr.CleanupWarning != "" {
			detail += "\n\n**Note:** ptm " + lr.CleanupWarning + ". Drop that merge commit by hand (`git reset --keep` to the first SHA once the changes are committed or stashed) before you start."
		}
		o.Bug = l.fileBug(ctx, req.Project, anc, branch, into,
			"Fix the checks that fail when "+branch+" lands in "+into,
			"All of "+anc.Key+"'s children are done, but with `"+into+"` merged in, `"+branch+"` fails its checks, so ptm did not land it."+detail+"\n\n"+
				"Start this task and call `git_branch`: your branch is cut from `"+branch+"`. Merge `"+into+"` into it, fix what fails, commit and call `git_merge`. "+
				"When this task is done ptm lands `"+branch+"` again.")
	default:
		o.Note = "unexpected git.land status " + lr.Status
	}
	return o
}

// fileBug adds an agent bug under the parent (which reopens it) and tells the team.
func (l *Lander) fileBug(ctx context.Context, project string, parent model.Task, branch, into, title, desc string) string {
	prio := parent.Priority
	t, err := l.Store.CreateTask(ctx, store.CreateTaskInput{ProjectKey: project, ParentRef: parent.Key, Kind: model.KindBug, Title: title,
		Description: desc, Priority: &prio, Difficulty: model.DifficultyMedium, Tags: []string{"landing"},
		AcceptanceCriteria: "ptm lands " + branch + orDefault(prefix(" in ", into), "") + " after this task is done (a \"landed\" comment on " + parent.Key + ").",
		ActorRole:          model.OwnerAgent, ActorName: "ptm"})
	if err != nil {
		_, _ = l.Store.AddComment(ctx, project, parent.Key, "ptm could not land "+branch+" and could not file a task for it: "+err.Error()+"\n\n"+desc, model.OwnerAgent, "ptm")
		return ""
	}
	_ = l.Store.PostEvent(ctx, project, t.Key, fmt.Sprintf("ptm could not land %s (%s); %s is open for it: %s", branch, parent.Key, t.Key, title))
	return t.Key
}

// awaitPR blocks the parent on its landing pull request; ptm completes it when it merges.
func (l *Lander) awaitPR(ctx context.Context, project string, parent model.Task, lr landResult) error {
	if _, err := l.Store.ReopenTask(ctx, project, parent.Key, model.OwnerAgent, "ptm"); err != nil {
		return err
	}
	_, err := l.Store.AwaitPullRequest(ctx, project, parent.Key, lr.PRRepo, lr.PRNumber, lr.PRURL, parent.Resolution, model.OwnerAgent, "ptm")
	return err
}

func filesLine(files []string) string {
	if len(files) == 0 {
		return ""
	}
	if len(files) > 10 {
		return fmt.Sprintf(" (in %s and %d more)", strings.Join(files[:10], ", "), len(files)-10)
	}
	return " (in " + strings.Join(files, ", ") + ")"
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func prefix(p, s string) string {
	if s == "" {
		return ""
	}
	return p + s
}
