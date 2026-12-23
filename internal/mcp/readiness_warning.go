package mcp

import (
	"fmt"
	"strings"

	"ptm/internal/model"
)

// readinessInput is the part of a new task that the readiness check needs.
type readinessInput struct {
	Description, AcceptanceCriteria, Kind, OwnerRole, Difficulty string
	FileRefs, VerifyCmds                                         []string
}

func (a addArgs) readinessInput() readinessInput {
	return readinessInput{Description: a.Description, AcceptanceCriteria: a.AcceptanceCriteria, Kind: a.Kind,
		OwnerRole: a.OwnerRole, Difficulty: a.Difficulty, FileRefs: a.FileRefs, VerifyCmds: a.VerifyCmds}
}

func (t batchAddTask) readinessInput() readinessInput {
	return readinessInput{Description: t.Description, AcceptanceCriteria: t.AcceptanceCriteria, Kind: t.Kind,
		OwnerRole: t.OwnerRole, Difficulty: t.Difficulty, FileRefs: t.FileRefs, VerifyCmds: t.VerifyCmds}
}

// readinessWarning returns a warning when a just-created leaf is eligible for a
// small worker model (trivial/easy/medium agent work) but lacks scaffolding.
func readinessWarning(ref string, in readinessInput) string {
	kind := model.Kind(strings.ToLower(strings.TrimSpace(in.Kind)))
	if kind == "" {
		kind = model.KindTask
	}
	owner := model.OwnerRole(strings.ToLower(strings.TrimSpace(in.OwnerRole)))
	if owner == "" {
		owner = model.OwnerAgent
	}
	diff, err := model.NormalizeDifficulty(in.Difficulty)
	if err != nil {
		return ""
	}
	t := model.Task{
		Kind: kind, OwnerRole: owner, Difficulty: diff, Status: model.StatusTodo, IsLeaf: true,
		Description: in.Description, AcceptanceCriteria: in.AcceptanceCriteria,
		FileRefs: in.FileRefs, VerifyCmds: in.VerifyCmds,
	}
	gaps := model.ReadinessGaps(t)
	if len(gaps) == 0 {
		return ""
	}
	return fmt.Sprintf("%s is %s but not ready for a small worker model: add %s (ptm_update), or raise its difficulty.",
		ref, diff, model.ReadinessHint(gaps))
}

// batchReadinessWarnings checks each task of a batch, naming it by its key in created (the
// tasks, in input order). One that another in the batch names as its parent is not a leaf.
func batchReadinessWarnings(items []batchAddTask, created []itemSummary) []string {
	parents := map[string]bool{}
	for _, it := range items {
		if p := strings.TrimPrefix(strings.TrimSpace(it.Parent), "@"); p != "" {
			parents[p] = true
		}
	}
	var out []string
	for i, it := range items {
		if it.TmpID != "" && parents[strings.TrimPrefix(it.TmpID, "@")] {
			continue
		}
		if w := readinessWarning(created[i].Key, it.readinessInput()); w != "" {
			out = append(out, w)
		}
	}
	return out
}
