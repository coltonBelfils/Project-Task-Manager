package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// updateArgs are the per-task fields accepted by ptm_update and each ptm_batch_update item.
type updateArgs struct {
	Task               string                 `json:"task"`
	Title              *string                `json:"title"`
	Description        *string                `json:"description"`
	AcceptanceCriteria *string                `json:"acceptance_criteria"`
	Kind               *string                `json:"kind"`
	OwnerRole          *string                `json:"owner_role"`
	Priority           *int                   `json:"priority"`
	Difficulty         *string                `json:"difficulty"`
	FileRefs           *[]string              `json:"file_refs"`
	VerifyCmds         *[]string              `json:"verify_cmds"`
	FileScopePolicy    *string                `json:"file_scope_policy"`
	Tags               *[]string              `json:"tags"`
	Refs               []store.InlineRefInput `json:"refs"`
	Resolution         *string                `json:"resolution"`
	ClearUpdate        bool                   `json:"clear_update"`
	ExpectedVersion    *int64                 `json:"expected_version"`
	ReviewAfter        *string                `json:"review_after"`
	Telemetry          *model.TelemetryInput  `json:"telemetry"`
}

func (a updateArgs) hasTaskFieldEdits() bool {
	return a.Title != nil || a.Description != nil || a.AcceptanceCriteria != nil || a.Kind != nil ||
		a.OwnerRole != nil || a.Priority != nil || a.Difficulty != nil || a.FileRefs != nil ||
		a.VerifyCmds != nil || a.FileScopePolicy != nil || a.Tags != nil ||
		len(a.Refs) > 0 || a.Resolution != nil || a.ClearUpdate || a.ExpectedVersion != nil ||
		a.ReviewAfter != nil
}

func (s *Server) updateInput(in updateArgs) (store.UpdateTaskInput, error) {
	upd := store.UpdateTaskInput{
		Title:              in.Title,
		Description:        in.Description,
		AcceptanceCriteria: in.AcceptanceCriteria,
		FileRefs:           in.FileRefs,
		VerifyCmds:         in.VerifyCmds,
		Tags:               in.Tags,
		Refs:               in.Refs,
		Resolution:         in.Resolution,
		ClearUpdate:        in.ClearUpdate,
		ExpectedVersion:    in.ExpectedVersion,
		ReviewAfter:        in.ReviewAfter,
		ActorRole:          s.opts.ActorRole,
		ActorName:          s.opts.ActorName,
	}
	if in.Kind != nil {
		k := model.Kind(*in.Kind)
		upd.Kind = &k
	}
	if in.OwnerRole != nil {
		o := model.OwnerRole(*in.OwnerRole)
		upd.OwnerRole = &o
	}
	if in.Priority != nil {
		p := model.Priority(*in.Priority)
		upd.Priority = &p
	}
	if in.Difficulty != nil {
		d, err := model.NormalizeDifficulty(*in.Difficulty)
		if err != nil {
			return upd, err
		}
		upd.Difficulty = &d
	}
	if in.FileScopePolicy != nil {
		p, err := model.NormalizeFileScopePolicy(*in.FileScopePolicy)
		if err != nil {
			return upd, err
		}
		upd.FileScopePolicy = &p
	}
	return upd, nil
}

// itemError prefixes a batch item's error with its position and task so the agent can fix
// that one item and resend the batch.
func itemError(i int, task string, err error) error {
	appErr := toAppError(err)
	return model.NewAppError(appErr.Code,
		fmt.Sprintf("item %d (%s): %s; nothing in the batch was applied", i, task, appErr.Message),
		appErr.Hint)
}

func updateItemSchema() map[string]any {
	return objSchema(map[string]any{
		"task":                strProp("Task key."),
		"title":               strProp("New task title."),
		"description":         strProp("New description."),
		"acceptance_criteria": strProp("New acceptance criteria."),
		"kind":                strProp("New task kind.", kindEnums...),
		"owner_role":          strProp("New owner role.", ownerEnums...),
		"priority":            intProp("New priority (0-3).", intPtr(0), intPtr(3)),
		"difficulty":          strProp("New difficulty ('none' clears difficulty).", diffFilterEnums...),
		"file_refs":           strArrayProp("Replace file references."),
		"verify_cmds":         strArrayProp("Replace executable verify commands ([] clears)."),
		"file_scope_policy":   strProp("Diff-scope policy against file_refs ('none' clears).", fileScopeUpdateEnums...),
		"tags":                strArrayProp("Replace tags."),
		"refs":                refsArrayProp("Non-blocking references to add or upsert."),
		"resolution":          strProp("Update resolution text."),
		"clear_update":        boolProp("Clear the needs_update flag."),
		"expected_version":    intProp("Optimistic concurrency version check.", intPtr(1), nil),
		"review_after":        strProp("Review date (YYYY-MM-DD) for a blocked task; empty string clears it."),
		"telemetry":           telemetryProp(),
	}, "task")
}

// completeArgs are the per-task fields for ptm_done and each ptm_batch_done item.
type completeArgs struct {
	Task             string                `json:"task"`
	Resolution       string                `json:"resolution"`
	ByUser           bool                  `json:"by_user"`
	CompleteChildren bool                  `json:"complete_children"`
	AckStale         bool                  `json:"ack_stale"`
	FileRefs         *[]string             `json:"file_refs"`
	Telemetry        *model.TelemetryInput `json:"telemetry"`
}

func doneItemSchema() map[string]any {
	return objSchema(map[string]any{
		"task":              strProp("Task key to complete."),
		"resolution":        strProp("Summary of implementation, outcome, or decision."),
		"by_user":           boolProp("Completion was provided by the human user (for for:user tasks)."),
		"complete_children": boolProp("Also mark all open descendant subtasks done."),
		"ack_stale":         boolProp("Allow completing even if marked needs_update."),
		"file_refs":         strArrayProp("Replace the task's file references before completing (e.g. where the code actually landed)."),
		"telemetry":         telemetryProp(),
	}, "task")
}

// completeOne applies optional file_refs and completes a task; it must run inside RunInTx when
// file_refs or telemetry is set so all steps commit together.
func (s *Server) completeOne(ctx context.Context, projKey string, in completeArgs) (model.CompleteResult, error) {
	if err := s.refuseDispatched(ctx, projKey, in.Task, in.CompleteChildren); err != nil {
		return model.CompleteResult{}, err
	}
	if in.FileRefs != nil {
		if _, err := s.store.UpdateTask(ctx, projKey, in.Task, store.UpdateTaskInput{
			FileRefs:  in.FileRefs,
			ActorRole: s.opts.ActorRole,
			ActorName: s.opts.ActorName,
		}); err != nil {
			return model.CompleteResult{}, err
		}
	}
	res, err := s.store.CompleteTask(ctx, projKey, in.Task, in.Resolution, in.ByUser, in.CompleteChildren, in.AckStale, s.opts.ActorRole, s.opts.ActorName)
	if err != nil {
		return model.CompleteResult{}, err
	}
	if in.Telemetry != nil {
		if _, err := s.store.RecordTaskTelemetry(ctx, projKey, res.Task.Key, *in.Telemetry); err != nil {
			return model.CompleteResult{}, err
		}
	}
	return res, nil
}

func missingRefsWarning(key string, missing []string) []string {
	if len(missing) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("%s lists file refs that do not exist in the project folder: %s. Pass file_refs to record where the work actually landed.", key, strings.Join(missing, ", "))}
}

func (s *Server) registerBatchTools() {
	s.registerTool(Tool{
		Name:        "ptm_why_blocked",
		Description: "Explain why a task is blocked: own dependencies, dependencies and external blocks inherited from ancestors (a dependency on a parent means everything under it), and the root blockers at the bottom of each chain with the path to them.",
		InputSchema: objSchema(map[string]any{
			"task":    strProp("Task key (e.g. LOW-42) or bare number when project/cwd is active."),
			"project": projectProp(),
			"cwd":     cwdProp(),
		}, "task"),
		Annotations: roHints(),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Task    string `json:"task"`
			Project string `json:"project"`
			CWD     string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return s.store.WhyBlocked(ctx, s.resolveProjectOptional(ctx, in.Project, in.CWD), in.Task)
	})

	s.registerTool(Tool{
		Name:        "ptm_batch_done",
		Description: "Complete several tasks in one atomic call (same guardrails as ptm_done; items apply in order, so a dependency listed before its dependent unblocks it). If any item fails, nothing is applied and the error names the item.",
		InputSchema: objSchema(map[string]any{
			"items": map[string]any{
				"type":        "array",
				"description": "Tasks to complete, in order.",
				"items":       doneItemSchema(),
				"minItems":    1,
			},
			"project": projectProp(),
			"cwd":     cwdProp(),
			"verbose": verboseProp(),
		}, "items"),
		Annotations: writeHints(false),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Items   []completeArgs `json:"items"`
			Project string         `json:"project"`
			CWD     string         `json:"cwd"`
			Verbose bool           `json:"verbose"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		if len(in.Items) == 0 {
			return nil, model.NewAppError(model.ErrCodeValidation, "items is empty", "Pass at least one {task, resolution} item.")
		}
		projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
		ctx, rec := store.WithEffects(ctx)
		var results []model.CompleteResult
		err := s.store.RunInTx(ctx, func(ctx context.Context) error {
			for i, item := range in.Items {
				res, err := s.completeOne(ctx, projKey, item)
				if err != nil {
					return itemError(i, item.Task, err)
				}
				results = append(results, res)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		// Re-read final states: an early item's state may have changed due to a later one.
		reply := multiWriteReply{Tasks: make([]itemSummary, 0, len(results))}
		var keys []string
		for _, r := range results {
			t := r.Task
			if detail, err := s.store.GetTask(ctx, projKey, r.Task.Key); err == nil {
				t = detail.Task
			}
			keys = append(keys, t.Key)
			reply.Tasks = append(reply.Tasks, itemSummary{taskSummary: summarizeTask(t), MissingFileRefs: r.MissingFileRefs, PossiblyStale: r.PossiblyStale, PossiblyStaleDirs: r.PossiblyStaleDirs, SkippedHubFiles: r.SkippedHubFiles})
			if in.Verbose {
				reply.Full = append(reply.Full, t)
			}
		}
		reply.WriteEffects = rec.Effects(keys...)
		return reply, nil
	})

	s.registerTool(Tool{
		Name:        "ptm_batch_update",
		Description: "Update several tasks in one atomic call (same fields and guardrails as ptm_update). Use it for replanning: retitling, re-describing, re-tagging, re-prioritizing or clearing needs_update across many tasks. If any item fails, nothing is applied and the error names the item.",
		InputSchema: objSchema(map[string]any{
			"items": map[string]any{
				"type":        "array",
				"description": "Per-task changes, applied in order.",
				"items":       updateItemSchema(),
				"minItems":    1,
			},
			"project": projectProp(),
			"cwd":     cwdProp(),
			"verbose": verboseProp(),
		}, "items"),
		Annotations: writeHints(true),
	}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Items   []updateArgs `json:"items"`
			Project string       `json:"project"`
			CWD     string       `json:"cwd"`
			Verbose bool         `json:"verbose"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		if len(in.Items) == 0 {
			return nil, model.NewAppError(model.ErrCodeValidation, "items is empty", "Pass at least one {task, ...changes} item.")
		}
		inputs := make([]store.UpdateTaskInput, len(in.Items))
		for i, item := range in.Items {
			upd, err := s.updateInput(item)
			if err != nil {
				return nil, itemError(i, item.Task, err)
			}
			inputs[i] = upd
		}
		projKey := s.resolveProjectOptional(ctx, in.Project, in.CWD)
		ctx, rec := store.WithEffects(ctx)
		var keys []string
		err := s.store.RunInTx(ctx, func(ctx context.Context) error {
			for i, item := range in.Items {
				var key string
				if item.hasTaskFieldEdits() || item.Telemetry == nil {
					t, err := s.store.UpdateTask(ctx, projKey, item.Task, inputs[i])
					if err != nil {
						return itemError(i, item.Task, err)
					}
					key = t.Key
				} else {
					_, k, err := s.store.ResolveTaskRef(ctx, projKey, item.Task)
					if err != nil {
						return itemError(i, item.Task, err)
					}
					key = k
				}
				if item.Telemetry != nil {
					if _, err := s.store.RecordTaskTelemetry(ctx, projKey, key, *item.Telemetry); err != nil {
						return itemError(i, item.Task, err)
					}
				}
				keys = append(keys, key)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		reply := multiWriteReply{Tasks: make([]itemSummary, 0, len(keys))}
		seen := map[string]bool{}
		for _, k := range keys {
			if seen[k] {
				continue
			}
			seen[k] = true
			detail, err := s.store.GetTask(ctx, projKey, k)
			if err != nil {
				return nil, err
			}
			reply.Tasks = append(reply.Tasks, itemSummary{taskSummary: summarizeTask(detail.Task)})
			if in.Verbose {
				reply.Full = append(reply.Full, detail.Task)
			}
		}
		reply.WriteEffects = rec.Effects(keys...)
		return reply, nil
	})
}
