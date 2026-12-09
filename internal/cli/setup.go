package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"ptm/docs"
	"ptm/internal/model"
)

const (
	agentsStartMarker = "<!-- ptm:start -->"
	agentsEndMarker   = "<!-- ptm:end -->"
	tomlStartMarker   = "# ptm:start"
	tomlEndMarker     = "# ptm:end"
	maxPrimeLines     = 40
)

func (a *App) newPrimeCmd() *cobra.Command {
	var limit int
	var remoteURL, token, tokenFile, format string

	cmd := &cobra.Command{
		Use:   "prime",
		Short: "Print a compact project orientation for agent hooks (<= 40 lines)",
		Long: `Outputs a concise summary of pinned notes, blocking user decisions, stale tasks,
in-progress work, and top ready tasks sized for SessionStart / PreCompact hook injection.
With --remote ($PTM_REMOTE_URL), fetches ptm_next from a hosted MCP HTTP server.
Without either, and without --db or $PTM_DB, it uses the server URL in ~/.config/ptm/prime-remote
(if that file exists) with the API token in ~/.config/ptm/token.
With --format antigravity, reads optional SessionStart stdin JSON and emits {"injectSteps": [...]}.`,
		Example: `  ptm prime
  ptm prime -p LOW
  ptm prime --format antigravity
  ptm prime --remote https://example.lambda-url.us-east-1.on.aws`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if limit <= 0 {
				limit = 5
			}
			normFormat := strings.ToLower(strings.TrimSpace(format))
			if normFormat == "" {
				normFormat = "plain"
			}
			if normFormat != "plain" && normFormat != "antigravity" {
				return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown format %q", format), "Use --format plain or --format antigravity.")
			}

			var hookCWD string
			if normFormat == "antigravity" {
				hookCWD = readAntigravityHookCWD(a.In)
			}

			url := strings.TrimSpace(remoteURL)
			if url == "" {
				url = strings.TrimSpace(os.Getenv("PTM_REMOTE_URL"))
			}
			if url == "" && a.DBPathFlag == "" && os.Getenv("PTM_DB") == "" {
				var savedTokenFile string
				url, savedTokenFile = savedPrimeRemote()
				if url != "" && tokenFile == "" {
					tokenFile = savedTokenFile
				}
			}

			var report model.NextReport
			var notice string // what the server says before the report, such as the ptm-link notice
			if url != "" {
				tok, err := resolvePrimeToken(token, tokenFile)
				if err != nil {
					return err
				}
				projKey := strings.TrimSpace(a.ProjectFlag)
				cwd := hookCWD
				if cwd == "" {
					cwd, _ = os.Getwd()
				}
				report, notice, err = fetchRemoteNext(cmd.Context(), url, tok, projKey, cwd, limit)
				if err != nil {
					return err
				}
			} else {
				st, err := a.ensureStore()
				if err != nil {
					return err
				}
				projKey := a.optionalProjectKey(cmd.Context())
				if projKey == "" && hookCWD != "" {
					if p, err := st.DetectProject(cmd.Context(), hookCWD); err == nil && p != nil {
						projKey = p.Key
					}
				}
				if projKey == "" {
					if normFormat == "antigravity" {
						fmt.Fprintln(a.Out, "{}")
						return nil
					}
					if a.JSONOutput {
						return a.printJSON(map[string]any{"registered": false})
					}
					fmt.Fprintln(a.Out, "ptm: no project registered for this directory (run `ptm project create <Name> --key <KEY> --path .`).")
					return nil
				}
				report, err = st.GetNext(cmd.Context(), projKey, false, limit)
				if err != nil {
					return err
				}
			}

			if normFormat == "antigravity" {
				msg := strings.TrimRight(notice+formatPrimeReport(report, limit, time.Now()), "\n")
				return writeJSONStdout(a.Out, map[string]any{
					"injectSteps": []any{
						map[string]any{
							"systemMessage": map[string]any{
								"systemMessage": msg,
							},
						},
					},
				})
			}

			if a.JSONOutput {
				return a.printJSON(report)
			}
			fmt.Fprint(a.Out, notice+formatPrimeReport(report, limit, time.Now()))
			return nil
		},
	}

	cmd.Flags().IntVar(&limit, "limit", 5, "Maximum ready tasks to show")
	cmd.Flags().StringVar(&format, "format", "plain", "Output format: plain|antigravity")
	cmd.Flags().StringVar(&remoteURL, "remote", "", "Hosted ptm MCP server base URL (default $PTM_REMOTE_URL)")
	cmd.Flags().StringVar(&token, "token", "", "API token for --remote (default $PTM_TOKEN / $PTM_REMOTE_TOKEN)")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "File holding API token for --remote (default $PTM_REMOTE_TOKEN_FILE)")
	return cmd
}

func readAntigravityHookCWD(in io.Reader) string {
	var r io.Reader = in
	if r == nil {
		info, err := os.Stdin.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice != 0 {
			return ""
		}
		r = os.Stdin
	}
	b, err := io.ReadAll(io.LimitReader(r, 64<<10))
	if err != nil || len(bytes.TrimSpace(b)) == 0 {
		return ""
	}
	var payload struct {
		CWD            string   `json:"cwd"`
		WorkspacePaths []string `json:"workspacePaths"`
	}
	if err := json.Unmarshal(b, &payload); err != nil {
		return ""
	}
	if strings.TrimSpace(payload.CWD) != "" {
		return strings.TrimSpace(payload.CWD)
	}
	if len(payload.WorkspacePaths) > 0 {
		return strings.TrimSpace(payload.WorkspacePaths[0])
	}
	return ""
}

func writeJSONStdout(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}

// savedPrimeRemote returns this machine's default server for ptm prime and its token file, or
// "" when none is configured. Only prime reads it, so hooks shared through a repository can
// use a server without redirecting commands that change data (as $PTM_REMOTE_URL does).
func savedPrimeRemote() (url, tokenFile string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", ""
	}
	dir := filepath.Join(home, ".config", "ptm")
	b, err := os.ReadFile(filepath.Join(dir, "prime-remote"))
	if err != nil {
		return "", ""
	}
	return strings.TrimSpace(string(b)), filepath.Join(dir, "token")
}

func resolvePrimeToken(flagToken, tokenFile string) (string, error) {
	if tok := strings.TrimSpace(flagToken); tok != "" {
		return tok, nil
	}
	if tok := strings.TrimSpace(os.Getenv("PTM_TOKEN")); tok != "" {
		return tok, nil
	}
	return remoteToken(tokenFile)
}

func mcpEndpointURL(base string) string {
	u := strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(u, "/mcp") {
		return u
	}
	return u + "/mcp"
}

// fetchRemoteNext gets ptm_next from a hosted server. notice is any text the server puts
// before the report, ending in a newline.
func fetchRemoteNext(ctx context.Context, baseURL, token, project, cwd string, limit int) (report model.NextReport, notice string, err error) {
	args := map[string]any{
		"limit":   limit,
		"compact": false,
	}
	if project != "" {
		args["project"] = project
	} else if cwd != "" {
		args["cwd"] = cwd
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "ptm_next",
			"arguments": args,
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return model.NextReport{}, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, mcpEndpointURL(baseURL), bytes.NewReader(body))
	if err != nil {
		return model.NextReport{}, "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid remote URL %q: %v", baseURL, err), "")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ptm-prime")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return model.NextReport{}, "", model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("remote ptm prime request failed: %v", err), "")
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return model.NextReport{}, "", err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return model.NextReport{}, "", model.NewAppError(model.ErrCodeUnauthorized, "remote server rejected token (401 Unauthorized)", "Check $PTM_TOKEN / $PTM_REMOTE_TOKEN.")
	}
	if resp.StatusCode >= 400 {
		return model.NextReport{}, "", model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("remote server returned %s: %s", resp.Status, strings.TrimSpace(string(respBytes))), "")
	}

	var rpc struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(respBytes, &rpc); err != nil {
		return model.NextReport{}, "", fmt.Errorf("decode remote MCP response: %w", err)
	}
	if rpc.Error != nil {
		return model.NextReport{}, "", model.NewAppError(model.ErrCodeGeneral, rpc.Error.Message, "")
	}
	if rpc.Result == nil || len(rpc.Result.Content) == 0 {
		return model.NextReport{}, "", model.NewAppError(model.ErrCodeGeneral, "empty result from remote ptm_next", "")
	}
	content := rpc.Result.Content
	for len(content) > 1 && !strings.HasPrefix(strings.TrimSpace(content[0].Text), "{") {
		notice += strings.TrimSpace(content[0].Text) + "\n"
		content = content[1:]
	}
	text := content[0].Text
	if rpc.Result.IsError {
		return model.NextReport{}, "", model.NewAppError(model.ErrCodeGeneral, text, "")
	}
	if err := json.Unmarshal([]byte(text), &report); err != nil {
		return model.NextReport{}, "", fmt.Errorf("decode remote NextReport: %w", err)
	}
	return report, notice, nil
}

func truncateOneLine(s string, max int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if max <= 3 || len(s) <= max {
		return s
	}
	return s[:max-1] + "…"
}

func formatPrimeReport(r model.NextReport, readyLimit int, at time.Time) string {
	if readyLimit <= 0 {
		readyLimit = 5
	}
	var lines []string
	if r.Summary != nil {
		s := r.Summary
		lines = append(lines, fmt.Sprintf("PTM [%s] %s — open:%d ready:%d wip:%d user_blocking:%d stale:%d",
			s.Key, s.Name, s.OpenTasks, s.ReadyAgent, s.InProgressCount, s.UserBlocking, s.NeedsUpdateCount))
	} else if r.ProjectKey != "" {
		lines = append(lines, fmt.Sprintf("PTM [%s]", r.ProjectKey))
	} else {
		lines = append(lines, "PTM")
	}
	// A compaction summary can carry this text forward, so say when it was true.
	lines = append(lines, fmt.Sprintf("Snapshot from %s; it goes out of date. Call ptm_next for the current state.", at.UTC().Format("2006-01-02 15:04 UTC")))
	// Near the top so the line limit below never cuts it.
	lines = append(lines, "Log every task the user gives you in ptm before you start it, even a quick one: ptm_add atomic tasks with acceptance_criteria, file_refs and dependencies, not a placeholder.",
		"Workflow: ptm_add -> ptm_start {task} -> work -> ptm_done {task, resolution, file_refs} (ptm_ask for user decisions).")

	if len(r.Notes) > 0 {
		lines = append(lines, "Pinned notes:")
		max := minInt(len(r.Notes), 4)
		for _, n := range r.Notes[:max] {
			line := "  - " + truncateOneLine(n.Title, 80)
			if n.Body != "" {
				line += " — " + truncateOneLine(n.Body, 60)
			}
			lines = append(lines, line)
		}
	}

	if len(r.BlockingUser) > 0 {
		lines = append(lines, "Blocking user decisions (ask user, resolve with by_user:true):")
		max := minInt(len(r.BlockingUser), 4)
		for _, u := range r.BlockingUser[:max] {
			lines = append(lines, fmt.Sprintf("  - %s [P%d, unblocks:%d] %s", u.Key, u.Priority, len(u.WaitingTasks), truncateOneLine(u.Title, 72)))
		}
	}

	if len(r.NeedsUpdate) > 0 {
		lines = append(lines, "Needs update (refresh before starting):")
		max := minInt(len(r.NeedsUpdate), 3)
		for _, t := range r.NeedsUpdate[:max] {
			lines = append(lines, fmt.Sprintf("  - %s %s", t.Key, truncateOneLine(t.Title, 76)))
		}
	}

	if len(r.InProgress) > 0 {
		lines = append(lines, "In progress:")
		max := minInt(len(r.InProgress), 4)
		for _, t := range r.InProgress[:max] {
			lines = append(lines, fmt.Sprintf("  - %s [P%d] %s", t.Key, t.Priority, truncateOneLine(t.Title, 76)))
		}
	}

	if len(r.DueForReview) > 0 {
		lines = append(lines, "Due for review:")
		max := minInt(len(r.DueForReview), 3)
		for _, t := range r.DueForReview[:max] {
			lines = append(lines, fmt.Sprintf("  - %s (review_after %s) %s", t.Key, t.ReviewAfter, truncateOneLine(t.Title, 64)))
		}
	}

	if len(r.ReadyAgent) > 0 {
		lines = append(lines, "Ready tasks:")
		max := minInt(len(r.ReadyAgent), readyLimit)
		for _, t := range r.ReadyAgent[:max] {
			ub := ""
			if t.UnblocksCount > 0 {
				ub = fmt.Sprintf(", unblocks:%d", t.UnblocksCount)
			}
			lines = append(lines, fmt.Sprintf("  - %s [P%d%s] %s", t.Key, t.Priority, ub, truncateOneLine(t.Title, 72)))
		}
	} else {
		lines = append(lines, "Ready tasks: (none)")
	}

	if len(lines) > maxPrimeLines {
		kept := append([]string{}, lines[:maxPrimeLines-1]...)
		kept = append(kept, fmt.Sprintf("... (%d more lines omitted; run ptm_next)", len(lines)-maxPrimeLines+1))
		lines = kept
	}
	return strings.Join(lines, "\n") + "\n"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (a *App) newSetupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Configure ptm MCP, session hooks, skills, and AGENTS.md for AI coding tools",
		Long:  "Idempotently configures Antigravity, Claude Code, Codex, or all of them to use ptm (MCP server, session hooks, skill, and marked AGENTS.md section).",
	}
	cmd.AddCommand(a.newSetupAllCmd(), a.newSetupAntigravityCmd(), a.newSetupClaudeCmd(), a.newSetupCodexCmd())
	return cmd
}

type setupFlags struct {
	dir    string
	remote string
	token  string
}

func (f *setupFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.dir, "dir", ".", "Target repository directory")
	cmd.Flags().StringVar(&f.remote, "remote", "", "Optional hosted ptm server URL (configures HTTP MCP and remote prime)")
	cmd.Flags().StringVar(&f.token, "token", "", "Optional API token for --remote (defaults to ${PTM_REMOTE_TOKEN} reference)")
}

func (f *setupFlags) effectiveDir() string {
	if strings.TrimSpace(f.dir) == "" {
		return "."
	}
	return f.dir
}

func (f *setupFlags) primeCommand(projKey string, extra ...string) string {
	parts := append([]string{"ptm", "prime"}, extra...)
	if strings.TrimSpace(projKey) != "" {
		parts = append(parts, "-p", strings.TrimSpace(projKey))
	}
	if strings.TrimSpace(f.remote) != "" {
		parts = append(parts, "--remote", strings.TrimSpace(f.remote))
	}
	return strings.Join(parts, " ")
}

// primeProjectFromCommand returns the project a `ptm prime` command pins with
// -p/--project, or "" when the command is not ptm prime or pins none.
func primeProjectFromCommand(cmd string) string {
	fields := strings.Fields(cmd)
	if len(fields) < 2 || fields[0] != "ptm" || fields[1] != "prime" {
		return ""
	}
	for i := 2; i < len(fields); i++ {
		f := fields[i]
		switch {
		case (f == "-p" || f == "--project") && i+1 < len(fields):
			return fields[i+1]
		case strings.HasPrefix(f, "--project="):
			return strings.TrimPrefix(f, "--project=")
		case strings.HasPrefix(f, "-p="):
			return strings.TrimPrefix(f, "-p=")
		case strings.HasPrefix(f, "-p") && len(f) > 2:
			return f[2:]
		}
	}
	return ""
}

// existingPrimeProject reads the ptm prime hooks already in a hooks/settings
// JSON file and returns the project they pin, or "" if none do or the file
// does not exist or cannot be read (the upsert reports read errors itself).
func existingPrimeProject(path string) string {
	root, err := readJSONObjectFile(path)
	if err != nil {
		return ""
	}
	var found string
	var walk func(v any)
	walk = func(v any) {
		if found != "" {
			return
		}
		switch t := v.(type) {
		case map[string]any:
			if cmd, ok := t["command"].(string); ok {
				if p := primeProjectFromCommand(cmd); p != "" {
					found = p
					return
				}
			}
			for _, child := range t {
				walk(child)
			}
		case []any:
			for _, child := range t {
				walk(child)
			}
		}
	}
	walk(root)
	return found
}

// setupProject decides which project the prime hooks in path should pin.
// With no -p, an existing pin is kept; with -p that differs from an existing
// pin, the change is reported. Notes describe either case for the user.
func (a *App) setupProject(path string) (string, []string) {
	requested := strings.TrimSpace(a.ProjectFlag)
	existing := existingPrimeProject(path)
	switch {
	case requested == "" && existing != "":
		return existing, []string{fmt.Sprintf("kept project pin -p %s from the existing hooks in %s (pass -p to change it)", existing, path)}
	case requested != "" && existing != "" && !strings.EqualFold(requested, existing):
		return requested, []string{fmt.Sprintf("changed project pin in %s from -p %s to -p %s", path, existing, requested)}
	}
	return requested, nil
}

func (a *App) runSetupAntigravity(sf setupFlags, mcpConfigPath string, skipMCP bool) (string, []string, []string, error) {
	dir := sf.effectiveDir()
	hooksPath := filepath.Join(dir, ".agents", "hooks.json")
	skillPath := filepath.Join(dir, ".agents", "skills", "ptm", "SKILL.md")
	agentsPath := filepath.Join(dir, "AGENTS.md")
	proj, notes := a.setupProject(hooksPath)
	primeCmd := sf.primeCommand(proj, "--format", "antigravity")

	if err := upsertAntigravityHooks(hooksPath, primeCmd); err != nil {
		return "", nil, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		return "", nil, nil, err
	}
	if err := os.WriteFile(skillPath, []byte(strings.TrimSpace(docs.SkillMD)+"\n"), 0o644); err != nil {
		return "", nil, nil, err
	}
	if err := upsertMarkedSection(agentsPath, agentsStartMarker, agentsEndMarker, strings.TrimSpace(docs.AgentsSnippet)); err != nil {
		return "", nil, nil, err
	}

	files := []string{hooksPath, skillPath, agentsPath}
	if !skipMCP {
		cfgPath := strings.TrimSpace(mcpConfigPath)
		if cfgPath == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", nil, nil, fmt.Errorf("resolve home directory for mcp_config.json: %w", err)
			}
			cfgPath = filepath.Join(home, ".gemini", "config", "mcp_config.json")
		}
		if err := upsertMCPServers(cfgPath, strings.TrimSpace(sf.remote), strings.TrimSpace(sf.token), false); err != nil {
			return "", nil, nil, err
		}
		files = append(files, cfgPath)
	}
	return primeCmd, files, notes, nil
}

func (a *App) runSetupClaude(sf setupFlags) (string, []string, []string, error) {
	dir := sf.effectiveDir()
	mcpPath := filepath.Join(dir, ".mcp.json")
	settingsPath := filepath.Join(dir, ".claude", "settings.json")
	agentsPath := filepath.Join(dir, "AGENTS.md")

	if err := upsertMCPServers(mcpPath, strings.TrimSpace(sf.remote), strings.TrimSpace(sf.token), true); err != nil {
		return "", nil, nil, err
	}
	proj, notes := a.setupProject(settingsPath)
	primeCmd := sf.primeCommand(proj)
	if err := upsertClaudeHooks(settingsPath, primeCmd); err != nil {
		return "", nil, nil, err
	}
	if err := upsertMarkedSection(agentsPath, agentsStartMarker, agentsEndMarker, strings.TrimSpace(docs.AgentsSnippet)); err != nil {
		return "", nil, nil, err
	}
	return primeCmd, []string{mcpPath, settingsPath, agentsPath}, notes, nil
}

func (a *App) runSetupCodex(sf setupFlags) ([]string, error) {
	dir := sf.effectiveDir()
	skillPath := filepath.Join(dir, ".codex", "skills", "ptm", "SKILL.md")
	configPath := filepath.Join(dir, ".codex", "config.toml")
	agentsPath := filepath.Join(dir, "AGENTS.md")

	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		return nil, err
	}
	skillBody := strings.TrimSpace(docs.SkillMD) + "\n"
	if err := os.WriteFile(skillPath, []byte(skillBody), 0o644); err != nil {
		return nil, err
	}

	tomlBlock := codexMCPBlock(strings.TrimSpace(sf.remote), strings.TrimSpace(sf.token))
	if err := upsertMarkedSection(configPath, tomlStartMarker, tomlEndMarker, tomlBlock); err != nil {
		return nil, err
	}
	if err := upsertMarkedSection(agentsPath, agentsStartMarker, agentsEndMarker, strings.TrimSpace(docs.AgentsSnippet)); err != nil {
		return nil, err
	}
	return []string{skillPath, configPath, agentsPath}, nil
}

func (a *App) renderSetupResult(tool, dir, primeCmd string, files, notes []string) error {
	if a.JSONOutput {
		payload := map[string]any{
			"tool":  tool,
			"dir":   dir,
			"files": files,
		}
		if primeCmd != "" {
			payload["prime_command"] = primeCmd
		}
		if len(notes) > 0 {
			payload["notes"] = notes
		}
		return a.printJSON(payload)
	}
	fmt.Fprintf(a.Out, "Configured %s for ptm:\n", tool)
	for _, p := range files {
		fmt.Fprintf(a.Out, "  %s\n", p)
	}
	if primeCmd != "" {
		fmt.Fprintf(a.Out, "Hook command: %s\n", primeCmd)
	}
	for _, n := range notes {
		fmt.Fprintf(a.Out, "Note: %s\n", n)
	}
	return nil
}

func (a *App) newSetupAllCmd() *cobra.Command {
	var sf setupFlags
	var mcpConfigPath string
	var skipMCP bool

	cmd := &cobra.Command{
		Use:   "all",
		Short: "Configure Antigravity, Claude Code, and Codex together",
		Example: `  ptm setup all
  ptm setup all --dir /path/to/repo -p LOW
  ptm setup all --remote https://abc.lambda-url.us-east-1.on.aws`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, agyFiles, agyNotes, err := a.runSetupAntigravity(sf, mcpConfigPath, skipMCP)
			if err != nil {
				return err
			}
			_, claudeFiles, claudeNotes, err := a.runSetupClaude(sf)
			if err != nil {
				return err
			}
			codexFiles, err := a.runSetupCodex(sf)
			if err != nil {
				return err
			}

			seen := map[string]bool{}
			var files []string
			for _, f := range append(append(agyFiles, claudeFiles...), codexFiles...) {
				if !seen[f] {
					seen[f] = true
					files = append(files, f)
				}
			}
			return a.renderSetupResult("all", sf.effectiveDir(), "", files, append(agyNotes, claudeNotes...))
		},
	}

	sf.register(cmd)
	cmd.Flags().StringVar(&mcpConfigPath, "mcp-config", "", "Path to Antigravity mcp_config.json (default ~/.gemini/config/mcp_config.json)")
	cmd.Flags().BoolVar(&skipMCP, "skip-mcp", false, "Skip registering ptm in Antigravity's mcp_config.json")
	return cmd
}

func (a *App) newSetupAntigravityCmd() *cobra.Command {
	var sf setupFlags
	var mcpConfigPath string
	var skipMCP bool

	cmd := &cobra.Command{
		Use:   "antigravity",
		Short: "Configure Antigravity (.agents/hooks.json, .agents/skills/ptm/SKILL.md, AGENTS.md, mcp_config.json)",
		Example: `  ptm setup antigravity
  ptm setup antigravity --dir /path/to/repo -p LOW
  ptm setup antigravity --remote https://abc.lambda-url.us-east-1.on.aws`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			primeCmd, files, notes, err := a.runSetupAntigravity(sf, mcpConfigPath, skipMCP)
			if err != nil {
				return err
			}
			return a.renderSetupResult("antigravity", sf.effectiveDir(), primeCmd, files, notes)
		},
	}

	sf.register(cmd)
	cmd.Flags().StringVar(&mcpConfigPath, "mcp-config", "", "Path to Antigravity mcp_config.json (default ~/.gemini/config/mcp_config.json)")
	cmd.Flags().BoolVar(&skipMCP, "skip-mcp", false, "Skip registering ptm in mcp_config.json")
	return cmd
}

func (a *App) newSetupClaudeCmd() *cobra.Command {
	var sf setupFlags
	cmd := &cobra.Command{
		Use:   "claude",
		Short: "Configure Claude Code (.mcp.json, .claude/settings.json hooks, AGENTS.md)",
		Example: `  ptm setup claude
  ptm setup claude --dir /path/to/repo -p LOW
  ptm setup claude --remote https://abc.lambda-url.us-east-1.on.aws`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			primeCmd, files, notes, err := a.runSetupClaude(sf)
			if err != nil {
				return err
			}
			return a.renderSetupResult("claude", sf.effectiveDir(), primeCmd, files, notes)
		},
	}
	sf.register(cmd)
	return cmd
}

func (a *App) newSetupCodexCmd() *cobra.Command {
	var sf setupFlags
	cmd := &cobra.Command{
		Use:   "codex",
		Short: "Configure Codex (.codex/skills/ptm/SKILL.md, .codex/config.toml, AGENTS.md)",
		Example: `  ptm setup codex
  ptm setup codex --dir /path/to/repo`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			files, err := a.runSetupCodex(sf)
			if err != nil {
				return err
			}
			return a.renderSetupResult("codex", sf.effectiveDir(), "", files, nil)
		},
	}
	sf.register(cmd)
	return cmd
}

func codexMCPBlock(remoteURL, token string) string {
	if remoteURL == "" {
		return `[mcp_servers.ptm]
command = "ptm"
args = ["mcp"]`
	}
	lines := []string{
		"[mcp_servers.ptm]",
		fmt.Sprintf("url = %q", mcpEndpointURL(remoteURL)),
	}
	if token != "" {
		lines = append(lines, fmt.Sprintf("http_headers = { Authorization = %q }", "Bearer "+token))
	} else {
		lines = append(lines, `bearer_token_env_var = "PTM_REMOTE_TOKEN"`)
	}
	return strings.Join(lines, "\n")
}

func readJSONObjectFile(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid JSON in %s: %v", path, err), "")
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func writeJSONObjectFile(path string, data map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func upsertMCPServers(path, remoteURL, token string, includeHTTPType bool) error {
	root, err := readJSONObjectFile(path)
	if err != nil {
		return err
	}
	servers, _ := root["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if remoteURL != "" {
		authVal := "Bearer ${PTM_REMOTE_TOKEN}"
		if token != "" {
			authVal = "Bearer " + token
		}
		entry := map[string]any{
			"url": mcpEndpointURL(remoteURL),
			"headers": map[string]any{
				"Authorization": authVal,
			},
		}
		if includeHTTPType {
			entry["type"] = "http"
		}
		servers["ptm"] = entry
	} else {
		servers["ptm"] = map[string]any{
			"command": "ptm",
			"args":    []string{"mcp"},
		}
	}
	root["mcpServers"] = servers
	return writeJSONObjectFile(path, root)
}

func upsertAntigravityHooks(path, primeCmd string) error {
	root, err := readJSONObjectFile(path)
	if err != nil {
		return err
	}
	root["ptm"] = map[string]any{
		"SessionStart": []any{
			map[string]any{
				"type":    "command",
				"command": primeCmd,
				"timeout": 10,
			},
		},
	}
	return writeJSONObjectFile(path, root)
}

func upsertClaudeHooks(path, primeCmd string) error {
	root, err := readJSONObjectFile(path)
	if err != nil {
		return err
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		hooksMap = map[string]any{}
	}
	for _, event := range []string{"SessionStart", "PreCompact"} {
		hooksMap[event] = upsertClaudeEventHook(hooksMap[event], primeCmd)
	}
	root["hooks"] = hooksMap
	return writeJSONObjectFile(path, root)
}

func upsertClaudeEventHook(existing any, primeCmd string) []any {
	entries, _ := existing.([]any)
	out := make([]any, 0, len(entries)+1)
	found := false
	for _, rawEntry := range entries {
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			out = append(out, rawEntry)
			continue
		}
		hookList, _ := entry["hooks"].([]any)
		updated := false
		for i, rawHook := range hookList {
			h, ok := rawHook.(map[string]any)
			if !ok {
				continue
			}
			cmd, _ := h["command"].(string)
			if h["type"] == "command" && (cmd == "ptm prime" || strings.HasPrefix(cmd, "ptm prime ")) {
				h["command"] = primeCmd
				hookList[i] = h
				updated = true
				found = true
			}
		}
		if updated {
			entry["hooks"] = hookList
		}
		out = append(out, entry)
	}
	if !found {
		out = append(out, map[string]any{
			"matcher": "",
			"hooks": []any{
				map[string]any{
					"type":    "command",
					"command": primeCmd,
				},
			},
		})
	}
	return out
}

func upsertMarkedSection(path, startMarker, endMarker, body string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	block := startMarker + "\n" + strings.TrimSpace(body) + "\n" + endMarker

	existingBytes, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return os.WriteFile(path, []byte(block+"\n"), 0o644)
		}
		return err
	}
	existing := string(existingBytes)
	startIdx := strings.Index(existing, startMarker)
	endIdx := strings.Index(existing, endMarker)
	var next string
	if startIdx >= 0 && endIdx > startIdx {
		afterEnd := endIdx + len(endMarker)
		next = existing[:startIdx] + block + existing[afterEnd:]
		if !strings.HasSuffix(next, "\n") {
			next += "\n"
		}
	} else if strings.TrimSpace(existing) == "" {
		next = block + "\n"
	} else {
		next = strings.TrimRight(existing, "\n") + "\n\n" + block + "\n"
	}
	return os.WriteFile(path, []byte(next), 0o644)
}
