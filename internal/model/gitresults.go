package model

// Results of ptm-link's git commands (internal/link/git), as the server reads them.

// GitAuthor represents a validated git commit author/committer identity.
type GitAuthor struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// WorktreeResult describes the prepared or bound task worktree and recorded parent branch.
type WorktreeResult struct {
	MainRoot        string `json:"main_root"`
	WorktreePath    string `json:"worktree_path"`
	Branch          string `json:"branch"`
	ParentBranch    string `json:"parent_branch"`
	Remote          string `json:"remote,omitempty"`
	BaseCommit      string `json:"base_commit"`
	HeadCommit      string `json:"head_commit"`
	ManagedWorktree bool   `json:"managed_worktree"`
	ReusedBranch    bool   `json:"reused_branch,omitempty"`
	ReusedWorktree  bool   `json:"reused_worktree,omitempty"`
	// ReusedRemote names the remote copy of the task branch ("origin/ptm-7") when this call
	// brought commits in from it: another machine pushed them.
	ReusedRemote string `json:"reused_remote,omitempty"`
	// Warning says what the caller should settle before working on the branch, such as
	// commits on its remote copy that could not be brought in.
	Warning   string `json:"warning,omitempty"`
	Fetched   bool   `json:"fetched,omitempty"`
	MainDirty bool   `json:"main_dirty,omitempty"`
	// Ancestors are the parent tasks' integration branches, outermost first, with
	// Created set on the ones this call made (PTM-529).
	Ancestors []AncestorBranchResult `json:"ancestors,omitempty"`
}

// AncestorBranchResult reports one parent task's integration branch after
// EnsureAncestorBranches (hierarchical task branches, PTM-529).
type AncestorBranchResult struct {
	TaskKey      string `json:"task_key,omitempty"`
	Branch       string `json:"branch"`
	ParentBranch string `json:"parent_branch"`
	Created      bool   `json:"created,omitempty"`
}

// CommitResult reports the created checkpoint commit and any remaining dirty files.
type CommitResult struct {
	WorktreePath string    `json:"worktree_path"`
	Branch       string    `json:"branch,omitempty"`
	CommitSHA    string    `json:"commit_sha"`
	ShortSHA     string    `json:"short_sha"`
	Message      string    `json:"message"`
	Author       GitAuthor `json:"author"`
	Files        []string  `json:"files"`
	Remaining    []string  `json:"remaining,omitempty"`
	// Unscanned are the committed binary files, whose content was not searched for secrets.
	Unscanned []string `json:"unscanned,omitempty"`
	// FilesTotal, RemainingTotal and UnscannedTotal are set when that list was shortened.
	FilesTotal     int `json:"files_total,omitempty"`
	RemainingTotal int `json:"remaining_total,omitempty"`
	UnscannedTotal int `json:"unscanned_total,omitempty"`
}

// MergeResult.Status values returned by git.merge and git.resume.
const (
	MergeStatusMerged       = "merged"
	MergeStatusQueued       = "queued"
	MergeStatusConflict     = "conflict"
	MergeStatusVerifyFailed = "verify_failed"
	MergeStatusAborted      = "aborted"
	// MergeStatusPROpened: the pr strategy pushed the task branch and opened (or found) a
	// pull request against the parent branch; the parent branch itself is untouched.
	MergeStatusPROpened = "pr_opened"
)

// MergeResult reports the outcome of git.merge, git.resume or git.land.
type MergeResult struct {
	Status         string          `json:"status"`
	MainRoot       string          `json:"main_root"`
	WorktreePath   string          `json:"worktree_path,omitempty"`
	Branch         string          `json:"branch"`
	ParentBranch   string          `json:"parent_branch"`
	Remote         string          `json:"remote,omitempty"`
	CommitSHA      string          `json:"commit_sha,omitempty"`
	ShortSHA       string          `json:"short_sha,omitempty"`
	Files          []string        `json:"files,omitempty"`
	FilesTotal     int             `json:"files_total,omitempty"` // set when Files was shortened
	Pushed         bool            `json:"pushed,omitempty"`
	PushAttempts   int             `json:"push_attempts,omitempty"`
	AheadOfYou     []string        `json:"ahead_of_you,omitempty"`
	ExpiredTurn    string          `json:"expired_turn,omitempty"`
	Conflict       *ConflictPacket `json:"conflict,omitempty"`
	Verify         *VerifyOutcome  `json:"verify,omitempty"`
	Teardown       *TeardownResult `json:"teardown,omitempty"`
	CleanupWarning string          `json:"cleanup_warning,omitempty"`
	// PR* describe the pull request of a pr_opened merge.
	PRNumber int    `json:"pr_number,omitempty"`
	PRURL    string `json:"pr_url,omitempty"`
	PRRepo   string `json:"pr_repo,omitempty"`
	// PRExisting is true when an open pull request for the branch already existed.
	PRExisting bool `json:"pr_existing,omitempty"`
}

// VerifyOutcome summarizes a deterministic verify run inside the merge gate.
type VerifyOutcome struct {
	Status     string   `json:"status"` // passed, failed, no_checks
	Passed     bool     `json:"passed"`
	Summary    string   `json:"summary,omitempty"`
	FailedCmd  string   `json:"failed_cmd,omitempty"`
	Excerpt    string   `json:"excerpt,omitempty"`
	OutOfScope []string `json:"out_of_scope,omitempty"`
	DurationMs int64    `json:"duration_ms,omitempty"`
}

// TeardownResult summarizes what Engine.Teardown removed or skipped.
type TeardownResult struct {
	MainRoot         string `json:"main_root"`
	WorktreePath     string `json:"worktree_path,omitempty"`
	Branch           string `json:"branch,omitempty"`
	ParentBranch     string `json:"parent_branch,omitempty"`
	WorktreeRemoved  bool   `json:"worktree_removed,omitempty"`
	BranchDeleted    bool   `json:"branch_deleted,omitempty"`
	RecordRemoved    bool   `json:"record_removed,omitempty"`
	UnmanagedSkipped bool   `json:"unmanaged_skipped,omitempty"`
}

// ConflictPacket gives an agent compact context needed to resolve merge conflicts cleanly.
type ConflictPacket struct {
	Branch        string         `json:"branch"`
	ParentBranch  string         `json:"parent_branch"`
	WorktreePath  string         `json:"worktree_path"`
	BaseCommit    string         `json:"base_commit,omitempty"`
	TargetCommit  string         `json:"target_commit,omitempty"`
	Files         []ConflictFile `json:"files"`
	LandedCommits []LandedCommit `json:"landed_commits,omitempty"`
	Summary       string         `json:"summary"`
}

// ConflictFile describes one conflicted path and its extracted conflict hunks.
type ConflictFile struct {
	Path      string         `json:"path"`
	Status    string         `json:"status"`
	Hunks     []ConflictHunk `json:"hunks,omitempty"`
	Truncated bool           `json:"truncated,omitempty"`
}

// ConflictHunk holds one conflict block with surrounding context lines.
type ConflictHunk struct {
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Content   string `json:"content"`
}

// LandedCommit summarizes a commit that landed on the parent branch since the branch base.
type LandedCommit struct {
	SHA        string `json:"sha"`
	Subject    string `json:"subject"`
	Author     string `json:"author,omitempty"`
	TaskKey    string `json:"task_key,omitempty"`
	TaskTitle  string `json:"task_title,omitempty"`
	Resolution string `json:"resolution,omitempty"`
}
