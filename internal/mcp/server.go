package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"ptm/docs"
	"ptm/internal/httpcore"
	"ptm/internal/landing"
	"ptm/internal/model"
	"ptm/internal/store"
)

const serverInstructions = `ptm is your memory and planning partner across sessions: tasks with dependencies, project notes, and decisions only the user can make. Pass cwd=<workspace path> or project=<KEY> unless the server has a default; verbose: true replies with full tasks.

Every session:
1. ptm_next first. Follow its pinned notes and raise blocking_user decisions early.
2. Log every task the user gives you before you start it, even a quick one: ptm_find, then ptm_add atomic leaf tasks with acceptance_criteria and file_refs, not a placeholder.
3. ptm_start {task}, read its context, work, then ptm_done {task, resolution, file_refs}. Check any possibly_stale tasks it lists.

Need the user? ptm_ask, then ptm_resolve {by_user: true} with their answer. Never answer, cancel or route around a for:user task.
Pass your agent name as agent on every call if you have one. If ptm_next lists a team, read ptm_guide {topic: "team"} before you change code.
Durable facts: ptm_note. Trouble with ptm: ptm_feedback.
Read ptm_guide once per session; topic "setup" (with project) sets up a repository.`

// instructions are the server instructions, with the ptm-link notice when it is due.
func (s *Server) instructions(ctx context.Context) string {
	if s.opts.WorkerTask != "" {
		return workerInstructions
	}
	text := serverInstructions
	if s.opts.FeedbackProject == "" { // then the tool is not listed
		text = strings.Replace(text, " Trouble with ptm: ptm_feedback.", "", 1)
	}
	if n := s.linkNotice(ctx); n != "" {
		text += "\n\n" + n
	}
	return text
}

// Options configures an MCP stdio Server instance.
type Options struct {
	// Logf, if set, receives server-side notes such as calls to hidden deprecated tools,
	// which say whether those aliases can be retired.
	Logf           func(format string, args ...any)
	DefaultProject string
	DefaultCWD     string
	ActorRole      model.OwnerRole
	ActorName      string
	Version        string
	// NoWorkingDirFallback stops project auto-detection from falling back to the server
	// process's working directory, which means nothing to a remote client.
	NoWorkingDirFallback bool
	// FeedbackProject is the key of the project where ptm_feedback becomes tasks to review.
	// Empty turns feedback off: the tool is not listed, and calls fail with a clear error.
	FeedbackProject string
	// ClientAddr is the network address of the caller's computer, if known.
	ClientAddr string
	// LinkState reports whether ptm-link holds a connection to this server from the caller's
	// computer right now, and whether that ptm-link is too old to update itself. nil: unknown.
	LinkState func() (connected, outdated bool)
	// MachineLinked reports whether ptm-link holds an open stream from the named machine. nil: unknown.
	MachineLinked func(machine string) bool
	// GHWaitsChecked reports whether gh_pr/gh_run waits can be checked now: on a hosted server,
	// whether any of the user's machines has ptm-link connected. nil: this server runs gh itself.
	GHWaitsChecked func() bool
	// RunLinkCommand sends a command to the named connected ptm-link machine and waits for
	// its result. nil: programmatic ptm-link commands are unavailable.
	RunLinkCommand func(ctx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error)
	// Lander lands a parent task's integration branch when a ptm_done completes its last
	// child (hierarchical task branches, PTM-533). nil: nothing lands by itself.
	Lander *landing.Lander
	// LinkInstall is the command that installs ptm-link from this server. When set, ptm_next
	// tells agents on a computer that has never run ptm-link how to get it (see addLinkNotice).
	LinkInstall string
	// SeenNotes remembers which notes each agent was already shown in full. nil: NewServer
	// makes one (enough for a long-lived stdio server); an HTTP host shares one across requests.
	SeenNotes *SeenNotes
	// WorkerTask, when set, serves worker mode for that one task: only ptm_task and
	// ptm_finish (see worker.go). WorkerAgent is the worker's agent name; empty derives one
	// from the task key.
	WorkerTask  string
	WorkerAgent string
	// WorkerFinished, when set, hands a dispatched worker's ptm_finish to the dispatch
	// orchestrator, which verifies, merges and completes the task (remote.App). It must return
	// at once. nil: the report is only left as a comment on the task.
	WorkerFinished func(runID int64, rep model.WorkerReport)
	// WorkerTokens mints a worker token (PTM-335) for one of the caller's tasks, for
	// ptm_team {action: "worker_token"}. nil (stdio): worker tokens need the ptm server.
	WorkerTokens func(ctx context.Context, in store.WorkerTokenInput) (model.NewAPIToken, error)
	// ListTokens and RevokeToken list and revoke the caller's API tokens (PTM-496), for
	// ptm_team {action: "tokens"} and {action: "revoke_token", token}. RevokeToken takes a
	// token ID or prefix. nil (stdio): tokens live on the ptm server.
	ListTokens  func(ctx context.Context) ([]model.APIToken, error)
	RevokeToken func(ctx context.Context, ref string) (model.APIToken, error)
	// Dispatch exposes agent-initiated dispatch on the hosted server (ptm_dispatch).
	// nil (stdio or worker tokens): ptm_dispatch is omitted from tools/list.
	Dispatch DispatchBackend
	// PublicURL is the server's base URL as the caller reached it, for the worker MCP URL.
	PublicURL string
}

// Server implements the Model Context Protocol (MCP) JSON-RPC 2.0 server over stdio.
type Server struct {
	store   *store.Store
	opts    Options
	catalog *toolCatalog
	writeMu sync.Mutex
	sess    session
}

// NewServer constructs an MCP Server backed by st and configured with opts.
func NewServer(st *store.Store, opts Options) *Server {
	if !opts.ActorRole.Valid() {
		opts.ActorRole = model.OwnerAgent
	}
	if strings.TrimSpace(opts.Version) == "" {
		opts.Version = "1.0.0"
	}
	if opts.SeenNotes == nil {
		opts.SeenNotes = NewSeenNotes()
	}
	s := &Server{store: st, opts: opts}
	s.opts.WorkerTask = strings.TrimSpace(s.opts.WorkerTask)
	if s.opts.WorkerTask == "" {
		s.catalog = fullCatalog()
		return s
	}
	if strings.TrimSpace(s.opts.WorkerAgent) == "" {
		s.opts.WorkerAgent = "worker-" + strings.ToLower(s.opts.WorkerTask)
	}
	s.opts.FeedbackProject = "" // no feedback nudges or tool in a worker's context
	s.catalog = workerCatalog()
	return s
}

// AllTools returns every callable tool: the listed core tools followed by hidden aliases.
func (s *Server) AllTools() []Tool {
	return slices.Concat(s.catalog.core, s.catalog.hidden)
}

// Serve reads newline-delimited JSON-RPC 2.0 requests from in and writes compact
// single-line JSON-RPC 2.0 responses to out until EOF or ctx cancellation.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	// Read in a goroutine so a cancelled context (SIGTERM/SIGINT) ends the server even while
	// stdin is idle; a blocked ReadBytes would otherwise keep it alive until the next line.
	type readResult struct {
		line []byte
		err  error
	}
	lines := make(chan readResult)
	done := make(chan struct{})
	defer close(done)
	go func() {
		reader := bufio.NewReader(in)
		for {
			line, err := reader.ReadBytes('\n')
			select {
			case lines <- readResult{line: line, err: err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		var r readResult
		select {
		case <-ctx.Done():
			return nil
		case r = <-lines:
		}

		if len(r.line) > 0 {
			trimmed := bytes.TrimSpace(r.line)
			if len(trimmed) > 0 {
				if resp := s.processLine(ctx, trimmed); resp != nil {
					if writeErr := s.writeResponse(out, resp); writeErr != nil {
						return writeErr
					}
				}
			}
		}

		if r.err != nil {
			if errors.Is(r.err, io.EOF) {
				return nil
			}
			if ctx.Err() != nil {
				return nil
			}
			return r.err
		}
	}
}

func (s *Server) processLine(ctx context.Context, line []byte) *jsonRPCResponse {
	var req jsonRPCRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return &jsonRPCResponse{
			JSONRPC: jsonRPCVersion,
			ID:      json.RawMessage("null"),
			Error: &jsonRPCError{
				Code:    codeParseError,
				Message: fmt.Sprintf("parse error: %v", err),
			},
		}
	}
	return s.handleRequest(ctx, req)
}

func (s *Server) writeResponse(out io.Writer, resp *jsonRPCResponse) error {
	payload, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = out.Write(payload)
	return err
}

func responseID(id optionalID) json.RawMessage {
	if !id.Set || len(bytes.TrimSpace(id.Raw)) == 0 {
		return json.RawMessage("null")
	}
	return id.Raw
}

func errorResponse(id json.RawMessage, code int, msg string, data any) *jsonRPCResponse {
	return &jsonRPCResponse{
		JSONRPC: jsonRPCVersion,
		ID:      id,
		Error: &jsonRPCError{
			Code:    code,
			Message: msg,
			Data:    data,
		},
	}
}

func (s *Server) handleRequest(ctx context.Context, req jsonRPCRequest) *jsonRPCResponse {
	if req.JSONRPC != jsonRPCVersion || strings.TrimSpace(req.Method) == "" {
		return errorResponse(responseID(req.ID), codeInvalidRequest, "invalid JSON-RPC 2.0 request", nil)
	}

	if req.isNotification() {
		return nil
	}

	id := responseID(req.ID)
	if s.opts.WorkerTask != "" {
		if resp, ok := s.handleWorkerMethod(ctx, req.Method, id); ok {
			return resp
		}
	}
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
			ClientInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
		}
		if len(bytes.TrimSpace(req.Params)) > 0 && !bytes.Equal(bytes.TrimSpace(req.Params), []byte("null")) {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return errorResponse(id, codeInvalidParams, fmt.Sprintf("invalid initialize params: %v", err), nil)
			}
		}
		negotiated := negotiateProtocolVersion(params.ProtocolVersion)
		s.sess.setClient(params.ClientInfo.Name, params.ClientInfo.Version, negotiated)
		return &jsonRPCResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Result: map[string]any{
				"protocolVersion": negotiated,
				"capabilities":    s.capabilities(),
				"serverInfo": map[string]any{
					"name":    "ptm",
					"version": s.opts.Version,
				},
				"instructions": s.instructions(ctx),
			},
		}

	case "ping":
		return &jsonRPCResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Result:  map[string]any{},
		}

	case "tools/list":
		return &jsonRPCResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Result: map[string]any{
				"tools": s.listedTools(),
			},
		}

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return errorResponse(id, codeInvalidParams, fmt.Sprintf("invalid tools/call params: %v", err), nil)
		}
		entry, ok := s.catalog.tools[params.Name]
		if !ok {
			return errorResponse(id, codeInvalidParams, fmt.Sprintf("unknown tool %q", params.Name), nil)
		}
		started := time.Now()
		hold := new(bool)
		ctx = context.WithValue(ctx, holdMessagesKey{}, hold)
		if s.opts.ClientAddr != "" && !httpcore.ReachesLoopback(s.opts.ClientAddr) {
			ctx = store.WithSkipFileRefCheck(ctx)
		}
		ctx, args, err := s.takeAgent(ctx, params.Arguments)
		var res any
		if err == nil {
			res, err = entry.handler(s, ctx, args)
		}
		var result CallToolResult
		rec := callRecord{Tool: params.Name, OK: err == nil}
		if err != nil {
			result = toolErrorResult(err)
			rec.ErrorCode = toAppError(err).Code
		} else {
			result = toolSuccessResult(res)
		}
		rec.Ms = time.Since(started).Milliseconds()
		for _, c := range result.Content {
			rec.ReplyBytes += len(c.Text)
		}
		s.sess.record(rec)
		s.addFeedbackNudges(ctx, params.Name, args, rec, &result)
		s.landAfterDone(ctx, params.Name, args, rec)
		s.attachMessages(ctx, &result)
		if repl := entry.replacedBy; repl != "" {
			if s.opts.Logf != nil {
				s.opts.Logf("mcp: hidden tool %s called by %q (replaced by %s)", params.Name, s.opts.ActorName, repl)
			}
			result.Content = append(result.Content, ContentBlock{Type: "text",
				Text: fmt.Sprintf("Note: %s is deprecated and hidden from tools/list; use %s instead (see ptm_guide).", params.Name, repl)})
		}
		return &jsonRPCResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Result:  result,
		}

	case "resources/list":
		return &jsonRPCResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Result: map[string]any{
				"resources": staticResources,
			},
		}

	case "resources/templates/list":
		return &jsonRPCResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Result: map[string]any{
				"resourceTemplates": resourceTemplates,
			},
		}

	case "resources/read":
		var params struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.URI) == "" {
			return errorResponse(id, codeInvalidParams, "resources/read requires a non-empty uri", nil)
		}
		contents, rpcErr := s.readResource(ctx, params.URI)
		if rpcErr != nil {
			return errorResponse(id, rpcErr.Code, rpcErr.Message, rpcErr.Data)
		}
		return &jsonRPCResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Result: map[string]any{
				"contents": []ResourceContents{contents},
			},
		}

	case "prompts/list":
		return &jsonRPCResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Result: map[string]any{
				"prompts": promptList,
			},
		}

	case "prompts/get":
		var params struct {
			Name      string            `json:"name"`
			Arguments map[string]string `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			return errorResponse(id, codeInvalidParams, "prompts/get requires a prompt name", nil)
		}
		res, rpcErr := s.getPrompt(params.Name, params.Arguments)
		if rpcErr != nil {
			return errorResponse(id, rpcErr.Code, rpcErr.Message, rpcErr.Data)
		}
		return &jsonRPCResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Result:  res,
		}

	default:
		return errorResponse(id, codeMethodNotFound, fmt.Sprintf("method %q not found", req.Method), nil)
	}
}

func (s *Server) capabilities() map[string]any {
	c := map[string]any{"tools": map[string]any{"listChanged": false}}
	if s.opts.WorkerTask == "" {
		c["resources"] = map[string]any{"subscribe": false, "listChanged": false}
		c["prompts"] = map[string]any{"listChanged": false}
	}
	return c
}

// textReply is a tool result sent as plain text rather than JSON.
type textReply string

func toolSuccessResult(data any) CallToolResult {
	if t, ok := data.(textReply); ok {
		return CallToolResult{Content: []ContentBlock{{Type: "text", Text: string(t)}}}
	}
	var lead []ContentBlock
	if lr, ok := data.(leadReply); ok {
		lead, data = []ContentBlock{{Type: "text", Text: lr.lead}}, lr.data
	}
	b, err := json.Marshal(data)
	if err != nil {
		return toolErrorResult(err)
	}
	return CallToolResult{
		Content: append(lead, ContentBlock{Type: "text", Text: string(b)}),
	}
}

func toolErrorResult(err error) CallToolResult {
	appErr := toAppError(err)
	env := struct {
		OK    bool            `json:"ok"`
		Error *model.AppError `json:"error"`
	}{
		OK:    false,
		Error: appErr,
	}
	b, _ := json.MarshalIndent(env, "", "  ")
	return CallToolResult{
		Content: []ContentBlock{{Type: "text", Text: string(b)}},
		IsError: true,
	}
}

// setupGuide renders the setup steps. NoWorkingDirFallback is set for servers reached over
// HTTP, whose clients cannot be assumed to have a ptm command.
func (s *Server) setupGuide(project string) string {
	return docs.SetupGuide(project, s.opts.NoWorkingDirFallback)
}

func toAppError(err error) *model.AppError {
	var appErr *model.AppError
	if errors.As(err, &appErr) {
		return appErr
	}
	return model.NewAppError(model.ErrCodeGeneral, err.Error(), "")
}

func (s *Server) resolveProjectOptional(ctx context.Context, explicitProject, explicitCWD string) string {
	if p := strings.TrimSpace(explicitProject); p != "" {
		return p
	}
	if cwd := strings.TrimSpace(explicitCWD); cwd != "" {
		if p, err := s.store.DetectProject(ctx, cwd); err == nil && p != nil {
			return p.Key
		}
	}
	if p := strings.TrimSpace(s.opts.DefaultProject); p != "" {
		return p
	}
	fallbackCWD := strings.TrimSpace(s.opts.DefaultCWD)
	if fallbackCWD == "" && !s.opts.NoWorkingDirFallback {
		if wd, err := os.Getwd(); err == nil {
			fallbackCWD = wd
		}
	}
	if fallbackCWD != "" {
		if p, err := s.store.DetectProject(ctx, fallbackCWD); err == nil && p != nil {
			return p.Key
		}
	}
	return ""
}

func (s *Server) resolveProjectRequired(ctx context.Context, explicitProject, explicitCWD string) (string, error) {
	if p := s.resolveProjectOptional(ctx, explicitProject, explicitCWD); p != "" {
		return p, nil
	}
	return "", model.NewAppError(
		model.ErrCodeValidation,
		"no active project specified or detected",
		"Pass project (key/slug), cwd (workspace path), or all_projects=true, or call ptm_project {action: \"list\"} to see the projects.",
	)
}

var staticResources = []Resource{
	{
		URI:         "ptm://guide",
		Name:        "PTM Agent Guide",
		Description: "How agents work with ptm: the short core guide.",
		MimeType:    "text/markdown",
	},
	{
		URI:         "ptm://projects",
		Name:        "PTM Projects",
		Description: "List of non-archived projects with task health counters.",
		MimeType:    "application/json",
	},
	{
		URI:         "ptm://schema",
		Name:        "PTM Schema & Enums",
		Description: "Task kinds, statuses, owner roles, priorities, difficulties, relation types, and error codes.",
		MimeType:    "application/json",
	},
}

var resourceTemplates = []ResourceTemplate{
	{
		URITemplate: "ptm://guide/{topic}",
		Name:        "PTM Agent Guide Topic",
		Description: "One topic of the agent guide: " + strings.Join(docs.GuideTopics, ", ") + ".",
		MimeType:    "text/markdown",
	},
	{
		URITemplate: "ptm://skill/{name}",
		Name:        "PTM Craft Skill Playbook",
		Description: "One bundled craft playbook: " + strings.Join(docs.CraftSkillNames(), ", ") + ".",
		MimeType:    "text/markdown",
	},
	{
		URITemplate: "ptm://project/{key}",
		Name:        "PTM Project Summary",
		Description: "Project metadata and task health counters for a project key or slug.",
		MimeType:    "application/json",
	},
	{
		URITemplate: "ptm://task/{key}",
		Name:        "PTM Task Context",
		Description: "Full context dossier for a task key (e.g. LOW-42).",
		MimeType:    "application/json",
	},
}

// guideTopic is the guide text for a topic. The setup topic names project, and the steps that
// this kind of server needs.
func (s *Server) guideTopic(topic, project string) (string, bool) {
	if strings.EqualFold(strings.TrimSpace(topic), "setup") {
		return s.setupGuide(project), true
	}
	return docs.SelectGuideTopic(topic)
}

func (s *Server) readResource(ctx context.Context, uri string) (ResourceContents, *jsonRPCError) {
	switch uri {
	case "ptm://guide":
		return ResourceContents{
			URI:      uri,
			MimeType: "text/markdown",
			Text:     docs.GuideCore(),
		}, nil

	case "ptm://projects":
		projects, err := s.store.ListProjects(ctx, false)
		if err != nil {
			return ResourceContents{}, &jsonRPCError{Code: codeInternalError, Message: err.Error()}
		}
		if projects == nil {
			projects = []model.ProjectSummary{}
		}
		b, err := json.MarshalIndent(projects, "", "  ")
		if err != nil {
			return ResourceContents{}, &jsonRPCError{Code: codeInternalError, Message: err.Error()}
		}
		return ResourceContents{
			URI:      uri,
			MimeType: "application/json",
			Text:     string(b),
		}, nil

	case "ptm://schema":
		schema := map[string]any{
			"enums":       model.SchemaEnums(),
			"error_codes": model.ErrorCodes,
		}
		b, err := json.MarshalIndent(schema, "", "  ")
		if err != nil {
			return ResourceContents{}, &jsonRPCError{Code: codeInternalError, Message: err.Error()}
		}
		return ResourceContents{
			URI:      uri,
			MimeType: "application/json",
			Text:     string(b),
		}, nil
	}

	if topic, ok := strings.CutPrefix(uri, "ptm://guide/"); ok {
		content, ok := s.guideTopic(topic, "")
		if !ok || strings.TrimSpace(topic) == "" {
			return ResourceContents{}, &jsonRPCError{Code: codeResourceNotFound, Message: fmt.Sprintf("resource %q not found", uri)}
		}
		return ResourceContents{URI: uri, MimeType: "text/markdown", Text: content}, nil
	}

	if name, ok := strings.CutPrefix(uri, "ptm://skill/"); ok {
		name = strings.TrimSpace(name)
		if name == "" || strings.Contains(name, "/") {
			return ResourceContents{}, &jsonRPCError{Code: codeResourceNotFound, Message: fmt.Sprintf("resource %q not found", uri)}
		}
		content, ok := docs.CraftSkillBody(name)
		if !ok {
			return ResourceContents{}, &jsonRPCError{Code: codeResourceNotFound, Message: fmt.Sprintf("resource %q not found", uri)}
		}
		return ResourceContents{URI: uri, MimeType: "text/markdown", Text: content}, nil
	}

	if key, ok := strings.CutPrefix(uri, "ptm://project/"); ok {
		key = strings.TrimSpace(key)
		if key == "" || strings.Contains(key, "/") {
			return ResourceContents{}, &jsonRPCError{Code: codeResourceNotFound, Message: fmt.Sprintf("resource %q not found", uri)}
		}
		sum, err := s.store.GetProject(ctx, key)
		if err != nil {
			return ResourceContents{}, resourceStoreError(uri, err)
		}
		b, err := json.MarshalIndent(sum, "", "  ")
		if err != nil {
			return ResourceContents{}, &jsonRPCError{Code: codeInternalError, Message: err.Error()}
		}
		return ResourceContents{
			URI:      uri,
			MimeType: "application/json",
			Text:     string(b),
		}, nil
	}

	if key, ok := strings.CutPrefix(uri, "ptm://task/"); ok {
		key = strings.TrimSpace(key)
		if key == "" || strings.Contains(key, "/") {
			return ResourceContents{}, &jsonRPCError{Code: codeResourceNotFound, Message: fmt.Sprintf("resource %q not found", uri)}
		}
		dossier, err := s.store.GetContext(ctx, s.resolveProjectOptional(ctx, "", ""), key)
		if err != nil {
			return ResourceContents{}, resourceStoreError(uri, err)
		}
		b, err := json.MarshalIndent(dossier, "", "  ")
		if err != nil {
			return ResourceContents{}, &jsonRPCError{Code: codeInternalError, Message: err.Error()}
		}
		return ResourceContents{
			URI:      uri,
			MimeType: "application/json",
			Text:     string(b),
		}, nil
	}

	return ResourceContents{}, &jsonRPCError{
		Code:    codeResourceNotFound,
		Message: fmt.Sprintf("resource %q not found", uri),
	}
}

func resourceStoreError(uri string, err error) *jsonRPCError {
	var appErr *model.AppError
	if errors.As(err, &appErr) {
		if appErr.Code == model.ErrCodeNotFound || appErr.Code == model.ErrCodeValidation {
			return &jsonRPCError{Code: codeResourceNotFound, Message: appErr.Message, Data: appErr}
		}
	}
	return &jsonRPCError{Code: codeInternalError, Message: fmt.Sprintf("read resource %q: %v", uri, err)}
}

var promptList = []Prompt{
	{
		Name:        "ptm_session_start",
		Description: "Instructions for orienting an AI agent at the start of a ptm work session.",
		Arguments: []PromptArgument{
			{Name: "project", Description: "Optional project key or slug."},
			{Name: "cwd", Description: "Optional workspace path for project auto-detection."},
		},
	},
	{
		Name:        "ptm_setup",
		Description: "Set up or refresh ptm in the current repository (AGENTS.md section, skill). Needs no ptm command on your machine.",
		Arguments: []PromptArgument{
			{Name: "project", Description: "Optional project key."},
		},
	},
	{
		Name:        "ptm_guide",
		Description: "Load the ptm agent guide (core, a focused topic, or all) or one bundled craft playbook.",
		Arguments: []PromptArgument{
			{Name: "topic", Description: "Optional topic (default core): " + strings.Join(docs.GuideTopics, ", ") + "."},
			{Name: "skill", Description: "Optional craft playbook: " + strings.Join(docs.CraftSkillNames(), ", ") + "."},
		},
	},
}

func (s *Server) getPrompt(name string, args map[string]string) (GetPromptResult, *jsonRPCError) {
	switch name {
	case "ptm_session_start":
		scope := "using your active project (pass `cwd` or `project` if needed)"
		if p := strings.TrimSpace(args["project"]); p != "" {
			scope = fmt.Sprintf("with `project=%q`", p)
		} else if cwd := strings.TrimSpace(args["cwd"]); cwd != "" {
			scope = fmt.Sprintf("with `cwd=%q`", cwd)
		}
		text := fmt.Sprintf(`Start your ptm session %s:
1. Call ptm_next. Follow its pinned notes. Present any blocking_user decisions to the user with their options, and record answers with ptm_resolve {by_user: true} once they reply.
2. Refresh needs_update tasks before working on them (fix the description, then ptm_update {clear_stale: true}). Handle due_for_review items (unblock, re-date, or cancel).
3. Log every task the user gives you in ptm before you start it, even a quick one: ptm_add atomic tasks with acceptance_criteria, file_refs, parent and depends_on, not a placeholder. With no new work from the user, pick a ready_agent task.
4. Call ptm_start on the task, and read the context it returns before changing code.
5. Finish with ptm_done {task, resolution, file_refs}, and check any possibly_stale tasks it lists.
6. When you need a decision only the user can make, use ptm_ask {question, context, options, blocks}, then ask them.`, scope)
		return GetPromptResult{
			Description: "ptm AI agent session startup workflow",
			Messages: []PromptMessage{
				{
					Role:    "user",
					Content: ContentBlock{Type: "text", Text: text},
				},
			},
		}, nil

	case "ptm_setup":
		return GetPromptResult{
			Description: "Set up ptm in this repository",
			Messages: []PromptMessage{
				{
					Role:    "user",
					Content: ContentBlock{Type: "text", Text: "Set up ptm in this repository now by following these steps.\n\n" + s.setupGuide(strings.ToUpper(args["project"]))},
				},
			},
		}, nil

	case "ptm_guide":
		topic := strings.TrimSpace(args["topic"])
		skill := strings.TrimSpace(args["skill"])
		if topic != "" && skill != "" {
			return GetPromptResult{}, &jsonRPCError{
				Code:    codeInvalidParams,
				Message: "pass either topic or skill, not both",
			}
		}
		if skill != "" {
			content, ok := docs.CraftSkillBody(skill)
			if !ok {
				return GetPromptResult{}, &jsonRPCError{
					Code:    codeInvalidParams,
					Message: fmt.Sprintf("unknown craft skill %q (valid: %s)", skill, strings.Join(docs.CraftSkillNames(), ", ")),
				}
			}
			return GetPromptResult{
				Description: "ptm craft playbook: " + strings.ToLower(skill),
				Messages: []PromptMessage{
					{
						Role:    "user",
						Content: ContentBlock{Type: "text", Text: content},
					},
				},
			}, nil
		}
		content, ok := s.guideTopic(topic, "")
		if !ok {
			return GetPromptResult{}, &jsonRPCError{
				Code:    codeInvalidParams,
				Message: fmt.Sprintf("unknown guide topic %q (valid: %s)", topic, strings.Join(docs.GuideTopics, ", ")),
			}
		}
		return GetPromptResult{
			Description: "ptm agent operational guide",
			Messages: []PromptMessage{
				{
					Role:    "user",
					Content: ContentBlock{Type: "text", Text: content},
				},
			},
		}, nil

	default:
		return GetPromptResult{}, &jsonRPCError{
			Code:    codeInvalidParams,
			Message: fmt.Sprintf("unknown prompt %q", name),
		}
	}
}
