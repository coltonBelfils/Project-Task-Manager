package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// DispatchBackend exposes the shared dispatch orchestrator to MCP without importing
// internal/dispatch or internal/orchstore (see internal/imports_test.go).
type DispatchBackend interface {
	Info(ctx context.Context, project, callerAgent string, filter model.DispatchInfoFilter) (model.DispatchInfo, error)
	Preview(ctx context.Context, callerAgent, project, task string, target model.DispatchTarget, readOnly bool) (model.DispatchPlanView, error)
	Start(ctx context.Context, callerAgent, project string, tasks []string, target model.DispatchTarget, parentBranch string, readOnly bool) (model.DispatchStartResult, error)
	Runs(ctx context.Context, project, task string, runID int64, activeOnly bool, limit int) ([]model.DispatchRun, error)
	Cancel(ctx context.Context, callerAgent string, runID int64, reason string) (model.DispatchRun, error)
	Retry(ctx context.Context, callerAgent string, runID int64, target model.DispatchTarget) (model.DispatchRun, error)
	Redirect(ctx context.Context, callerAgent string, runID int64, target model.DispatchTarget, reason string) (model.DispatchRun, error)
}

func (c *toolCatalog) addDispatchTool() {
	def := Tool{
		Name:        "ptm_dispatch",
		Description: "Spawn agents on leaf tasks via the shared dispatch engine. info (default: models, limits, headroom); plan (route preview); run (start leaf task(s)); runs (list/show); cancel/retry/redirect (runs you spawned). No scripts, no recursion; E4+ asks the user.",
		InputSchema: objSchema(map[string]any{
			"action":           strProp("Default info.", "info", "plan", "run", "runs", "cancel", "retry", "redirect"),
			"task":             strProp("Task key."),
			"tasks":            strArrayProp("run: leaf task keys (max 20)."),
			"run_id":           intProp("Run ID.", intPtr(1), nil),
			"band":             intProp("Route in band 1-9.", intPtr(1), intPtr(9)),
			"provider":         strProp("With model."),
			"model":            strProp("With provider."),
			"effort":           strProp("With model.", model.EffortLow, model.EffortMedium, model.EffortHigh, model.EffortXHigh, model.EffortMax),
			"parent_branch":    strProp("Branch to verify or merge into."),
			"read_only":        boolProp("Verify without edits or merge."),
			"runnable_only":    boolProp("info: omit unavailable models."),
			"max_expense_tier": intProp("info: max tier 0-5.", intPtr(0), intPtr(5)),
			"active":           boolProp("runs: active only."),
			"limit":            intProp("runs: max rows (default 20).", intPtr(1), intPtr(100)),
			"reason":           strProp("cancel, redirect: note."),
			"project":          projectProp(),
			"cwd":              cwdProp(),
		}),
		Annotations: writeHints(false),
	}
	c.add(def, (*Server).handleDispatch)
}

type dispatchActionInput struct {
	Action         string   `json:"action"`
	Task           string   `json:"task"`
	Tasks          []string `json:"tasks"`
	RunID          int64    `json:"run_id"`
	Band           int      `json:"band"`
	Provider       string   `json:"provider"`
	Model          string   `json:"model"`
	Effort         string   `json:"effort"`
	ParentBranch   string   `json:"parent_branch"`
	ReadOnly       bool     `json:"read_only"`
	RunnableOnly   bool     `json:"runnable_only"`
	MaxExpenseTier *int     `json:"max_expense_tier"`
	Active         bool     `json:"active"`
	Limit          int      `json:"limit"`
	Reason         string   `json:"reason"`
	Project        string   `json:"project"`
	CWD            string   `json:"cwd"`
}

func (in dispatchActionInput) target() (model.DispatchTarget, error) {
	t := model.DispatchTarget{
		Band:     in.Band,
		Provider: strings.TrimSpace(in.Provider),
		Model:    strings.TrimSpace(in.Model),
		Effort:   strings.ToLower(strings.TrimSpace(in.Effort)),
	}
	if (t.Provider == "") != (t.Model == "") {
		return t, model.NewAppError(model.ErrCodeValidation, "provider and model must be passed together", "")
	}
	return t, nil
}

func (s *Server) handleDispatch(ctx context.Context, raw json.RawMessage) (any, error) {
	if s.opts.Dispatch == nil {
		return nil, model.NewAppError(model.ErrCodeValidation, "dispatch requires the hosted ptm server",
			"Connect to the hosted ptm server's /mcp endpoint and try again.")
	}
	var in dispatchActionInput
	if err := decodeArgs(raw, &in); err != nil {
		return nil, err
	}
	me := store.AgentFrom(ctx)
	switch in.Action {
	case "", "info":
		project, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
		if err != nil {
			return nil, err
		}
		return s.opts.Dispatch.Info(ctx, project, me, model.DispatchInfoFilter{
			Band:           in.Band,
			Provider:       strings.TrimSpace(in.Provider),
			RunnableOnly:   in.RunnableOnly,
			MaxExpenseTier: in.MaxExpenseTier,
		})
	case "plan":
		project, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
		if err != nil {
			return nil, err
		}
		task := strings.TrimSpace(in.Task)
		if task == "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "task is required for plan", "")
		}
		tg, err := in.target()
		if err != nil {
			return nil, err
		}
		plan, err := s.opts.Dispatch.Preview(ctx, me, project, task, tg, in.ReadOnly)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"plan": plan}
		if d, err := s.store.GetTask(ctx, project, task); err == nil {
			blocked := make([]string, 0, len(d.BlockingDeps))
			for _, dep := range d.BlockingDeps {
				blocked = append(blocked, dep.Key)
			}
			out["task"] = map[string]any{
				"key":             d.Key,
				"title":           d.Title,
				"status":          d.Status,
				"difficulty":      d.Difficulty,
				"worker_ready":    model.WorkerReady(d.Task),
				"readiness_gaps":  model.ReadinessGaps(d.Task),
				"effective_state": d.EffectiveState,
				"blocked_by":      blocked,
			}
		}
		return out, nil
	case "run":
		if me == "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "agent is required for run",
				`Join the project team with ptm_team {action: "join"} and pass your agent name.`)
		}
		project, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
		if err != nil {
			return nil, err
		}
		var tasks []string
		if t := strings.TrimSpace(in.Task); t != "" {
			tasks = append(tasks, t)
		}
		for _, t := range in.Tasks {
			if t = strings.TrimSpace(t); t != "" {
				tasks = append(tasks, t)
			}
		}
		if len(tasks) == 0 {
			return nil, model.NewAppError(model.ErrCodeValidation, "task or tasks is required for run", "")
		}
		if len(tasks) > 20 {
			return nil, model.NewAppError(model.ErrCodeValidation, "at most 20 tasks at once", "")
		}
		tg, err := in.target()
		if err != nil {
			return nil, err
		}
		return s.opts.Dispatch.Start(ctx, me, project, tasks, tg, strings.TrimSpace(in.ParentBranch), in.ReadOnly)
	case "runs":
		project := s.resolveProjectOptional(ctx, in.Project, in.CWD)
		if in.RunID == 0 && project == "" {
			var err error
			if project, err = s.resolveProjectRequired(ctx, in.Project, in.CWD); err != nil {
				return nil, err
			}
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		runs, err := s.opts.Dispatch.Runs(ctx, project, strings.TrimSpace(in.Task), in.RunID, in.Active, limit)
		if err != nil {
			return nil, err
		}
		summaries := make([]model.DispatchRunSummary, 0, len(runs))
		for _, r := range runs {
			summaries = append(summaries, model.DispatchRunSummary{
				ID:               r.ID,
				TaskKey:          r.TaskKey,
				State:            r.State,
				Phase:            r.Phase,
				Provider:         r.Provider,
				Model:            r.Model,
				Effort:           r.Effort,
				Band:             r.Band,
				Machine:          r.Machine,
				AgentName:        r.AgentName,
				RequestedByAgent: r.RequestedByAgent,
				OwnedByYou:       me != "" && strings.EqualFold(r.RequestedByAgent, me),
				ReadOnly:         r.Meta.ReadOnly,
				ApprovalTaskKey:  r.ApprovalTaskKey,
				ReviewTaskKey:    r.ReviewTaskKey,
				StatusNote:       r.StatusNote,
				Summary:          r.Summary,
				CreatedAt:        r.CreatedAt,
				UpdatedAt:        r.UpdatedAt,
			})
		}
		return map[string]any{"runs": summaries, "count": len(summaries)}, nil
	case "cancel", "retry", "redirect":
		if me == "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "agent is required for "+in.Action,
				`Join the project team with ptm_team {action: "join"} and pass your agent name.`)
		}
		if in.RunID <= 0 {
			return nil, model.NewAppError(model.ErrCodeValidation, "run_id is required for "+in.Action, "")
		}
		switch in.Action {
		case "cancel":
			return s.opts.Dispatch.Cancel(ctx, me, in.RunID, in.Reason)
		case "retry":
			tg, err := in.target()
			if err != nil {
				return nil, err
			}
			return s.opts.Dispatch.Retry(ctx, me, in.RunID, tg)
		default:
			tg, err := in.target()
			if err != nil {
				return nil, err
			}
			return s.opts.Dispatch.Redirect(ctx, me, in.RunID, tg, in.Reason)
		}
	default:
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown action %q", in.Action),
			"Use info, plan, run, runs, cancel, retry or redirect.")
	}
}
