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

	"ptm/internal/link/runner"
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
	Event       string         `json:"event"`
	Provider    string         `json:"provider"`
	Project     string         `json:"project"`
	Session     string         `json:"session"`
	Thread      string         `json:"thread,omitempty"`
	T3Home      string         `json:"t3_home,omitempty"`
	Root        string         `json:"root"`
	Repo        string         `json:"repo,omitempty"` // the main checkout, when Root is a linked worktree
	Subagent    bool           `json:"subagent,omitempty"`
	Files       []FileRef      `json:"files,omitempty"`
	PID         int            `json:"pid,omitempty"` // the hook's own process
	StatusNote  string         `json:"status_note,omitempty"`
	RateLimited bool           `json:"rate_limited,omitempty"`
	ResumeAt    string         `json:"resume_at,omitempty"`
	Telemetry   *HookTelemetry `json:"telemetry,omitempty"`
	Transcript  string         `json:"transcript,omitempty"` // the agent's local session record
	// LastMessage is the agent's final message of the turn, at stop, when the provider's hook
	// input carries it (Claude's last_assistant_message).
	LastMessage string `json:"last_message,omitempty"`
}

// HookTelemetry holds sanitized model and token/duration metrics extracted from a hook payload.
type HookTelemetry struct {
	Model        string `json:"model,omitempty"`
	DurationMs   int64  `json:"duration_ms,omitempty"`
	InputTokens  int64  `json:"input_tokens,omitempty"`
	OutputTokens int64  `json:"output_tokens,omitempty"`
	CachedTokens int64  `json:"cached_tokens,omitempty"`
	Cumulative   bool   `json:"cumulative,omitempty"`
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
	Transcript   string          `json:"transcript_path"`
	LastMessage  string          `json:"last_assistant_message"`

	AgyEvent   string   `json:"hookEventName"`
	AgySession string   `json:"conversationId"`
	Workspaces []string `json:"workspacePaths"`
	Ended      string   `json:"terminationReason"`
	AgyLog     string   `json:"transcriptPath"`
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
		in.Transcript = in.AgyLog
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
	req.Telemetry = extractHookTelemetry(raw)
	req.Transcript = in.Transcript
	if req.Event == evStop {
		req.LastMessage = in.LastMessage
	}
	return req, event, req.Event != "" && req.Session != ""
}

var hookSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`ptm_(?:w_)?[0-9a-fA-F]{16,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{10,}`),
	regexp.MustCompile(`AIza[0-9A-Za-z_-]{16,}`),
	regexp.MustCompile(`gsk_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`nvapi-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`),
	regexp.MustCompile(`xox[abeprs]-[0-9A-Za-z-]{10,}`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{8,}`),
}

func cleanHookModel(raw string) string {
	s := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(raw)
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return ""
	}
	for _, pat := range hookSecretPatterns {
		if pat.MatchString(s) {
			return ""
		}
	}
	if r := []rune(s); len(r) > 128 {
		s = string(r[:128])
	}
	return s
}

func extractModelFromMap(m map[string]any) string {
	for _, key := range []string{"model", "model_name", "modelName", "model_id", "modelId"} {
		v, ok := m[key]
		if !ok || v == nil {
			continue
		}
		switch x := v.(type) {
		case string:
			if c := cleanHookModel(x); c != "" {
				return c
			}
		case map[string]any:
			for _, sub := range []string{"id", "name"} {
				if sv, ok := x[sub].(string); ok {
					if c := cleanHookModel(sv); c != "" {
						return c
					}
				}
			}
		}
	}
	return ""
}

func jsonNonNegInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			if n < 0 {
				return 0, true
			}
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			if f < 0 {
				return 0, true
			}
			return int64(f), true
		}
	case float64:
		if x < 0 {
			return 0, true
		}
		return int64(x), true
	case int64:
		if x < 0 {
			return 0, true
		}
		return x, true
	}
	return 0, false
}

func firstPositiveFromMaps(maps []map[string]any, keys ...string) int64 {
	for _, m := range maps {
		for _, k := range keys {
			if v, ok := m[k]; ok {
				if n, valid := jsonNonNegInt64(v); valid && n > 0 {
					return n
				}
			}
		}
	}
	return 0
}

// extractHookTelemetry extracts privacy-safe model and token/duration metrics from a hook payload.
func extractHookTelemetry(raw []byte) *HookTelemetry {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil || len(root) == 0 {
		return nil
	}
	maps := []map[string]any{root}
	for _, containerKey := range []string{"usage", "usageMetadata", "token_usage", "tokenUsage", "metrics", "telemetry"} {
		if sub, ok := root[containerKey].(map[string]any); ok && len(sub) > 0 {
			maps = append(maps, sub)
			if nested, ok := sub["usage"].(map[string]any); ok && len(nested) > 0 {
				maps = append(maps, nested)
			}
		}
	}

	var modelStr string
	for _, m := range maps {
		if modelStr = extractModelFromMap(m); modelStr != "" {
			break
		}
	}

	inTok := firstPositiveFromMaps(maps, "input_tokens", "inputTokens", "prompt_tokens", "promptTokens", "promptTokenCount")
	outTok := firstPositiveFromMaps(maps, "output_tokens", "outputTokens", "completion_tokens", "completionTokens", "candidatesTokenCount")
	cachedTok := firstPositiveFromMaps(maps, "cached_tokens", "cachedTokens", "cache_read_input_tokens", "cacheReadInputTokens", "cached_input_tokens", "cachedContentTokenCount")
	durMs := firstPositiveFromMaps(maps, "duration_ms", "durationMs", "elapsed_ms", "elapsedMs")

	cumulative := false
	if inTok == 0 && outTok == 0 && cachedTok == 0 && durMs == 0 {
		inTok = firstPositiveFromMaps(maps, "total_input_tokens", "totalInputTokens")
		outTok = firstPositiveFromMaps(maps, "total_output_tokens", "totalOutputTokens")
		cachedTok = firstPositiveFromMaps(maps, "total_cached_tokens", "totalCachedTokens")
		durMs = firstPositiveFromMaps(maps, "total_duration_ms", "totalDurationMs")
		if inTok > 0 || outTok > 0 || cachedTok > 0 || durMs > 0 {
			cumulative = true
		}
	}

	if modelStr == "" && inTok == 0 && outTok == 0 && cachedTok == 0 && durMs == 0 {
		return nil
	}
	return &HookTelemetry{
		Model:        modelStr,
		DurationMs:   durMs,
		InputTokens:  inTok,
		OutputTokens: outTok,
		CachedTokens: cachedTok,
		Cumulative:   cumulative,
	}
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
		// A linked worktree's .git file may name the repository through a symlink (on macOS
		// /var is /private/var), so compare the real paths.
		if root == "" || (fileRepo != repo && canonicalRoot(fileRepo) != canonicalRoot(repo)) {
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
	if event == evStart || event == evPrompt || event == evStop {
		return 2 * time.Second
	}
	return 400 * time.Millisecond
}

// RunHook handles one hook call. It never fails: without a running ptm-link the agent simply
// carries on.
func RunHook(provider, project, socket string, stdin io.Reader, stdout io.Writer) {
	raw, _ := io.ReadAll(io.LimitReader(stdin, 32<<20))
	req, event, ok := parseHook(provider, project, raw)
	req.Thread, req.T3Home, req.PID = os.Getenv("T3CODE_THREAD_ID"), os.Getenv("T3CODE_HOME"), os.Getpid()
	stopped, stopText := softStopped(req)
	var reply Reply
	if ok && !(stopped && req.Event == evEdit) {
		reply, _ = Ask(socket, req, hookTimeout(req.Event))
	}
	if stopped {
		reply = softStopReply(req.Event, stopText, reply)
	}
	_ = json.NewEncoder(stdout).Encode(formatReply(provider, event, reply))
}

// hookCancels holds the sessions whose dispatch run was soft-stopped (runner.CancelSoftHookStop).
// It is read straight from disk, so a cancelled session's edits are denied even when the
// ptm-link daemon is not running.
var hookCancels = runner.NewCancelRegistry("")

// softStopped reports whether the hook's session belongs to a cancelled dispatch run, and
// the stop text that names why it was stopped.
func softStopped(req Request) (bool, string) {
	if req.Event == "" {
		return false, ""
	}
	var keys []string
	if req.Thread != "" {
		keys = append(keys, "t3:"+req.Thread)
	}
	if req.Session != "" && req.Provider != "" {
		keys = append(keys, req.Provider+":"+req.Session)
	}
	for _, k := range keys {
		if ok, why := hookCancels.Cancelled(k); ok {
			return true, runner.StopText(why)
		}
	}
	return false, ""
}

// softStopReply denies edits, lets the turn end, and tells the agent to stop otherwise.
func softStopReply(event, text string, r Reply) Reply {
	switch event {
	case evEdit:
		return Reply{Deny: text}
	case evStop:
		return Reply{Status: r.Status}
	}
	return Reply{Text: text, Status: r.Status}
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
