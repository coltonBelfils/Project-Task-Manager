// Package git implements deterministic local git operations for ptm-link:
// repository inspection, fetching, worktree/branch management, dirty-tree
// detection, secret-checked scoped checkpoint commits, and clean teardown.
package git

import (
	"errors"
	"fmt"
)

// ErrorCode classifies deterministic failures returned by Engine.
type ErrorCode string

const (
	ErrNotGitRepo          ErrorCode = "NOT_GIT_REPO"
	ErrUnbornRepo          ErrorCode = "UNBORN_REPO"
	ErrDetachedHead        ErrorCode = "DETACHED_HEAD"
	ErrDirtyTree           ErrorCode = "DIRTY_TREE"
	ErrInvalidRef          ErrorCode = "INVALID_REF"
	ErrInvalidPath         ErrorCode = "INVALID_PATH"
	ErrValidation          ErrorCode = "VALIDATION_ERROR"
	ErrSecretDetected      ErrorCode = "SECRET_DETECTED"
	ErrNothingToCommit     ErrorCode = "NOTHING_TO_COMMIT"
	ErrMissingAuthor       ErrorCode = "MISSING_AUTHOR"
	ErrBranchInUse         ErrorCode = "BRANCH_IN_USE"
	ErrWorktreeMismatch    ErrorCode = "WORKTREE_MISMATCH"
	ErrWorktreeDirty       ErrorCode = "WORKTREE_DIRTY"
	ErrUnmergedBranch      ErrorCode = "UNMERGED_BRANCH"
	ErrMergeInProgress     ErrorCode = "MERGE_IN_PROGRESS"
	ErrParentCheckoutDirty ErrorCode = "PARENT_CHECKOUT_DIRTY"
	ErrDivergedParent      ErrorCode = "DIVERGED_PARENT"
	ErrConflict            ErrorCode = "MERGE_CONFLICT"
	ErrNonFastForward      ErrorCode = "NON_FAST_FORWARD"
	ErrPushRejected        ErrorCode = "PUSH_REJECTED"
	ErrVerifyFailed        ErrorCode = "VERIFY_FAILED"
	ErrRemoteFailed        ErrorCode = "REMOTE_FAILED"
	ErrGitCommand          ErrorCode = "GIT_COMMAND_FAILED"
	ErrRepoBusy            ErrorCode = "REPO_BUSY"
	ErrGHUnavailable       ErrorCode = "GH_UNAVAILABLE"
	ErrPRFailed            ErrorCode = "PR_FAILED"
)

// SecretFinding describes one potential secret detected before staging or committing.
// Secret values themselves are never stored or returned.
type SecretFinding struct {
	Path string `json:"path"`
	Rule string `json:"rule"`
	Line int    `json:"line,omitempty"`
}

// Error is a structured error returned by git operations.
type Error struct {
	Code     ErrorCode       `json:"code"`
	Message  string          `json:"message"`
	Hint     string          `json:"hint,omitempty"`
	Stderr   string          `json:"stderr,omitempty"`
	Findings []SecretFinding `json:"findings,omitempty"`
	Err      error           `json:"-"`
}

func (e *Error) Error() string {
	msg := e.Message
	if msg == "" && e.Err != nil {
		msg = e.Err.Error()
	}
	if e.Stderr != "" {
		if msg != "" {
			msg += ": " + e.Stderr
		} else {
			msg = e.Stderr
		}
	}
	if e.Hint != "" {
		return fmt.Sprintf("%s (hint: %s)", msg, e.Hint)
	}
	return msg
}

func (e *Error) Unwrap() error {
	return e.Err
}

// CodeOf returns the ErrorCode if err wraps an *Error, or "".
func CodeOf(err error) ErrorCode {
	var ge *Error
	if errors.As(err, &ge) {
		return ge.Code
	}
	return ""
}

func newError(code ErrorCode, msg, hint string) *Error {
	return &Error{Code: code, Message: msg, Hint: hint}
}
