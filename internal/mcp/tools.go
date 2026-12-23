package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"

	"ptm/internal/model"
)

func decodeArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return model.NewAppError(
			model.ErrCodeValidation,
			fmt.Sprintf("invalid tool arguments: %v", err),
			"Check parameter names and types against the tool's inputSchema.",
		)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return model.NewAppError(
			model.ErrCodeValidation,
			"invalid tool arguments: unexpected trailing data",
			"Pass a single JSON object matching inputSchema.",
		)
	}
	return nil
}

func boolPtr(b bool) *bool { return &b }

func roHints() *ToolAnnotations {
	return &ToolAnnotations{
		ReadOnlyHint:    boolPtr(true),
		DestructiveHint: boolPtr(false),
		IdempotentHint:  boolPtr(true),
		OpenWorldHint:   boolPtr(false),
	}
}

func writeHints(idempotent bool) *ToolAnnotations {
	return &ToolAnnotations{
		DestructiveHint: boolPtr(false),
		IdempotentHint:  trueOrNil(idempotent),
		OpenWorldHint:   boolPtr(false),
	}
}

func destructiveHints(idempotent bool) *ToolAnnotations {
	return &ToolAnnotations{
		DestructiveHint: boolPtr(true),
		IdempotentHint:  trueOrNil(idempotent),
		OpenWorldHint:   boolPtr(false),
	}
}

// trueOrNil leaves out a hint that is false by default (readOnlyHint, idempotentHint).
func trueOrNil(b bool) *bool {
	if !b {
		return nil
	}
	return &b
}

func objSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string, enumVals ...string) map[string]any {
	p := map[string]any{
		"type":        "string",
		"description": desc,
	}
	if len(enumVals) > 0 {
		p["enum"] = enumVals
	}
	return p
}

func boolProp(desc string) map[string]any {
	return map[string]any{
		"type":        "boolean",
		"description": desc,
	}
}

func intProp(desc string, minVal, maxVal *int) map[string]any {
	p := map[string]any{
		"type":        "integer",
		"description": desc,
	}
	if minVal != nil {
		p["minimum"] = *minVal
	}
	if maxVal != nil {
		p["maximum"] = *maxVal
	}
	return p
}

func intPtr(v int) *int { return &v }

func telemetryProp() map[string]any {
	return objSchema(map[string]any{
		"provider":           strProp("Provider/harness name (e.g. claude, codex, antigravity)."),
		"model":              strProp("Model identifier."),
		"duration_ms":        intProp("Execution duration in milliseconds.", intPtr(0), nil),
		"input_tokens":       intProp("Input tokens used.", intPtr(0), nil),
		"output_tokens":      intProp("Output tokens generated.", intPtr(0), nil),
		"cached_tokens":      intProp("Cached input tokens read.", intPtr(0), nil),
		"cache_write_tokens": intProp("Input tokens written to the prompt cache.", intPtr(0), nil),
		"effort":             strProp("Reasoning effort level the model ran at (e.g. low, medium, high)."),
		"verify_attempts":    intProp("Verification command runs attempted.", intPtr(0), nil),
		"verify_passed":      boolProp("Whether verification passed."),
		"escalated":          boolProp("Whether this attempt was escalated."),
		"escalation_reason":  strProp("Brief reason for escalation."),
	})
}

func strArrayProp(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": desc,
		"items":       map[string]any{"type": "string"},
	}
}

func refsArrayProp(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": desc,
		"items": objSchema(map[string]any{
			"to":            strProp("Target task key (or @tmp_id in batch/split)."),
			"relation_type": strProp("Reference type (default 'related').", relEnums...),
			"note":          strProp("Optional note describing the link."),
		}, "to"),
	}
}

func projectProp() map[string]any {
	return strProp("Project key; optional if cwd resolves it.")
}

func cwdProp() map[string]any {
	return strProp("Workspace path, to detect the project.")
}

func allProjectsProp() map[string]any {
	return boolProp("Query across all non-archived projects.")
}

func nonNilTasks(tasks []model.Task) []model.Task {
	if tasks == nil {
		return []model.Task{}
	}
	return tasks
}

var (
	kindEnums            = []string{"task", "decision", "question", "bug", "chore", "epic"}
	statusEnums          = []string{"todo", "in_progress", "blocked", "done", "cancelled"}
	statusFilterEnums    = append(slices.Clone(statusEnums), string(model.StatusFilterInReview))
	ownerEnums           = []string{"agent", "user"}
	diffEnums            = []string{"trivial", "easy", "medium", "hard", "expert"}
	diffFilterEnums      = []string{"trivial", "easy", "medium", "hard", "expert", "none"}
	fileScopeEnums       = []string{"off", "warn", "strict"}
	fileScopeUpdateEnums = []string{"off", "warn", "strict", "none"}
	relEnums             = []string{"related", "see_also", "supersedes", "informed_by", "duplicates", "discovered_from"}
)
