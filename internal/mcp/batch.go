package mcp

import (
	"context"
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
		"file_refs":         strArrayProp("Replaces the task's file references: where the code landed."),
		"telemetry":         telemetryProp(),
	}, "task")
}

// completeOne applies optional file_refs and completes a task as the agent named actor; it must run inside RunInTx when
// file_refs or telemetry is set so all steps commit together.
func (s *Server) completeOne(ctx context.Context, projKey string, in completeArgs, actor string) (model.CompleteResult, error) {
	if in.FileRefs != nil {
		if _, err := s.store.UpdateTask(ctx, projKey, in.Task, store.UpdateTaskInput{
			FileRefs:  in.FileRefs,
			ActorRole: s.opts.ActorRole,
			ActorName: actor,
		}); err != nil {
			return model.CompleteResult{}, err
		}
	}
	res, err := s.store.CompleteTask(ctx, projKey, in.Task, in.Resolution, in.ByUser, in.CompleteChildren, in.AckStale, s.opts.ActorRole, actor)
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
