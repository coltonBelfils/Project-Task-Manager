package mcp

import (
	"encoding/json"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// addInput is the part of a ptm_add task (single or batch item) that readiness
// checks need.
type addInput struct {
	TmpID              string   `json:"tmp_id"`
	Parent             string   `json:"parent"`
	Title              string   `json:"title"`
	Description        string   `json:"description"`
	AcceptanceCriteria string   `json:"acceptance_criteria"`
	Kind               string   `json:"kind"`
	OwnerRole          string   `json:"owner_role"`
	Difficulty         string   `json:"difficulty"`
	FileRefs           []string `json:"file_refs"`
	VerifyCmds         []string `json:"verify_cmds"`
}

// readinessWarning returns a warning when a just-created leaf is eligible for a
// small worker model (trivial/easy/medium agent work) but lacks scaffolding.
func readinessWarning(ref string, in addInput) string {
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

// singleReadinessWarnings checks a single-task ptm_add.
func singleReadinessWarnings(m map[string]json.RawMessage, key string) []string {
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	var in addInput
	if json.Unmarshal(b, &in) != nil {
		return nil
	}
	ref := key
	if ref == "" {
		ref = fmt.Sprintf("%q", strings.TrimSpace(in.Title))
	}
	if w := readinessWarning(ref, in); w != "" {
		return []string{w}
	}
	return nil
}

// batchReadinessWarnings checks each item of a ptm_add tasks list. Items that
// another item in the batch names as its parent are not leaves and are skipped.
func batchReadinessWarnings(raw json.RawMessage, reply any) []string {
	var keys []string
	if out, err := toMap(reply); err == nil {
		tasks, _ := out["tasks"].([]any)
		for _, t := range tasks {
			tm, _ := t.(map[string]any)
			k, _ := tm["key"].(string)
			keys = append(keys, k)
		}
	}
	var items []addInput
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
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
		ref := fmt.Sprintf("%q", strings.TrimSpace(it.Title))
		if i < len(keys) && keys[i] != "" {
			ref = keys[i]
		}
		if w := readinessWarning(ref, it); w != "" {
			out = append(out, w)
		}
	}
	return out
}
