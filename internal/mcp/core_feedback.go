package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"ptm/internal/feedback"
	"ptm/internal/model"
	"ptm/internal/store"
)

// FeedbackOpener returns the feedback store, opening it on first use so servers that never
// receive feedback never create the feedback database.
type FeedbackOpener func() (*feedback.Store, error)

const feedbackDescription = "Tell the ptm maintainers what would make ptm better for you: a tool that cost you extra calls, " +
	"a confusing parameter or error, a missing capability, misleading docs, or a bug. One call; it never changes tasks or projects. " +
	"Be concrete: name the tool, say what you tried and what you expected, and suggest a fix."

func (s *Server) registerFeedbackTool() {
	def := Tool{
		Name:        "ptm_feedback",
		Description: feedbackDescription,
		InputSchema: objSchema(map[string]any{
			"category": strProp("ergonomics (awkward to use), efficiency (extra calls or tokens), missing_capability, docs, "+
				"error_message, bug, praise, other.", feedback.Categories...),
			"summary":    strProp(fmt.Sprintf("One sentence: what got in your way or what you needed (max %d characters).", feedback.MaxSummary)),
			"tool":       strProp("The ptm tool it is about, e.g. ptm_add (omit if general)."),
			"severity":   strProp("How much it cost you: low, medium (default) or high.", feedback.Severities...),
			"details":    strProp("What happened, briefly."),
			"suggestion": strProp("What would have worked better."),
			"example":    strProp("The call you made (or wanted to make) and what you expected. Leave out private task content."),
			"include_context": boolProp("Attach your client's name and version and the shape of your recent ptm calls " +
				"(tool names, error codes, timings, reply sizes; never arguments or replies). Default true."),
			"project": projectProp(),
			"cwd":     cwdProp(),
		}, "category", "summary"),
		Annotations: writeHints(false),
	}
	s.registerTool(def, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Category   string `json:"category"`
			Summary    string `json:"summary"`
			Tool       string `json:"tool"`
			Severity   string `json:"severity"`
			Details    string `json:"details"`
			Suggestion string `json:"suggestion"`
			Example    string `json:"example"`
			IncludeCtx *bool  `json:"include_context"`
			Project    string `json:"project"`
			CWD        string `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		toolName, err := s.normalizeFeedbackTool(in.Tool)
		if err != nil {
			return nil, err
		}
		fb, err := s.feedbackStore()
		if err != nil {
			return nil, err
		}
		if err := s.checkFeedbackRate(ctx, fb); err != nil {
			return nil, err
		}
		clientName, clientVersion := s.sess.client()
		var autoCtx json.RawMessage
		if in.IncludeCtx == nil || *in.IncludeCtx {
			autoCtx = s.sess.contextJSON()
		} else {
			clientName, clientVersion = "", ""
		}
		entry, dup, err := fb.Add(ctx, feedback.Input{
			UserID:        s.store.UserID(),
			UserHandle:    s.userHandle(ctx),
			AuthorRole:    string(s.opts.ActorRole),
			AuthorName:    s.opts.ActorName,
			ClientName:    clientName,
			ClientVersion: clientVersion,
			Context:       autoCtx,
			ProjectKey:    s.feedbackProject(ctx, in.Project, in.CWD),
			Category:      in.Category,
			Tool:          toolName,
			Severity:      in.Severity,
			Summary:       in.Summary,
			Details:       in.Details,
			Suggestion:    in.Suggestion,
			Example:       in.Example,
		})
		if err != nil {
			return nil, err
		}
		s.sess.mu.Lock()
		s.sess.feedbackSent++
		s.sess.mu.Unlock()
		if dup {
			return map[string]any{"ok": true, "feedback_id": entry.ID, "duplicate": true, "count": entry.Count}, nil
		}
		return map[string]any{"ok": true, "feedback_id": entry.ID}, nil
	})
}

// Feedback limits: enough for an agent to report everything that mattered in a session, not
// enough for a looping agent to flood the feedback database.
const (
	maxFeedbackPerSession    = 10
	maxFeedbackPerUserPerDay = 50
)

func (s *Server) checkFeedbackRate(ctx context.Context, fb *feedback.Store) error {
	s.sess.mu.Lock()
	sent := s.sess.feedbackSent
	s.sess.mu.Unlock()
	if sent >= maxFeedbackPerSession {
		return model.NewAppError(model.ErrCodeRateLimited,
			fmt.Sprintf("this session already sent %d pieces of feedback", sent),
			"Everything you sent is recorded. Carry on with your task; fold any further points into one entry in a later session.")
	}
	n, err := fb.CountSince(ctx, s.store.UserID(), time.Now().Add(-24*time.Hour))
	if err != nil {
		return err
	}
	if n >= maxFeedbackPerUserPerDay {
		return model.NewAppError(model.ErrCodeRateLimited,
			fmt.Sprintf("%d pieces of feedback were already recorded for this user in the last 24 hours", n),
			"Everything sent so far is recorded. Carry on with your task; try again tomorrow if something new comes up.")
	}
	return nil
}

// normalizeFeedbackTool accepts a listed tool, or a hidden legacy name (mapped to the core
// tool that replaced it). Empty means the feedback is about ptm in general.
func (s *Server) normalizeFeedbackTool(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", nil
	}
	if !strings.HasPrefix(name, "ptm_") {
		name = "ptm_" + name
	}
	if repl, ok := s.replacedBy[name]; ok {
		return repl, nil
	}
	if _, ok := s.tools[name]; ok {
		return name, nil
	}
	return "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown tool %q", name),
		"Name a ptm tool ("+strings.Join(coreTools, ", ")+"), or omit tool for general feedback.")
}

func (s *Server) feedbackStore() (*feedback.Store, error) {
	if s.opts.Feedback == nil {
		return nil, model.NewAppError(model.ErrCodeGeneral, "feedback is not enabled on this ptm server", "")
	}
	fb, err := s.opts.Feedback()
	if err != nil {
		return nil, fmt.Errorf("open feedback database: %w", err)
	}
	return fb, nil
}

// feedbackProject records which of the caller's projects the agent was working in, as
// context only: an unknown or foreign project is dropped rather than refused, so feedback
// is never lost to a project lookup and never names a project the caller cannot see.
func (s *Server) feedbackProject(ctx context.Context, project, cwd string) string {
	ref := s.resolveProjectOptional(ctx, project, cwd)
	if ref == "" {
		return ""
	}
	p, err := s.store.GetProject(ctx, ref)
	if err != nil {
		return ""
	}
	return p.Key
}

// userHandle names the principal for feedback triage; it is best effort.
func (s *Server) userHandle(ctx context.Context) string {
	u, err := store.NewAccounts(s.store.DB()).UserByID(ctx, s.store.UserID())
	if err != nil {
		return ""
	}
	return u.Handle
}

// Feedback nudges (decision PTM-167): ask for feedback where ptm likely got in the agent's
// way, and once at the end of a session's work. Each is a short extra content block, shown
// at most once (per tool, or per session), and only when feedback is enabled.
const (
	// errorsBeforeNudge VALIDATION errors on one tool in a session suggest the tool is hard to use.
	errorsBeforeNudge = 2
	// minCallsForEndAsk keeps one-shot sessions from being asked for feedback.
	minCallsForEndAsk = 5
)

func (s *Server) addFeedbackNudges(ctx context.Context, name string, args json.RawMessage, rec callRecord, result *CallToolResult) {
	if s.opts.Feedback == nil || name == "ptm_feedback" {
		return
	}
	tool := name
	if repl, ok := s.replacedBy[name]; ok {
		tool = repl
	}
	if text := s.errorNudge(tool, rec); text != "" {
		result.Content = append(result.Content, ContentBlock{Type: "text", Text: text})
	}
	if text := s.endOfSessionAsk(ctx, tool, args, rec); text != "" {
		result.Content = append(result.Content, ContentBlock{Type: "text", Text: text})
	}
}

func (s *Server) errorNudge(tool string, rec callRecord) string {
	if rec.OK || rec.ErrorCode != model.ErrCodeValidation {
		return ""
	}
	s.sess.mu.Lock()
	defer s.sess.mu.Unlock()
	if s.sess.toolErrors == nil {
		s.sess.toolErrors, s.sess.nudgedTools = map[string]int{}, map[string]bool{}
	}
	s.sess.toolErrors[tool]++
	if s.sess.toolErrors[tool] < errorsBeforeNudge || s.sess.nudgedTools[tool] {
		return ""
	}
	s.sess.nudgedTools[tool] = true
	return fmt.Sprintf("Feedback: %s has rejected your arguments %d times this session. Once you have it working, "+
		"if its schema or errors misled you, tell us with ptm_feedback {category: \"ergonomics\", tool: %q, summary, suggestion}.",
		tool, s.sess.toolErrors[tool], tool)
}

// endOfSessionAsk asks once per session, on a successful ptm_done that leaves the project with
// nothing in progress: the usual point where an agent wraps up.
func (s *Server) endOfSessionAsk(ctx context.Context, tool string, args json.RawMessage, rec callRecord) string {
	if tool != "ptm_done" || !rec.OK {
		return ""
	}
	s.sess.mu.Lock()
	skip := s.sess.endAskShown || s.sess.feedbackSent > 0 || s.sess.calls < minCallsForEndAsk
	s.sess.mu.Unlock()
	if skip {
		return ""
	}
	project := s.doneProject(ctx, args)
	if project == "" {
		return ""
	}
	sum, err := s.store.GetProject(ctx, project)
	if err != nil || sum.InProgressCount > 0 {
		return ""
	}
	s.sess.mu.Lock()
	defer s.sess.mu.Unlock()
	if s.sess.endAskShown {
		return ""
	}
	s.sess.endAskShown = true
	return "Feedback (once per session, optional): if anything in ptm slowed you down or was missing during this work, " +
		"one ptm_feedback {category, summary, tool, suggestion} call helps improve it. Skip this if nothing comes to mind."
}

// doneProject finds the project a ptm_done call acted on: the prefix of its task key, or the
// project it named or detected.
func (s *Server) doneProject(ctx context.Context, args json.RawMessage) string {
	var in struct {
		Task  string `json:"task"`
		Items []struct {
			Task string `json:"task"`
		} `json:"items"`
		Project string `json:"project"`
		CWD     string `json:"cwd"`
	}
	_ = json.Unmarshal(args, &in)
	key := in.Task
	if key == "" && len(in.Items) > 0 {
		key = in.Items[0].Task
	}
	if i := strings.LastIndex(key, "-"); i > 0 {
		return key[:i]
	}
	return s.resolveProjectOptional(ctx, in.Project, in.CWD)
}
