package git

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// FileChange represents one staged or unstaged change in a git checkout.
type FileChange struct {
	Path     string `json:"path"`
	OrigPath string `json:"orig_path,omitempty"`
	Code     string `json:"code"`
}

// TreeStatus summarizes working-tree and index state for a git checkout.
type TreeStatus struct {
	Root             string       `json:"root"`
	Branch           string       `json:"branch,omitempty"`
	Detached         bool         `json:"detached,omitempty"`
	HeadCommit       string       `json:"head_commit,omitempty"`
	Dirty            bool         `json:"dirty"`
	MergeInProgress  bool         `json:"merge_in_progress,omitempty"`
	RebaseInProgress bool         `json:"rebase_in_progress,omitempty"`
	Staged           []FileChange `json:"staged,omitempty"`
	Unstaged         []FileChange `json:"unstaged,omitempty"`
	Untracked        []string     `json:"untracked,omitempty"`
	Conflicted       []string     `json:"conflicted,omitempty"`
}

// ChangedPaths returns the sorted, deduplicated list of repo-relative paths
// across Staged, Unstaged, Untracked, and Conflicted.
func (s *TreeStatus) ChangedPaths() []string {
	if s == nil {
		return nil
	}
	seen := make(map[string]struct{})
	for _, c := range s.Staged {
		seen[c.Path] = struct{}{}
	}
	for _, c := range s.Unstaged {
		seen[c.Path] = struct{}{}
	}
	for _, p := range s.Untracked {
		seen[p] = struct{}{}
	}
	for _, p := range s.Conflicted {
		seen[p] = struct{}{}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Status reports working-tree, index, conflict, and merge/rebase state for dir.
func (e *Engine) Status(ctx context.Context, dir string) (*TreeStatus, error) {
	info, err := e.InspectRepo(ctx, dir)
	if err != nil {
		return nil, err
	}
	out, stderr, err := e.run(ctx, info.CheckoutRoot, 0, nil, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, &Error{
			Code:    ErrGitCommand,
			Message: "git status failed",
			Stderr:  stderr,
			Err:     err,
		}
	}

	staged, unstaged, untracked, conflicted := parseStatusPorcelainZ(out)
	st := &TreeStatus{
		Root:             info.CheckoutRoot,
		Branch:           info.Branch,
		Detached:         info.Detached,
		HeadCommit:       info.HeadCommit,
		MergeInProgress:  pathExists(filepath.Join(info.GitDir, "MERGE_HEAD")),
		RebaseInProgress: pathExists(filepath.Join(info.GitDir, "rebase-merge")) || pathExists(filepath.Join(info.GitDir, "rebase-apply")),
		Staged:           staged,
		Unstaged:         unstaged,
		Untracked:        untracked,
		Conflicted:       conflicted,
	}
	st.Dirty = len(st.Staged) > 0 || len(st.Unstaged) > 0 || len(st.Untracked) > 0 || len(st.Conflicted) > 0
	return st, nil
}

// IsDirty reports whether dir has staged, unstaged, untracked, or conflicted changes.
func (e *Engine) IsDirty(ctx context.Context, dir string) (bool, error) {
	st, err := e.Status(ctx, dir)
	if err != nil {
		return false, err
	}
	return st.Dirty, nil
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func isConflictCode(code string) bool {
	switch code {
	case "DD", "AU", "UD", "UA", "DU", "AA", "UU":
		return true
	default:
		return false
	}
}

func parseStatusPorcelainZ(out string) (staged, unstaged []FileChange, untracked, conflicted []string) {
	staged, unstaged, untracked, conflicted, _ = parseStatusPorcelainZDetails(out)
	return staged, unstaged, untracked, conflicted
}

func parseStatusPorcelainZDetails(out string) (staged, unstaged []FileChange, untracked, conflicted []string, conflictCodes map[string]string) {
	tokens := strings.Split(out, "\x00")
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok == "" {
			continue
		}
		if len(tok) < 4 || tok[2] != ' ' {
			continue
		}
		x, y := tok[0], tok[1]
		code := tok[:2]
		path := tok[3:]
		origPath := ""
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if i+1 < len(tokens) {
				i++
				origPath = tokens[i]
			}
		}

		if isConflictCode(code) {
			conflicted = append(conflicted, path)
			if conflictCodes == nil {
				conflictCodes = make(map[string]string)
			}
			conflictCodes[path] = code
			continue
		}
		if code == "??" {
			untracked = append(untracked, path)
			continue
		}
		if code == "!!" {
			continue
		}
		if x != ' ' {
			stagedOrig := ""
			if x == 'R' || x == 'C' {
				stagedOrig = origPath
			}
			staged = append(staged, FileChange{Path: path, OrigPath: stagedOrig, Code: code})
		}
		if y != ' ' {
			unstagedOrig := ""
			if y == 'R' || y == 'C' {
				unstagedOrig = origPath
			}
			unstaged = append(unstaged, FileChange{Path: path, OrigPath: unstagedOrig, Code: code})
		}
	}
	return staged, unstaged, untracked, conflicted, conflictCodes
}
