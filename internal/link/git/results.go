package git

import (
	"ptm/internal/model"
)

// The engine's results cross the wire to the server, so model defines them.
type (
	Author               = model.GitAuthor
	WorktreeResult       = model.WorktreeResult
	AncestorBranchResult = model.AncestorBranchResult
	CommitResult         = model.CommitResult
	MergeResult          = model.MergeResult
	VerifyOutcome        = model.VerifyOutcome
	TeardownResult       = model.TeardownResult
	ConflictPacket       = model.ConflictPacket
	ConflictFile         = model.ConflictFile
	ConflictHunk         = model.ConflictHunk
	LandedCommit         = model.LandedCommit
)

// MergeResult.Status values returned by Engine.Merge and Engine.ResumeMerge.
const (
	MergeStatusMerged       = model.MergeStatusMerged
	MergeStatusQueued       = model.MergeStatusQueued
	MergeStatusConflict     = model.MergeStatusConflict
	MergeStatusVerifyFailed = model.MergeStatusVerifyFailed
	MergeStatusAborted      = model.MergeStatusAborted
	MergeStatusPROpened     = model.MergeStatusPROpened
)
