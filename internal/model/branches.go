package model

import (
	"strings"
)

// TaskBranchName derives the git branch name for a task key ("PTM-271" -> "ptm-271").
// ptm-link's git.DefaultBranchName uses the same rule.
func TaskBranchName(taskKey string) string {
	s := strings.ToLower(strings.TrimSpace(taskKey))
	if s == "" {
		return ""
	}
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if valid {
			if r == '-' {
				if prevDash {
					continue
				}
				prevDash = true
			} else {
				prevDash = false
			}
			b.WriteRune(r)
			continue
		}
		if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.ReplaceAll(b.String(), "..", "-")
	out = strings.Trim(out, ".-")
	out = strings.TrimSuffix(out, ".lock")
	out = strings.Trim(out, ".-")
	return out
}

// git.land result statuses (PTM-533): the git merge statuses, plus no_branch (the parent
// task never had an integration branch) and nothing (it has nothing its parent lacks).
const (
	LandMerged       = MergeStatusMerged
	LandPROpened     = MergeStatusPROpened
	LandConflict     = MergeStatusConflict
	LandVerifyFailed = MergeStatusVerifyFailed
	LandNoBranch     = "no_branch"
	LandNothing      = "nothing"
)

// BranchAncestor is one parent task's integration branch in a child's branch chain
// (hierarchical task branches, PTM-529).
type BranchAncestor struct {
	TaskKey string `json:"task_key"`
	Branch  string `json:"branch"`
	// TaskCreatedAt tells the task from an earlier one with the same key, whose branch of the
	// same name may still be around.
	TaskCreatedAt string `json:"task_created_at,omitempty"`
}

// BranchAncestors lists the branches of parent tasks.
func BranchAncestors(tasks []Task) []BranchAncestor {
	var out []BranchAncestor
	for _, t := range tasks {
		if b := TaskBranchName(t.Key); b != "" {
			out = append(out, BranchAncestor{TaskKey: t.Key, Branch: b, TaskCreatedAt: t.CreatedAt})
		}
	}
	return out
}

// BranchChain is where a task's branch forks from and merges back into.
type BranchChain struct {
	// ParentBranch is the branch the task's own branch is cut from and merges into.
	ParentBranch string
	// Ancestors are the parent tasks' integration branches, nearest first. Ancestors[0]
	// is ParentBranch when it is set. Empty for a top-level task.
	Ancestors []BranchAncestor
	// BaseBranch is what the outermost ancestor branch forks from and lands in; empty
	// means the ancestor's recorded parent, else the main checkout's branch.
	BaseBranch string
}

// ResolveBranchChain works out a task's branch chain from its parent tasks' branches (nearest
// first) and an explicit parent_branch, if one was given:
//   - a top-level task: the explicit parent branch, unchanged, and no ancestors;
//   - no explicit parent: the nearest ancestor's branch, the whole chain;
//   - explicit parent naming an ancestor's branch: that ancestor and those above it
//     (the nearer ancestors are skipped);
//   - any other explicit parent: the whole chain, with the explicit branch as the base
//     the outermost ancestor forks from.
func ResolveBranchChain(chain []BranchAncestor, explicitParent string) BranchChain {
	explicitParent = strings.TrimSpace(explicitParent)
	if len(chain) == 0 {
		return BranchChain{ParentBranch: explicitParent}
	}
	if explicitParent == "" {
		return BranchChain{ParentBranch: chain[0].Branch, Ancestors: chain}
	}
	for i, a := range chain {
		if a.Branch == explicitParent {
			return BranchChain{ParentBranch: explicitParent, Ancestors: chain[i:]}
		}
	}
	return BranchChain{ParentBranch: chain[0].Branch, Ancestors: chain, BaseBranch: explicitParent}
}

// CompositeVerifyCmds is the verify gate of a parent task's landing: its own verify_cmds,
// then each non-cancelled descendant's, each command once, in that order.
func CompositeVerifyCmds(parent Task, descendants []Task) []string {
	seen := map[string]bool{}
	var out []string
	add := func(cmds []string) {
		for _, c := range cmds {
			c = strings.TrimSpace(c)
			if c != "" && !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	add(parent.VerifyCmds)
	for _, d := range descendants {
		if d.Status != StatusCancelled {
			add(d.VerifyCmds)
		}
	}
	return out
}

// PendingLanding is a done parent task whose integration branch has not landed yet (PTM-913).
type PendingLanding struct {
	TaskID  int64  `json:"-"`
	Project string `json:"-"`
	Task    string `json:"task"`
	Title   string `json:"title"`
	Branch  string `json:"branch"`
	Machine string `json:"machine"` // the ptm-link machine that has the branch
	RepoDir string `json:"-"`
	Since   string `json:"since"`
	TriedAt string `json:"tried_at,omitempty"`
	Note    string `json:"note,omitempty"` // what it waits for, or why it failed
}
