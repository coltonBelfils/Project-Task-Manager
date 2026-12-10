package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"ptm/internal/model"
	"ptm/internal/store"
)

// Worker mode (PTM-255): one connection, one leaf task, two tools. It narrows what a small
// model sees; it is not a security boundary, since the same token opens the full server.
const workerInstructions = "You are working on one task. Call ptm_task to read it, do it, then call ptm_finish once and stop."

// workerEvidenceBytes caps the failure output ptm_finish keeps.
const workerEvidenceBytes = 4096

func (s *Server) registerWorkerTools() {
	s.registerTool(Tool{
		Name:        "ptm_task",
		Description: "Claim your task and read it.",
		InputSchema: objSchema(nil),
	}, s.workerTask)
	finish := objSchema(map[string]any{
		"outcome":   strProp("done, or escalate if you cannot complete the task.", "done", "escalate"),
		"report":    strProp("What you changed and how you checked it, or why you cannot."),
		"file_refs": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Files you changed."},
		"evidence":  strProp("escalate: the failing command and its output."),
	}, "outcome", "report")
	s.registerTool(Tool{Name: "ptm_finish", Description: "End your work on the task.", InputSchema: finish}, s.workerFinish)
}

// workerTaskDetail loads the connection's task; an unknown key is an error.
func (s *Server) workerTaskDetail(ctx context.Context) (model.TaskDetail, error) {
	return s.store.GetTask(ctx, "", s.opts.WorkerTask)
}

// workerContext reports the worker's agent as busy, joining it to the task's project the
// first time, and ties the call to it.
func (s *Server) workerContext(ctx context.Context, project string) (context.Context, string, error) {
	a, err := s.store.ReportAgent(ctx, model.TeamEvent{Agent: s.opts.WorkerAgent, State: model.AgentBusy})
	var appErr *model.AppError
	if errors.As(err, &appErr) && appErr.Code == model.ErrCodeNotFound {
		a, err = s.store.JoinTeam(ctx, model.JoinRequest{Project: project, Name: s.opts.WorkerAgent})
	}
	if err != nil {
		return ctx, "", err
	}
	return store.WithAgent(ctx, a.Name), a.Name, nil
}

func holdsTask(t model.Task, agent string) bool {
	return t.Status == model.StatusInProgress && strings.EqualFold(t.ClaimedBy, agent)
}

func (s *Server) workerTask(ctx context.Context, _ json.RawMessage) (any, error) {
	d, err := s.workerTaskDetail(ctx)
	if err != nil {
		return nil, err
	}
	ctx, agent, err := s.workerContext(ctx, d.Task.ProjectKey)
	if err != nil {
		return nil, err
	}
	t := d.Task
	if !holdsTask(t, agent) {
		if _, err := s.store.StartTask(ctx, t.ProjectKey, t.Key, false, s.opts.ActorRole, agent); err != nil {
			return nil, err
		}
	}
	dossier, err := s.store.GetContext(ctx, t.ProjectKey, t.Key)
	if err != nil {
		return nil, err
	}
	return textReply(WorkerPacket(dossier)), nil
}

func (s *Server) workerFinish(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Outcome  string   `json:"outcome"`
		Report   string   `json:"report"`
		FileRefs []string `json:"file_refs"`
		Evidence string   `json:"evidence"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid arguments: %v", err), "")
	}
	in.Report = strings.TrimSpace(in.Report)
	if (in.Outcome != "done" && in.Outcome != "escalate") || in.Report == "" {
		return nil, model.NewAppError(model.ErrCodeValidation, `ptm_finish needs outcome "done" or "escalate" and a report`, "")
	}
	d, err := s.workerTaskDetail(ctx)
	if err != nil {
		return nil, err
	}
	ctx, agent, err := s.workerContext(ctx, d.Task.ProjectKey)
	if err != nil {
		return nil, err
	}
	t := d.Task
	if !holdsTask(t, agent) {
		return nil, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s is not yours to finish (status: %s)", t.Key, t.Status),
			"Call ptm_task first; if it refuses, stop.")
	}
	runs, err := s.store.ListDispatchRuns(ctx, store.DispatchRunFilter{ProjectKey: t.ProjectKey, TaskKey: t.Key, ActiveOnly: true, Limit: 1})
	if err != nil {
		return nil, err
	}
	dispatched := len(runs) > 0
	comment := func(body string) error {
		_, err := s.store.AddComment(ctx, t.ProjectKey, t.Key, body, s.opts.ActorRole, agent)
		return err
	}
	reply := map[string]any{"ok": true, "task": t.Key, "next": "Stop now."}

	switch {
	case in.Outcome == "done" && !dispatched:
		args := map[string]any{"project": t.ProjectKey, "task": t.Key, "resolution": in.Report}
		if len(in.FileRefs) > 0 {
			args["file_refs"] = in.FileRefs
		}
		b, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		// The full server's ptm_done, so completion has one implementation.
		full := NewServer(s.store, Options{ActorRole: s.opts.ActorRole, ActorName: agent})
		if _, err := full.tools["ptm_done"].handler(ctx, b); err != nil {
			return nil, err
		}
	case in.Outcome == "done":
		body := "[worker done] " + in.Report
		if len(in.FileRefs) > 0 {
			body += "\nFiles: " + strings.Join(in.FileRefs, ", ")
		}
		if err := comment(body); err != nil {
			return nil, err
		}
		reply["next"] = "The harness will verify and complete the task. Stop now."
	default:
		body := "[worker escalate] " + in.Report
		if in.Evidence != "" {
			// Redact before clipping, so a cut cannot leave half a credential unmatched.
			evidence := store.Redact(in.Evidence)
			if len(evidence) > workerEvidenceBytes {
				evidence = strings.ToValidUTF8(evidence[:workerEvidenceBytes], "")
			}
			body += "\n\n" + evidence
		}
		if err := comment(body); err != nil {
			return nil, err
		}
		escalated := true
		if _, err := s.store.RecordTaskTelemetry(ctx, t.ProjectKey, t.Key, model.TelemetryInput{Escalated: &escalated, EscalationReason: in.Report}); err != nil {
			return nil, err
		}
		// A dispatched run keeps its claim: the orchestrator decides the next move.
		if !dispatched {
			if _, err := s.store.ReleaseTask(ctx, t.ProjectKey, t.Key, in.Report, s.opts.ActorRole, agent); err != nil {
				return nil, err
			}
		}
	}
	return reply, nil
}

// handleWorkerMethod answers the methods whose worker-mode reply differs from the full
// server's; ok is false for the rest.
func (s *Server) handleWorkerMethod(ctx context.Context, method string, id json.RawMessage) (resp *jsonRPCResponse, ok bool) {
	result := func(key string) *jsonRPCResponse {
		return &jsonRPCResponse{JSONRPC: jsonRPCVersion, ID: id, Result: map[string]any{key: []any{}}}
	}
	switch {
	case method == "initialize" || method == "tools/list":
		if _, err := s.workerTaskDetail(ctx); err != nil {
			return errorResponse(id, codeInvalidParams, fmt.Sprintf("worker task %q: %v", s.opts.WorkerTask, err), nil), true
		}
		return nil, false
	case method == "resources/list":
		return result("resources"), true
	case method == "resources/templates/list":
		return result("resourceTemplates"), true
	case method == "prompts/list":
		return result("prompts"), true
	case strings.HasPrefix(method, "resources/") || strings.HasPrefix(method, "prompts/"):
		return errorResponse(id, codeMethodNotFound, "not available in worker mode", nil), true
	}
	return nil, false
}
