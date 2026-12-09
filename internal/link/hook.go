package link

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Moments in an agent's work that its hooks report, the same for every provider.
const (
	evStart  = "start"  // a session started, resumed or compacted
	evPrompt = "prompt" // the user, or a wake, started a turn
	evEdit   = "edit"   // about to edit files
	evStep   = "step"   // between two steps
	evStop   = "stop"   // about to end the turn
	evAbort  = "abort"  // the user interrupted the turn
	evFail   = "fail"   // the turn ended due to a provider error or quota limit
)

// FileRef is a file about to be edited: its checkout, and its path inside it.
type FileRef struct {
	Root string `json:"root"`
	Path string `json:"path"`
}

// Request is what a hook tells the running ptm-link.
type Request struct {
	Event    string    `json:"event"`
	Provider string    `json:"provider"`
	Project  string    `json:"project"`
	Session  string    `json:"session"`
	Thread   string    `json:"thread,omitempty"`
	T3Home   string    `json:"t3_home,omitempty"`
	Root     string    `json:"root"`
	Repo     string    `json:"repo,omitempty"` // the main checkout, when Root is a linked worktree
	Subagent bool      `json:"subagent,omitempty"`
	Files       []FileRef `json:"files,omitempty"`
	PID         int       `json:"pid,omitempty"` // the hook's own process
	StatusNote  string    `json:"status_note,omitempty"`
	RateLimited bool      `json:"rate_limited,omitempty"`
	ResumeAt    string    `json:"resume_at,omitempty"`
}

// Reply is what the hook passes on to the agent.
type Reply struct {
	Text     string `json:"text,omitempty"`     // for the agent to read
	Deny     string `json:"deny,omitempty"`     // why the edit is refused
	Continue bool   `json:"continue,omitempty"` // at stop: carry on and read Text
	Status   any    `json:"status,omitempty"`
}

// hookInput covers the fields of every provider's hook input that ptm-link uses.
type hookInput struct {
	Event        string          `json:"hook_event_name"`
	Session      string          `json:"session_id"`
	CWD          string          `json:"cwd"`
	AgentID      string          `json:"agent_id"`
	ToolInput    json.RawMessage `json:"tool_input"`
	Error        string          `json:"error"`
	ErrorType    string          `json:"error_type"`
	ErrorMessage string          `json:"error_message"`
	ErrorDetails json.RawMessage `json:"error_details"`

	AgyEvent   string   `json:"hookEventName"`
	AgySession string   `json:"conversationId"`
	Workspaces []string `json:"workspacePaths"`
	Ended      string   `json:"terminationReason"`
	ToolCall   struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"toolCall"`
}

var events = map[string]string{
	"SessionStart": evStart, "UserPromptSubmit": evPrompt, "PreToolUse": evEdit,
	"PostToolUse": evStep, "PreInvocation": evStep, "Stop": evStop, "StopFailure": evFail, "Interrupt": evAbort,
}

// parseHook turns a provider's hook input into a Request. ok is false when there is nothing
// to report. event is the provider's own event name.
func parseHook(provider, project string, raw []byte) (req Request, event string, ok bool) {
	return parseHookAt(provider, project, raw, time.Now())
}

func parseHookAt(provider, project string, raw []byte, now time.Time) (req Request, event string, ok bool) {
	var in hookInput
	if json.Unmarshal(raw, &in) != nil {
		return req, "", false
	}
	event, args := in.Event, in.ToolInput
	req = Request{Provider: provider, Project: project, Session: in.Session, Subagent: in.AgentID != ""}
	if provider == "antigravity" {
		event, args, req.Session = in.AgyEvent, in.ToolCall.Args, in.AgySession
		if in.CWD == "" && len(in.Workspaces) > 0 {
			in.CWD = in.Workspaces[0]
		}
		if n := in.ToolCall.Name; event == "PreToolUse" && !strings.Contains(n, "edit") && !strings.Contains(n, "write") && !strings.Contains(n, "replace") {
			return req, event, false
		}
	}
	req.Event = events[event]
	if req.Event == evStop {
		switch in.Ended {
		case "USER_CANCELED":
			req.Event = evAbort
		case "MAX_TOKEN_BUDGET_EXCEEDED", "ERROR":
			req.Event = evFail
		}
	}
	if req.Event == evFail {
		req.RateLimited, req.StatusNote, req.ResumeAt = classifyFailure(provider, in.Ended, in.Error, in.ErrorType, in.ErrorMessage, in.ErrorDetails, now)
	}
	if in.CWD == "" {
		in.CWD, _ = os.Getwd()
	}
	var gitDir string
	req.Root, gitDir = checkout(in.CWD)
	if req.Root == "" {
		req.Root = in.CWD
	}
	if filepath.Base(gitDir) == ".git" {
		req.Repo = filepath.Dir(gitDir)
	}
	if req.Project == "" {
		req.Project = projectIn(req.Root)
	}
	if req.Event == evEdit {
		if req.Files = editedFiles(in.CWD, args); len(req.Files) == 0 {
			return req, event, false
		}
	}
	return req, event, req.Event != "" && req.Session != ""
}

// checkout finds the git checkout that holds dir, and the repository it belongs to. Linked
// worktrees of one repository share repo.
func checkout(dir string) (root, repo string) {
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	for {
		git := filepath.Join(dir, ".git")
		if st, err := os.Stat(git); err == nil {
			if st.IsDir() {
				return dir, git
			}
			b, _ := os.ReadFile(git)
			ref := strings.TrimSpace(strings.TrimPrefix(string(b), "gitdir:"))
			if !filepath.IsAbs(ref) {
				ref = filepath.Join(dir, ref)
			}
			if main, _, ok := strings.Cut(filepath.Clean(ref), "/worktrees/"); ok {
				ref = main
			}
			return dir, ref
		}
		up := filepath.Dir(dir)
		if up == dir {
			return "", ""
		}
		dir = up
	}
}

// agentsProject finds the key in the ptm section of AGENTS.md, which tells agents to pass
// project: "KEY". Without it the server matches the checkout's path to a project.
var agentsProject = regexp.MustCompile(`project: \\?"([A-Z][A-Z0-9]{1,9})\\?"`)

func projectIn(root string) string {
	f, err := os.Open(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 256<<10))
	text := string(b)
	if i := strings.Index(text, "<!-- ptm:start -->"); i >= 0 {
		text = text[i:]
		if j := strings.Index(text, "<!-- ptm:end -->"); j >= 0 {
			text = text[:j]
		}
	} else if i := strings.Index(text, "## Project Task Tracking"); i >= 0 {
		text = text[i:]
	} else {
		return ""
	}
	if m := agentsProject.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return ""
}

var patchFile = regexp.MustCompile(`(?m)^\*\*\* (?:(?:Add|Update|Delete) File|Move to): (.+)$`)

// editedFiles lists the files an edit tool's arguments name, if they belong to the
// repository the agent works in (any of its worktrees).
func editedFiles(cwd string, args json.RawMessage) []FileRef {
	var m map[string]any
	if json.Unmarshal(args, &m) != nil {
		return nil
	}
	var paths []string
	for k, v := range m {
		s, _ := v.(string)
		switch strings.ToLower(strings.ReplaceAll(k, "_", "")) {
		case "filepath", "path", "notebookpath", "targetfile", "absolutepath", "file", "filename":
			paths = append(paths, s)
		case "command", "input", "patch": // Codex apply_patch
			for _, g := range patchFile.FindAllStringSubmatch(s, -1) {
				paths = append(paths, strings.TrimSpace(g[1]))
			}
		}
	}
	root, repo := checkout(cwd)
	var out []FileRef
	for _, p := range paths {
		p = strings.TrimPrefix(p, "file://")
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		// The file, and even its directory, may not exist yet.
		dir, rest := filepath.Dir(p), filepath.Base(p)
		for {
			if real, err := filepath.EvalSymlinks(dir); err == nil {
				dir = real
				break
			}
			if up := filepath.Dir(dir); up == dir {
				break
			}
			dir, rest = filepath.Dir(dir), filepath.Join(filepath.Base(dir), rest)
		}
		fileRoot, fileRepo := checkout(dir)
		if root == "" || fileRepo != repo {
			continue
		}
		if rel, err := filepath.Rel(fileRoot, filepath.Join(dir, rest)); err == nil {
			out = append(out, FileRef{Root: fileRoot, Path: filepath.ToSlash(rel)})
		}
	}
	return out
}

// formatReply writes a reply in the provider's hook format.
func formatReply(provider, event string, r Reply) any {
	none := map[string]any{}
	if provider == "antigravity" {
		switch event {
		case "PreToolUse":
			if r.Deny != "" {
				return map[string]any{"decision": "deny", "reason": r.Deny}
			}
			return map[string]any{"decision": "allow"}
		case "Stop":
			if r.Continue {
				return map[string]any{"decision": "continue", "reason": r.Text}
			}
			return map[string]any{"decision": ""}
		}
		if r.Text == "" {
			return none
		}
		return map[string]any{"injectSteps": []any{map[string]any{"systemMessage": map[string]any{"systemMessage": r.Text}}}}
	}
	switch {
	case r.Deny != "":
		return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": event, "permissionDecision": "deny", "permissionDecisionReason": r.Deny}}
	case event == "Stop" && r.Continue:
		return map[string]any{"decision": "block", "reason": r.Text}
	case event == "Stop" || r.Text == "":
		return none
	}
	return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": event, "additionalContext": r.Text}}
}

// hookTimeout is how long an agent's step may wait for ptm-link. Starting and stopping may
// need an answer from the server.
func hookTimeout(event string) time.Duration {
	if event == evStart || event == evStop {
		return 2 * time.Second
	}
	return 400 * time.Millisecond
}

// RunHook handles one hook call. It never fails: without a running ptm-link the agent simply
// carries on.
func RunHook(provider, project, socket string, stdin io.Reader, stdout io.Writer) {
	raw, _ := io.ReadAll(io.LimitReader(stdin, 32<<20))
	req, event, ok := parseHook(provider, project, raw)
	var reply Reply
	if ok {
		req.Thread, req.T3Home, req.PID = os.Getenv("T3CODE_THREAD_ID"), os.Getenv("T3CODE_HOME"), os.Getpid()
		reply, _ = Ask(socket, req, hookTimeout(req.Event))
	}
	_ = json.NewEncoder(stdout).Encode(formatReply(provider, event, reply))
}

// Ask sends one request to the running ptm-link.
func Ask(socket string, req Request, timeout time.Duration) (Reply, error) {
	var r Reply
	c, err := net.DialTimeout("unix", socket, timeout)
	if err != nil {
		return r, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return r, err
	}
	if err := json.NewDecoder(c).Decode(&r); err != nil {
		return Reply{}, err
	}
	// Confirms the messages arrived; without it ptm-link keeps them.
	_, err = c.Write([]byte("k"))
	return r, err
}

// readAck reports whether the hook confirmed its reply.
func readAck(c net.Conn) error {
	b := make([]byte, 1)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(c, b); err != nil {
		return err
	}
	if !bytes.Equal(b, []byte("k")) {
		return errors.New("unexpected reply from the hook")
	}
	return nil
}
