package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"ptm/internal/model"
)

// worktreeTools are the tools an OpenAICompatRunner worker gets. Every path is resolved
// inside the worktree (symlinks included) and .git is off limits. run_command is offered
// only with a guard and a Sandbox (or UnconfinedCommands): its argv is checked by the guard
// (destructive and deploy commands) and by confineArgv (network clients, git remote and
// config operations, paths outside the worktree), then it runs in the Sandbox with a
// clean environment.
type worktreeTools struct {
	root     string // as given, cleaned
	realRoot string // symlinks resolved
	guard    func(argv []string) error
	sandbox  *Sandbox
	cmdLimit time.Duration
	maxOut   int
	changed  map[string]bool
	review   bool // a reviewer run: finish takes verdict, reasons and changes (OptFinish)
}

const (
	maxReadBytes   = 4 << 20
	maxWriteBytes  = 1 << 20
	maxListEntries = 400
	maxSearchHits  = 100
	searchFileMax  = 1 << 20
	defaultLines   = 2000
)

func newWorktreeTools(dir string, r *OpenAICompatRunner) (*worktreeTools, error) {
	if dir == "" {
		return nil, errors.New("openai runner: launch spec has no repo or worktree path")
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("openai runner: directory %s is not available", dir)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	guard := r.CommandGuard
	if r.Sandbox == nil && !r.UnconfinedCommands {
		guard = nil // no way to confine run_command here: do not offer it
	}
	return &worktreeTools{
		root:     filepath.Clean(root),
		realRoot: real,
		guard:    guard,
		sandbox:  r.Sandbox,
		cmdLimit: durOr(r.CommandTimeout, 10*time.Minute),
		maxOut:   intOr(r.MaxToolOutput, 16<<10),
		changed:  map[string]bool{},
	}, nil
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

var errGitPath = errors.New(".git is off limits")

// hasGitSegment reports whether any segment of a path is .git. Case is ignored: on a
// case-insensitive disk .GIT is .git.
func hasGitSegment(rel string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	return false
}

// lexical maps a model-supplied path to an absolute path under the worktree root by its
// text alone. Use resolve or resolveWrite to get a path to open.
func (w *worktreeTools) lexical(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		p = "."
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Join(w.root, p)
	}
	if !within(w.root, abs) {
		return "", fmt.Errorf("path %q is outside the worktree", p)
	}
	rel, _ := filepath.Rel(w.root, abs)
	if hasGitSegment(rel) {
		return "", errGitPath
	}
	return abs, nil
}

// resolve maps a model-supplied path to an absolute path inside the worktree with its
// symlinks resolved. The model can create links with run_command, and the file tools run
// outside the sandbox, so where a link leads is checked like the path itself.
func (w *worktreeTools) resolve(p string) (string, error) {
	abs, err := w.lexical(p)
	if err != nil {
		return "", err
	}
	// Resolve the deepest part that exists; what is missing below it holds no links.
	exist := abs
	for {
		if _, err := os.Lstat(exist); err == nil {
			break
		}
		parent := filepath.Dir(exist)
		if parent == exist {
			break
		}
		exist = parent
	}
	real, err := filepath.EvalSymlinks(exist)
	if err != nil {
		return "", fmt.Errorf("path %q: %v", p, err)
	}
	if !within(w.realRoot, real) {
		return "", fmt.Errorf("path %q leads outside the worktree", p)
	}
	realRel, err := filepath.Rel(w.realRoot, real)
	if err != nil {
		return "", err
	}
	if hasGitSegment(realRel) {
		return "", errGitPath
	}
	missing, err := filepath.Rel(exist, abs)
	if err != nil {
		return "", err
	}
	return filepath.Join(w.root, realRel, missing), nil
}

// resolveWrite is resolve for a file about to be written: it also refuses a symlink.
func (w *worktreeTools) resolveWrite(p string) (string, error) {
	abs, err := w.resolve(p)
	if err != nil {
		return "", err
	}
	named, err := w.lexical(p)
	if err != nil {
		return "", err
	}
	if fi, err := os.Lstat(named); err == nil && named != w.root && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is a symbolic link; write to %s instead", w.rel(named), w.rel(abs))
	}
	return abs, nil
}

func (w *worktreeTools) rel(abs string) string {
	r, err := filepath.Rel(w.root, abs)
	if err != nil {
		return abs
	}
	return filepath.ToSlash(r)
}

func (w *worktreeTools) changedFiles() []string {
	out := make([]string, 0, len(w.changed))
	for f := range w.changed {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

func fn(name, desc string, props map[string]any, required ...string) map[string]any {
	params := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		params["required"] = required
	}
	return map[string]any{"type": "function", "function": map[string]any{"name": name, "description": desc, "parameters": params}}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }

// definitions are the OpenAI tool schemas, kept short: small models pay for every token.
func (w *worktreeTools) definitions() []any {
	defs := []any{
		fn("read_file", "Read a text file.", map[string]any{
			"path":       str("Path relative to the worktree root."),
			"start_line": num("First line, from 1 (default 1)."),
			"max_lines":  num("Lines to read (default 2000)."),
		}, "path"),
		fn("list_files", "List files under a directory, recursively.", map[string]any{
			"path": str("Directory (default the root)."),
		}),
		fn("search", "Search file contents with a regular expression.", map[string]any{
			"pattern": str("Go regular expression."),
			"path":    str("Directory or file to search (default the root)."),
		}, "pattern"),
		fn("write_file", "Create or replace a file.", map[string]any{
			"path":    str("Path relative to the worktree root."),
			"content": str("The whole new content."),
		}, "path", "content"),
		fn("edit_file", "Replace exact text in a file. old_text must occur exactly once unless replace_all.", map[string]any{
			"path":        str("Path relative to the worktree root."),
			"old_text":    str("Exact text to replace."),
			"new_text":    str("Replacement text."),
			"replace_all": map[string]any{"type": "boolean", "description": "Replace every occurrence."},
		}, "path", "old_text", "new_text"),
	}
	if w.guard != nil {
		defs = append(defs, fn("run_command", "Run a command in the worktree (no shell, no network, nothing outside the worktree) and get its exit code and output tail.", map[string]any{
			"argv":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Program and arguments, e.g. [\"go\",\"test\",\"./...\"]."},
			"timeout_sec": num("Time limit in seconds."),
		}, "argv"))
	}
	if w.review {
		defs = append(defs, fn("finish", "End your review. Call once.", map[string]any{
			"outcome": map[string]any{"type": "string", "enum": []string{"done", "escalate"}, "description": "done, or escalate if you cannot review the change."},
			"report":  str("What you checked and what you found."),
			"verdict": map[string]any{"type": "string", "enum": []string{"approve", "request_changes", "defer"}, "description": "Your verdict on the change."},
			"reasons": str("Why, briefly."),
			"changes": str("Numbered changes the worker must make (request_changes only)."),
		}, "outcome", "report", "verdict"))
		return defs
	}
	defs = append(defs, fn("finish", "End your work on the task. Call once.", map[string]any{
		"outcome": map[string]any{"type": "string", "enum": []string{"done", "escalate"}, "description": "done, or escalate if you cannot complete the task."},
		"report":  str("What you changed and how you checked it, or why you cannot."),
	}, "outcome", "report"))
	return defs
}

// finishCall is the model's finish call. Verdict, Reasons and Changes are a reviewer's
// (OptFinish review); they are read from any finish call, since models add them even when
// the schema does not ask, and kept as raw JSON so a list or an object survives.
type finishCall struct {
	Outcome string          `json:"outcome"`
	Report  string          `json:"report"`
	Verdict json.RawMessage `json:"verdict,omitempty"`
	Reasons json.RawMessage `json:"reasons,omitempty"`
	Changes json.RawMessage `json:"changes,omitempty"`
}

// verdictJSON is the reviewer's verdict as one JSON object, or "" when the call has none.
func (f *finishCall) verdictJSON() string {
	var v string
	if len(f.Verdict) == 0 || json.Unmarshal(f.Verdict, &v) != nil || strings.TrimSpace(v) == "" {
		return ""
	}
	obj := map[string]json.RawMessage{"verdict": f.Verdict}
	for k, raw := range map[string]json.RawMessage{"reasons": f.Reasons, "changes": f.Changes} {
		if len(raw) > 0 && json.Valid(raw) {
			obj[k] = raw
		}
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return ""
	}
	return string(b)
}

func (f *finishCall) status(changed []string) RunStatus {
	excerpt := strings.TrimSpace(f.Report)
	if len(changed) > 0 {
		excerpt += "\nfiles: " + strings.Join(changed, ", ")
	}
	// Last, so ParseVerdict (internal/dispatch/review.go) finds it as the report's final object.
	if v := f.verdictJSON(); v != "" {
		excerpt = strings.TrimSpace(excerpt + "\n\n" + v)
	}
	if f.Outcome == "done" {
		return RunStatus{State: StateSucceeded, Excerpt: excerpt}
	}
	return RunStatus{State: StateFailed, Error: model.WorkerEscalatedError, Excerpt: excerpt}
}

// call runs one tool. It returns the text for the model, or a finish call that ends the run.
// Tool failures go back to the model as text so it can correct itself.
func (w *worktreeTools) call(ctx context.Context, name, args string) (string, *finishCall) {
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	out, fin, err := w.dispatch(ctx, name, json.RawMessage(args))
	if err != nil {
		return "error: " + err.Error(), nil
	}
	if fin != nil {
		return "", fin
	}
	return w.clip(out), nil
}

func (w *worktreeTools) clip(s string) string {
	if len(s) <= w.maxOut {
		return s
	}
	cut := w.maxOut
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "\n…[output truncated]"
}

func (w *worktreeTools) dispatch(ctx context.Context, name string, args json.RawMessage) (string, *finishCall, error) {
	switch name {
	case "read_file":
		var a struct {
			Path      string `json:"path"`
			StartLine int    `json:"start_line"`
			MaxLines  int    `json:"max_lines"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return "", nil, fmt.Errorf("bad arguments: %v", err)
		}
		out, err := w.readFile(a.Path, a.StartLine, a.MaxLines)
		return out, nil, err
	case "list_files":
		var a struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(args, &a)
		out, err := w.listFiles(a.Path)
		return out, nil, err
	case "search":
		var a struct {
			Pattern string `json:"pattern"`
			Path    string `json:"path"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return "", nil, fmt.Errorf("bad arguments: %v", err)
		}
		out, err := w.search(a.Pattern, a.Path)
		return out, nil, err
	case "write_file":
		var a struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return "", nil, fmt.Errorf("bad arguments: %v", err)
		}
		out, err := w.writeFile(a.Path, a.Content)
		return out, nil, err
	case "edit_file":
		var a struct {
			Path       string `json:"path"`
			OldText    string `json:"old_text"`
			NewText    string `json:"new_text"`
			ReplaceAll bool   `json:"replace_all"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return "", nil, fmt.Errorf("bad arguments: %v", err)
		}
		out, err := w.editFile(a.Path, a.OldText, a.NewText, a.ReplaceAll)
		return out, nil, err
	case "run_command":
		if w.guard == nil {
			return "", nil, errors.New("run_command is not available")
		}
		var a struct {
			Argv       []string `json:"argv"`
			TimeoutSec int      `json:"timeout_sec"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return "", nil, fmt.Errorf("bad arguments: %v", err)
		}
		out, err := w.runCommand(ctx, a.Argv, a.TimeoutSec)
		return out, nil, err
	case "finish":
		var f finishCall
		if err := json.Unmarshal(args, &f); err != nil {
			return "", nil, fmt.Errorf("bad arguments: %v", err)
		}
		if f.Outcome != "done" && f.Outcome != "escalate" {
			return "", nil, errors.New(`outcome must be "done" or "escalate"`)
		}
		return "", &f, nil
	}
	return "", nil, fmt.Errorf("unknown tool %q", name)
}

func (w *worktreeTools) readFile(path string, start, max int) (string, error) {
	abs, err := w.resolve(path)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("%s: %v", w.rel(abs), errors.Unwrap(err))
	}
	if fi.IsDir() {
		return "", fmt.Errorf("%s is a directory; use list_files", w.rel(abs))
	}
	if fi.Size() > maxReadBytes {
		return "", fmt.Errorf("%s is too large (%d bytes)", w.rel(abs), fi.Size())
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	if bytes.IndexByte(b[:min(len(b), 512)], 0) >= 0 {
		return "", fmt.Errorf("%s is a binary file", w.rel(abs))
	}
	lines := strings.SplitAfter(string(b), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if start < 1 {
		start = 1
	}
	if max <= 0 {
		max = defaultLines
	}
	if start > len(lines) {
		return fmt.Sprintf("[%s has %d lines]", w.rel(abs), len(lines)), nil
	}
	end := min(len(lines), start-1+max)
	var sb strings.Builder
	used := 0
	for i := start - 1; i < end; i++ {
		if used+len(lines[i]) > w.maxOut-200 && i > start-1 {
			end = i
			break
		}
		sb.WriteString(lines[i])
		used += len(lines[i])
	}
	if end < len(lines) {
		fmt.Fprintf(&sb, "\n[lines %d-%d of %d; read on with start_line %d]", start, end, len(lines), end+1)
	}
	return sb.String(), nil
}

func (w *worktreeTools) listFiles(path string) (string, error) {
	abs, err := w.resolve(path)
	if err != nil {
		return "", err
	}
	var out []string
	more := false
	err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if p == abs {
			return nil
		}
		if len(out) >= maxListEntries {
			more = true
			return filepath.SkipAll
		}
		name := w.rel(p)
		if d.IsDir() {
			name += "/"
		}
		out = append(out, name)
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(out) == 0 {
		return "(empty)", nil
	}
	s := strings.Join(out, "\n")
	if more {
		s += fmt.Sprintf("\n[first %d entries; list a subdirectory for more]", maxListEntries)
	}
	return s, nil
}

func (w *worktreeTools) search(pattern, path string) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("bad pattern: %v", err)
	}
	abs, err := w.resolve(path)
	if err != nil {
		return "", err
	}
	var hits []string
	more := false
	err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == ".git" || !d.Type().IsRegular() {
			return nil
		}
		if fi, err := d.Info(); err != nil || fi.Size() > searchFileMax {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || bytes.IndexByte(b[:min(len(b), 512)], 0) >= 0 {
			return nil
		}
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 64<<10), searchFileMax)
		for n := 1; sc.Scan(); n++ {
			line := sc.Text()
			if !re.MatchString(line) {
				continue
			}
			if len(hits) >= maxSearchHits {
				more = true
				return filepath.SkipAll
			}
			if r := []rune(line); len(r) > 200 {
				line = string(r[:200]) + "…"
			}
			hits = append(hits, fmt.Sprintf("%s:%d: %s", w.rel(p), n, line))
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "no matches", nil
	}
	s := strings.Join(hits, "\n")
	if more {
		s += fmt.Sprintf("\n[first %d matches; narrow the pattern or path]", maxSearchHits)
	}
	return s, nil
}

func (w *worktreeTools) writeFile(path, content string) (string, error) {
	if len(content) > maxWriteBytes {
		return "", fmt.Errorf("content is too large (%d bytes)", len(content))
	}
	abs, err := w.resolveWrite(path)
	if err != nil {
		return "", err
	}
	if abs == w.root {
		return "", errors.New("path names the worktree root")
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(abs); err == nil {
		if fi.IsDir() {
			return "", fmt.Errorf("%s is a directory", w.rel(abs))
		}
		mode = fi.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(abs, []byte(content), mode); err != nil {
		return "", err
	}
	w.changed[w.rel(abs)] = true
	return fmt.Sprintf("wrote %s (%d bytes)", w.rel(abs), len(content)), nil
}

func (w *worktreeTools) editFile(path, oldText, newText string, all bool) (string, error) {
	if oldText == "" {
		return "", errors.New("old_text is empty; use write_file to create a file")
	}
	abs, err := w.resolveWrite(path)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("%s: %v", w.rel(abs), errors.Unwrap(err))
	}
	if fi.IsDir() || fi.Size() > maxReadBytes {
		return "", fmt.Errorf("%s cannot be edited", w.rel(abs))
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	s := string(b)
	n := strings.Count(s, oldText)
	switch {
	case n == 0:
		return "", fmt.Errorf("old_text was not found in %s; read the file and copy the text exactly", w.rel(abs))
	case n > 1 && !all:
		return "", fmt.Errorf("old_text occurs %d times in %s; add surrounding text or set replace_all", n, w.rel(abs))
	}
	if all {
		s = strings.ReplaceAll(s, oldText, newText)
	} else {
		s = strings.Replace(s, oldText, newText, 1)
	}
	if err := os.WriteFile(abs, []byte(s), fi.Mode().Perm()); err != nil {
		return "", err
	}
	w.changed[w.rel(abs)] = true
	return fmt.Sprintf("edited %s (%d replacement(s))", w.rel(abs), n), nil
}

func (w *worktreeTools) runCommand(ctx context.Context, argv []string, timeoutSec int) (string, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return "", errors.New("argv is empty")
	}
	if err := w.guard(argv); err != nil {
		return "", fmt.Errorf("refused: %v", err)
	}
	if err := w.confineArgv(argv); err != nil {
		return "", fmt.Errorf("refused: %v", err)
	}
	limit := w.cmdLimit
	if timeoutSec > 0 && time.Duration(timeoutSec)*time.Second < limit {
		limit = time.Duration(timeoutSec) * time.Second
	}
	res := RunScript(ctx, ScriptSpec{Dir: w.root, Argv: argv, CleanEnv: true, Sandbox: w.sandbox, Timeout: limit, TailBytes: w.maxOut})
	var sb strings.Builder
	switch {
	case res.Err != "":
		fmt.Fprintf(&sb, "could not run: %s\n", res.Err)
	case res.TimedOut:
		fmt.Fprintf(&sb, "timed out after %s\n", limit)
	case res.Cancelled:
		sb.WriteString("cancelled\n")
	default:
		fmt.Fprintf(&sb, "exit %d\n", res.ExitCode)
	}
	sb.WriteString(res.Output)
	return sb.String(), nil
}
