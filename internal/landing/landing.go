// Package landing lands a parent task's integration branch in its own parent branch once
// all its children are done, and cascades up the task tree (hierarchical task branches,
// PTM-529, PTM-533). ptm-link does the git work (git.land); this side decides what to land,
// records what happened, and turns a failed landing into a bug task for an agent.
package landing

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

// RunFunc runs one command on a ptm-link machine and waits for its result.
type RunFunc func(ctx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error)

// Lander lands done parents' integration branches. Every completion of one user must use the
// same Lander: it orders landings that touch the same branches (queue.go).
type Lander struct {
	Store *store.Store
	Run   RunFunc
	// Linked reports whether a machine's ptm-link is connected; nil takes every one to be.
	Linked func(machine string) bool
	// Timeout bounds one landing cascade (verify can take minutes), not counting the wait for
	// earlier ones; default 30 minutes.
	Timeout time.Duration
	// Sync makes Go run in the caller (tests).
	Sync bool
	// Spawn runs f in the background, with a context that ends when the server stops; default
	// a plain goroutine.
	Spawn func(f func(context.Context))
	// Logf, if set, is told about landings that could not be worked on at all.
	Logf func(format string, args ...any)

	mu     sync.Mutex
	queues map[string]*projectQueue // by project key
}

// Request says where to land: the machine and checkout that finished the child task.
type Request struct {
	Project string
	// Task is the child task that was just completed or, with Pending, the parent task itself,
	// which the database has as waiting to land.
	Task    string
	Pending bool
	// TriedAt is when the Pending task's landing last failed, for the caller. If another try has
	// ended since, this request is out of date.
	TriedAt string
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

// landStatuses are the results of git.land this package handles.
var landStatuses = []string{model.LandMerged, model.LandPROpened, model.LandConflict, model.LandVerifyFailed, model.LandNoBranch, model.LandNothing}

// Go is AfterDone in the background: ptm_done answers at once, and verify may take minutes.
func (l *Lander) Go(req Request) {
	c, err := l.enqueue(context.Background(), req)
	if err != nil {
		l.logf("landing the parents of %s: %v", req.Task, err)
	}
	if c == nil {
		return
	}
	run := func(ctx context.Context) {
		if _, err := l.cascade(ctx, c); err != nil && ctx.Err() == nil {
			l.logf("landing the parents of %s: %v", req.Task, err)
		}
	}
	switch {
	case l.Sync:
		run(context.Background())
	case l.Spawn != nil:
		l.Spawn(run)
	default:
		go run(context.Background())
	}
}

func (l *Lander) logf(format string, args ...any) {
	if l.Logf != nil {
		l.Logf(format, args...)
	}
}

// AfterDone lands each done ancestor of req.Task, nearest first, and stops at the first
// one that is still open, has nothing to land, or fails to land. A parent whose children
// were all done was completed with them, so a done ancestor here is one this completion
// closed (adding a child reopens a done parent). An ancestor that another cascade in line
// also comes to is left to that one.
func (l *Lander) AfterDone(ctx context.Context, req Request) ([]Outcome, error) {
	c, err := l.enqueue(ctx, req)
	if err != nil || c == nil {
		return nil, err
	}
	return l.cascade(ctx, c)
}

func (l *Lander) cascade(ctx context.Context, c *cascade) ([]Outcome, error) {
	end, err := l.begin(ctx, c)
	if err != nil {
		return nil, err
	}
	defer end()
	timeout := l.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	// Only the landings are timed: one that no longer has time fails, and is reported, rather
	// than being dropped by a database read that ran out of it.
	landCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req := c.req
	strategy, err := l.Store.MergeStrategy(ctx, req.Project)
	if err != nil {
		return nil, err
	}
	var out []Outcome
	for i := 0; ; i++ {
		// Read again each time: a landing takes minutes, and the tree may have changed.
		ancestors, err := l.chain(ctx, req)
		if err != nil {
			return out, err
		}
		if i >= len(ancestors) {
			return out, nil
		}
		anc := ancestors[i]
		if anc.Status == model.StatusDone && req.Pending && !c.closed[anc.Key] {
			continue // it has no branch that waits
		}
		if anc.Status != model.StatusDone || !c.closed[anc.Key] || l.handOver(c, anc.Key) {
			return out, nil
		}
		branch, err := l.Store.IntegrationBranch(ctx, anc.ID)
		if err != nil {
			return out, err
		}
		if c.marked[anc.Key] && (branch == nil || branch.Since == "") {
			continue // landed by another cascade meanwhile
		}
		if req.Pending && anc.Key == req.Task && branch.TriedAt != req.TriedAt {
			return out, nil
		}
		at := req
		if branch != nil { // where the branch is, which need not be where the task was completed
			at.Machine, at.RepoDir = branch.Machine, orDefault(branch.RepoDir, req.RepoDir)
			if at.Machine != req.Machine {
				at.Agent = ""
			}
			if l.Linked != nil && !l.Linked(at.Machine) {
				return out, l.Store.NoteLanding(ctx, anc.ID, "ptm-link on "+at.Machine+" is not connected", false)
			}
		}
		o := l.landOne(landCtx, at, anc, model.BranchAncestors(ancestors[i+1:]), strategy)
		if err := l.settle(ctx, anc, o); err != nil {
			return append(out, o), err
		}
		out = append(out, o)
		if o.Status != model.LandMerged && o.Status != model.LandNoBranch && o.Status != model.LandNothing {
			return out, nil
		}
	}
}

// settle updates the mark of a parent whose landing ended with o. A bug filed for it has reopened
// the parent, which clears the mark until the parent closes again.
func (l *Lander) settle(ctx context.Context, anc model.Task, o Outcome) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	switch o.Status {
	case model.LandMerged, model.LandNoBranch, model.LandNothing, model.LandPROpened:
		return l.Store.ForgetIntegrationBranch(ctx, anc.ID)
	case "interrupted":
		return nil
	}
	if o.Bug != "" {
		return nil
	}
	return l.Store.NoteLanding(ctx, anc.ID, orDefault(o.Note, "landing failed: see the comments on "+anc.Key), true)
}

func (l *Lander) landOne(ctx context.Context, req Request, anc model.Task, chain []model.BranchAncestor, strategy string) Outcome {
	branch := model.TaskBranchName(anc.Key)
	payload := model.GitLandPayload{Agent: req.Agent, RepoDir: req.RepoDir, TaskKey: anc.Key, TaskCreatedAt: anc.CreatedAt, Branch: branch, Ancestors: chain}
	if strategy == model.MergePR {
		payload.Strategy = model.MergePR
		payload.PRTitle, payload.PRBody = model.PullRequestText(anc.Key, anc.Title, anc.Description)
	}
	raw, _ := json.Marshal(payload)
	res, err := l.Run(ctx, req.Machine, model.LinkCommand{Kind: model.LinkCmdGitLand, ProjectKey: req.Project, TaskKey: anc.Key, Payload: raw})
	o := Outcome{Task: anc.Key, Branch: branch}
	if err != nil && ctx.Err() == context.Canceled { // the server is stopping: that says nothing about the branch
		o.Status = "interrupted"
		l.logf("stopped while landing %s", branch)
		return o
	}
	// What happened is recorded even if the landing used up its time.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err == nil && !res.OK && res.ErrorCode == "UNSUPPORTED_COMMAND" {
		o.Status, o.Note = "unsupported", "ptm-link on "+req.Machine+" is too old to land branches"
		if b, err := l.Store.IntegrationBranch(ctx, anc.ID); err == nil && b != nil && b.Note == o.Note {
			return o // said before
		}
		_, _ = l.Store.AddComment(ctx, req.Project, anc.Key, "ptm did not land "+branch+": "+o.Note+
			". Update ptm-link there, then land it with git_merge from a worktree on "+branch+".", model.OwnerAgent, "ptm")
		return o
	}
	if err == nil && !res.OK {
		err = fmt.Errorf("%s", strings.TrimSpace(strings.TrimSpace(res.ErrorCode+": ")+res.Error))
	}
	var lr model.MergeResult
	if err == nil {
		if err = json.Unmarshal(res.Result, &lr); err != nil || !slices.Contains(landStatuses, lr.Status) {
			err = fmt.Errorf("ptm-link on %s sent a git.land result ptm does not understand: %s", req.Machine, res.Result)
		}
	}
	if err != nil {
		o.Status = "error"
		o.Bug = l.fileBug(ctx, req.Project, anc, branch, "",
			"Landing "+branch+" failed",
			"ptm could not land the integration branch `"+branch+"` of "+anc.Key+":\n\n```\n"+clip(err.Error(), 2000)+"\n```\n\n"+
				"Find out why (`git status`, `git log`, the error above), fix what blocks it, and finish this task. ptm tries again when it is done.")
		return o
	}
	o.Status = lr.Status
	into := orDefault(lr.ParentBranch, "its parent branch")
	switch lr.Status {
	case model.LandMerged:
		o.Note = fmt.Sprintf("landed %s in %s at %s", branch, into, orDefault(lr.ShortSHA, lr.CommitSHA))
		comment := "ptm " + o.Note + " (all of its children are done)."
		if lr.CleanupWarning != "" {
			o.Note += "; " + lr.CleanupWarning
			comment += "\n\n**Note:** " + lr.CleanupWarning
		}
		_, _ = l.Store.AddComment(ctx, req.Project, anc.Key, comment, model.OwnerAgent, "ptm")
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
		comment := "ptm " + o.Note + ". It completes when the pull request merges."
		if err := l.awaitPR(ctx, req.Project, anc, lr); err != nil {
			o.Note += " (could not wait on it: " + err.Error() + ")"
			comment = "ptm " + o.Note + ". Its work is not in " + into + " until that pull request merges, and ptm cannot wait for it: watch and merge it yourself."
		}
		_, _ = l.Store.AddComment(ctx, req.Project, anc.Key, comment, model.OwnerAgent, "ptm")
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

// awaitPR blocks the parent on its landing pull request; ptm completes it when it merges. If
// that fails the parent stays done.
func (l *Lander) awaitPR(ctx context.Context, project string, parent model.Task, lr model.MergeResult) error {
	return l.Store.RunInTx(ctx, func(ctx context.Context) error {
		if _, _, err := l.Store.ReopenTaskWithOptions(ctx, project, parent.Key, store.ReopenOptions{KeepResolution: true}, model.OwnerAgent, "ptm"); err != nil {
			return err
		}
		_, err := l.Store.AwaitPullRequest(ctx, project, parent.Key, lr.PRRepo, lr.PRNumber, lr.PRURL, "", model.OwnerAgent, "ptm")
		return err
	})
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
