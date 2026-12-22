package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// BranchRecord stores task-branch metadata inside the shared git common directory
// so later merge and cleanup stages know which parent branch to merge back into.
type BranchRecord struct {
	TaskKey         string `json:"task_key,omitempty"`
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

func branchRecordsDir(gitCommonDir string) string {
	return filepath.Join(gitCommonDir, "ptm", "branches")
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

func branchRecordPath(gitCommonDir, branch string) string {
	sum := sha256.Sum256([]byte(branch))
	hash := hex.EncodeToString(sum[:6])
	return filepath.Join(branchRecordsDir(gitCommonDir), sanitizePrefix(branch)+"-"+hash+".json")
}

func loadBranchRecord(gitCommonDir, branch string) (*BranchRecord, error) {
	if strings.TrimSpace(branch) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(branchRecordPath(gitCommonDir, branch))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var rec BranchRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func saveBranchRecord(gitCommonDir string, rec BranchRecord) error {
	if strings.TrimSpace(rec.Branch) == "" {
		return newError(ErrValidation, "branch is required to save branch record", "")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if rec.CreatedAt == "" {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	if rec.WorktreePath != "" {
		rec.WorktreePath = canonicalPath(rec.WorktreePath)
	}

	return writeJSONAtomic(branchRecordsDir(gitCommonDir), branchRecordPath(gitCommonDir, rec.Branch), rec)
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
	return r != nil && r.ManagedWorktree && (r.WorktreePath == "" || canonicalPath(r.WorktreePath) == canonicalPath(wtPath))
}

// recordForTask returns rec, or nil when it was left by another task that is finished with the
// branch, so its parent branch says nothing about taskKey.
func recordForTask(rec *BranchRecord, taskKey string) *BranchRecord {
	taskKey = strings.TrimSpace(taskKey)
	if rec != nil && rec.Released && taskKey != "" && !strings.EqualFold(taskKey, rec.TaskKey) {
		return nil
	}
	return rec
}

func deleteBranchRecord(gitCommonDir, branch string) (bool, error) {
	if strings.TrimSpace(branch) == "" {
		return false, nil
	}
	err := os.Remove(branchRecordPath(gitCommonDir, branch))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func listBranchRecordsFromDir(gitCommonDir string) ([]BranchRecord, error) {
	dir := branchRecordsDir(gitCommonDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []BranchRecord
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") || strings.HasPrefix(ent.Name(), ".tmp-") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			return nil, err
		}
		var rec BranchRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Branch < out[j].Branch
	})
	return out, nil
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
	target := canonicalPath(worktreePath)
	if target == "" {
		return nil, nil
	}
	records, err := listBranchRecordsFromDir(info.GitCommonDir)
	if err != nil {
		return nil, err
	}
	for i := range records {
		if records[i].WorktreePath != "" && canonicalPath(records[i].WorktreePath) == target {
			rec := records[i]
			return &rec, nil
		}
	}
	return nil, nil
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

// conflicted is ms.Conflicted, for an ms that may be nil.
func (ms *MergeState) conflicted() []string {
	if ms == nil {
		return nil
	}
	return ms.Conflicted
}

func mergeStatesDir(gitCommonDir string) string {
	return filepath.Join(gitCommonDir, "ptm", "merges")
}

func mergeStatePath(gitCommonDir, branch string) string {
	sum := sha256.Sum256([]byte(branch))
	hash := hex.EncodeToString(sum[:6])
	return filepath.Join(mergeStatesDir(gitCommonDir), sanitizePrefix(branch)+"-"+hash+".json")
}

func loadMergeState(gitCommonDir, branch string) (*MergeState, error) {
	if strings.TrimSpace(branch) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(mergeStatePath(gitCommonDir, branch))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var st MergeState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func saveMergeState(gitCommonDir string, st MergeState) error {
	if strings.TrimSpace(st.Branch) == "" {
		return newError(ErrValidation, "branch is required to save merge state", "")
	}
	st.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if st.WorktreePath != "" {
		st.WorktreePath = canonicalPath(st.WorktreePath)
	}
	return writeJSONAtomic(mergeStatesDir(gitCommonDir), mergeStatePath(gitCommonDir, st.Branch), st)
}

func deleteMergeState(gitCommonDir, branch string) (bool, error) {
	if strings.TrimSpace(branch) == "" {
		return false, nil
	}
	err := os.Remove(mergeStatePath(gitCommonDir, branch))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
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
