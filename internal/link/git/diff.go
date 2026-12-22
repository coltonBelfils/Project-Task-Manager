package git

import (
	"context"
	"sort"
	"strings"
)

// ChangedFiles lists every path a task checkout changed: commits since Base plus staged,
// unstaged, untracked and conflicted work. Deletions and both sides of renames count.
type ChangedFiles struct {
	Root  string   `json:"root"`
	Base  string   `json:"base,omitempty"`  // commit the branch diverged from; "" = working tree only
	From  string   `json:"from,omitempty"`  // where Base came from: explicit, parent_branch, default_branch
	Paths []string `json:"paths,omitempty"` // repo-relative, sorted, deduplicated
}

// ChangedSince reports the files changed in dir's checkout. base is a commit-ish to diff
// committed work against; when empty it is the merge-base with the branch's recorded
// parent branch, else with the repository's default branch (when that is not the current
// branch). With no base found, only uncommitted changes are listed.
func (e *Engine) ChangedSince(ctx context.Context, dir, base string) (*ChangedFiles, error) {
	info, err := e.InspectRepo(ctx, dir)
	if err != nil {
		return nil, err
	}
	root := info.CheckoutRoot
	out := &ChangedFiles{Root: root}
	seen := map[string]bool{}
	add := func(p string) {
		if p = strings.TrimSpace(p); p != "" {
			seen[p] = true
		}
	}

	if base = strings.TrimSpace(base); base != "" {
		sha, err := e.revParseCommit(ctx, root, base)
		if err != nil {
			return nil, err
		}
		out.Base, out.From = sha, "explicit"
	} else if !info.Unborn {
		out.Base, out.From = e.defaultDiffBase(ctx, info)
	}

	if out.Base != "" {
		names, stderr, err := e.run(ctx, root, 0, nil, "diff", "--name-only", "-z", "--no-renames", out.Base, "HEAD", "--")
		if err != nil {
			return nil, &Error{Code: ErrGitCommand, Message: "git diff failed", Stderr: stderr, Err: err}
		}
		for _, p := range strings.Split(names, "\x00") {
			add(p)
		}
	}

	st, err := e.Status(ctx, root)
	if err != nil {
		return nil, err
	}
	for _, p := range st.ChangedPaths() {
		add(p)
	}
	for _, c := range append(append([]FileChange{}, st.Staged...), st.Unstaged...) {
		add(c.OrigPath)
	}

	for p := range seen {
		out.Paths = append(out.Paths, p)
	}
	sort.Strings(out.Paths)
	return out, nil
}

// ChangedPaths is ChangedSince for the verify package: the base commit and the changed files.
func (e *Engine) ChangedPaths(ctx context.Context, dir, base string) (since string, paths []string, err error) {
	ch, err := e.ChangedSince(ctx, dir, base)
	if err != nil {
		return "", nil, err
	}
	return ch.Base, ch.Paths, nil
}

// defaultDiffBase finds the commit the current branch started from.
func (e *Engine) defaultDiffBase(ctx context.Context, info *RepoInfo) (sha, from string) {
	root := info.CheckoutRoot
	if info.Branch != "" {
		if rec, err := loadBranchRecord(info.GitCommonDir, info.Branch); err == nil && rec != nil && rec.ParentBranch != "" {
			remote := rec.Remote
			if remote == "" {
				remote = "origin"
			}
			if sha := e.newestMergeBase(ctx, root, rec.ParentBranch, remote, rec.BaseCommit); sha != "" {
				return sha, "parent_branch"
			}
		}
	}
	for _, parent := range []string{e.remoteHeadBranch(ctx, root, "origin"), mainWorktreeBranch(info)} {
		if parent == "" || parent == info.Branch {
			continue
		}
		if sha := e.newestMergeBase(ctx, root, parent, "origin", ""); sha != "" {
			return sha, "default_branch"
		}
	}
	return "", ""
}

// newestMergeBase is the merge-base of HEAD with the local or remote-tracking parent branch,
// whichever is newer, so a stale local branch does not pull in commits that are not ours.
func (e *Engine) newestMergeBase(ctx context.Context, dir, parent, remote, fallback string) string {
	best := ""
	for _, ref := range []string{"refs/heads/" + parent, "refs/remotes/" + remote + "/" + parent} {
		if !e.refExists(ctx, dir, ref) {
			continue
		}
		out, _, err := e.run(ctx, dir, 0, nil, "merge-base", ref, "HEAD")
		sha := strings.TrimSpace(out)
		if err != nil || sha == "" {
			continue
		}
		if best == "" {
			best = sha
		} else if e.isAncestor(ctx, dir, best, sha) {
			best = sha
		}
	}
	if best == "" {
		return fallback
	}
	return best
}
