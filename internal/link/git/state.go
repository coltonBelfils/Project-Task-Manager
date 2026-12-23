package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ptm/internal/projpath"
)

// BranchRecord stores task-branch metadata inside the shared git common directory
// so later merge and cleanup stages know which parent branch to merge back into.
type BranchRecord struct {
	TaskKey string `json:"task_key,omitempty"`
	// TaskCreatedAt tells the task from an earlier or later one with the same key (owner.go).
	TaskCreatedAt   string `json:"task_created_at,omitempty"`
	Branch          string `json:"branch"`
	ParentBranch    string `json:"parent_branch"`
	Remote          string `json:"remote,omitempty"`
	BaseCommit      string `json:"base_commit,omitempty"`
	WorktreePath    string `json:"worktree_path,omitempty"`
	ManagedWorktree bool   `json:"managed_worktree"`
	// Released is set once ptm is finished with the branch (merged or torn down) but left its
	// worktree in place because ptm did not make it. The same task keeps its parent branch if
	// it goes on there; the next task does not inherit it (recordForTask).
	Released  bool   `json:"released,omitempty"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

func sanitizePrefix(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
		if b.Len() >= 40 {
			break
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" {
		return "branch"
	}
	return out
}

// branchFiles keeps one JSON file per branch in a folder of the git common dir.
type branchFiles[T any] struct{ folder string }

var (
	branchRecords = branchFiles[BranchRecord]{"branches"}
	mergeStates   = branchFiles[MergeState]{"merges"}
)

func (f branchFiles[T]) dir(gitCommonDir string) string {
	return filepath.Join(gitCommonDir, "ptm", f.folder)
}

func (f branchFiles[T]) path(gitCommonDir, branch string) string {
	sum := sha256.Sum256([]byte(branch))
	return filepath.Join(f.dir(gitCommonDir), sanitizePrefix(branch)+"-"+hex.EncodeToString(sum[:6])+".json")
}

// load returns nil when there is no file for branch.
func (f branchFiles[T]) load(gitCommonDir, branch string) (*T, error) {
	if strings.TrimSpace(branch) == "" {
		return nil, nil
	}
	return f.read(f.path(gitCommonDir, branch))
}

func (f branchFiles[T]) read(path string) (*T, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &v, nil
}

func (f branchFiles[T]) save(gitCommonDir, branch string, v T) error {
	if strings.TrimSpace(branch) == "" {
		return newError(ErrValidation, "a branch is required to save its state", "")
	}
	return writeJSONAtomic(f.dir(gitCommonDir), f.path(gitCommonDir, branch), v)
}

// remove reports whether there was a file for branch.
func (f branchFiles[T]) remove(gitCommonDir, branch string) (bool, error) {
	if strings.TrimSpace(branch) == "" {
		return false, nil
	}
	err := os.Remove(f.path(gitCommonDir, branch))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (f branchFiles[T]) list(gitCommonDir string) ([]T, error) {
	entries, err := os.ReadDir(f.dir(gitCommonDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []T
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		v, err := f.read(filepath.Join(f.dir(gitCommonDir), ent.Name()))
		if err != nil {
			return nil, err
		}
		if v != nil {
			out = append(out, *v)
		}
	}
	return out, nil
}

func loadBranchRecord(gitCommonDir, branch string) (*BranchRecord, error) {
	return branchRecords.load(gitCommonDir, branch)
}

func saveBranchRecord(gitCommonDir string, rec BranchRecord) error {
	now := time.Now().UTC().Format(time.RFC3339)
	if rec.CreatedAt == "" {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	if rec.WorktreePath != "" {
		rec.WorktreePath = projpath.Resolve(rec.WorktreePath)
	}
	return branchRecords.save(gitCommonDir, rec.Branch, rec)
}

func deleteBranchRecord(gitCommonDir, branch string) (bool, error) {
	return branchRecords.remove(gitCommonDir, branch)
}

func listBranchRecordsFromDir(gitCommonDir string) ([]BranchRecord, error) {
	out, err := branchRecords.list(gitCommonDir)
	sort.Slice(out, func(i, j int) bool { return out[i].Branch < out[j].Branch })
	return out, err
}

// branchRecordForWorktree returns the branch record whose worktree is wtPath, if any.
func branchRecordForWorktree(gitCommonDir, wtPath string) (*BranchRecord, error) {
	records, err := listBranchRecordsFromDir(gitCommonDir)
	if err != nil {
		return nil, err
	}
	for i := range records {
		if records[i].WorktreePath != "" && projpath.Resolve(records[i].WorktreePath) == wtPath {
			return &records[i], nil
		}
	}
	return nil, nil
}

func writeJSONAtomic(dir, targetPath string, v any) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// managesWorktree reports whether ptm made the worktree at wtPath, so that ptm may remove it.
// A record speaks only for its own worktree path: the branch may since have been checked out in
// a worktree the user made.
func (r *BranchRecord) managesWorktree(wtPath string) bool {
	return r != nil && r.ManagedWorktree && (r.WorktreePath == "" || projpath.Resolve(r.WorktreePath) == projpath.Resolve(wtPath))
}

// recordForTask returns rec, or nil when it was left by another task that is finished with the
// branch, so its parent branch says nothing about taskKey. createdAt is when the task was
// created, "" if not known.
func recordForTask(rec *BranchRecord, taskKey, createdAt string) *BranchRecord {
	taskKey = strings.TrimSpace(taskKey)
	if rec.ofEarlierTask(taskKey, createdAt) {
		return nil
	}
	if rec != nil && rec.Released && taskKey != "" && !strings.EqualFold(taskKey, rec.TaskKey) {
		return nil
	}
	return rec
}

// GetBranchRecord returns persisted metadata for branch in the repository containing repoDir,
// or (nil, nil) when no record exists.
func (e *Engine) GetBranchRecord(ctx context.Context, repoDir, branch string) (*BranchRecord, error) {
	info, err := e.InspectRepo(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	return loadBranchRecord(info.GitCommonDir, strings.TrimSpace(branch))
}

// FindBranchRecordByWorktree finds the persisted record matching worktreePath,
// or returns (nil, nil) if none matches.
func (e *Engine) FindBranchRecordByWorktree(ctx context.Context, repoDir, worktreePath string) (*BranchRecord, error) {
	info, err := e.InspectRepo(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	target := projpath.Resolve(worktreePath)
	if target == "" {
		return nil, nil
	}
	return branchRecordForWorktree(info.GitCommonDir, target)
}

// ListBranchRecords returns all persisted branch records for the repository containing repoDir,
// sorted by branch name.
func (e *Engine) ListBranchRecords(ctx context.Context, repoDir string) ([]BranchRecord, error) {
	info, err := e.InspectRepo(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	return listBranchRecordsFromDir(info.GitCommonDir)
}

// MergeState stores pending conflict-pause metadata inside the shared git common directory
// so ResumeMerge knows the parent branch, remote, task key, and turn state.
type MergeState struct {
	TaskKey      string `json:"task_key,omitempty"`
	Branch       string `json:"branch"`
	ParentBranch string `json:"parent_branch"`
	Remote       string `json:"remote,omitempty"`
	BaseCommit   string `json:"base_commit,omitempty"`
	TargetCommit string `json:"target_commit,omitempty"`
	WorktreePath string `json:"worktree_path,omitempty"`
	Agent        string `json:"agent,omitempty"`
	TurnHeld     bool   `json:"turn_held,omitempty"`
	// Conflicted are the files that had conflicts. Git forgets them once they are staged.
	Conflicted []string `json:"conflicted,omitempty"`
	// Sync* are set when the conflict is in an ancestor integration branch's sync with
	// its own parent (PTM-532), not in the task branch: the merge is in SyncWorktree.
	SyncBranch   string `json:"sync_branch,omitempty"`
	SyncParent   string `json:"sync_parent,omitempty"`
	SyncWorktree string `json:"sync_worktree,omitempty"`
	SyncTemp     bool   `json:"sync_temp,omitempty"`
	UpdatedAt    string `json:"updated_at"`
}

func loadMergeState(gitCommonDir, branch string) (*MergeState, error) {
	return mergeStates.load(gitCommonDir, branch)
}

func saveMergeState(gitCommonDir string, st MergeState) error {
	st.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if st.WorktreePath != "" {
		st.WorktreePath = projpath.Resolve(st.WorktreePath)
	}
	return mergeStates.save(gitCommonDir, st.Branch, st)
}

func deleteMergeState(gitCommonDir, branch string) (bool, error) {
	return mergeStates.remove(gitCommonDir, branch)
}

// GetMergeState returns persisted conflict-pause metadata for branch in the repository containing
// repoDir, or (nil, nil) when none exists.
func (e *Engine) GetMergeState(ctx context.Context, repoDir, branch string) (*MergeState, error) {
	info, err := e.InspectRepo(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	return loadMergeState(info.GitCommonDir, strings.TrimSpace(branch))
}
