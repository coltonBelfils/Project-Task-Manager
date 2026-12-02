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
	var remoteURL, token, tokenFile string

	cmd := &cobra.Command{
		Use:   "prime",
		Short: "Print a compact plain-text project orientation for agent hooks (<= 40 lines)",
		Long: `Outputs a concise summary of pinned notes, blocking user decisions, stale tasks,
in-progress work, and top ready tasks sized for SessionStart / PreCompact hook injection.
With --remote ($PTM_REMOTE_URL), fetches ptm_next from a hosted MCP HTTP server.`,
		Example: `  ptm prime
  ptm prime -p LOW
  ptm prime --remote https://example.lambda-url.us-east-1.on.aws`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if limit <= 0 {
				limit = 5
			}
			url := strings.TrimSpace(remoteURL)
			if url == "" {
				url = strings.TrimSpace(os.Getenv("PTM_REMOTE_URL"))
			}

			var report model.NextReport
			if url != "" {
				tok, err := resolvePrimeToken(token, tokenFile)
				if err != nil {
					return err
				}
				projKey := strings.TrimSpace(a.ProjectFlag)
				cwd, _ := os.Getwd()
				report, err = fetchRemoteNext(cmd.Context(), url, tok, projKey, cwd, limit)
				if err != nil {
					return err
				}
			} else {
				st, err := a.ensureStore()
				if err != nil {
					return err
				}
				projKey := a.optionalProjectKey(cmd.Context())
				if projKey == "" {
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

			if a.JSONOutput {
				return a.printJSON(report)
			}
			fmt.Fprint(a.Out, formatPrimeReport(report, limit))
			return nil
		},
	}

	cmd.Flags().IntVar(&limit, "limit", 5, "Maximum ready tasks to show")
	cmd.Flags().StringVar(&remoteURL, "remote", "", "Hosted ptm MCP server base URL (default $PTM_REMOTE_URL)")
	cmd.Flags().StringVar(&token, "token", "", "API token for --remote (default $PTM_TOKEN / $PTM_REMOTE_TOKEN)")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "File holding API token for --remote (default $PTM_REMOTE_TOKEN_FILE)")
	return cmd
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

func fetchRemoteNext(ctx context.Context, baseURL, token, project, cwd string, limit int) (model.NextReport, error) {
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
		return model.NextReport{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, mcpEndpointURL(baseURL), bytes.NewReader(body))
	if err != nil {
		return model.NextReport{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid remote URL %q: %v", baseURL, err), "")
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return model.NextReport{}, model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("remote ptm prime request failed: %v", err), "")
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return model.NextReport{}, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return model.NextReport{}, model.NewAppError(model.ErrCodeUnauthorized, "remote server rejected token (401 Unauthorized)", "Check $PTM_TOKEN / $PTM_REMOTE_TOKEN.")
	}
	if resp.StatusCode >= 400 {
		return model.NextReport{}, model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("remote server returned %s: %s", resp.Status, strings.TrimSpace(string(respBytes))), "")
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
		return model.NextReport{}, fmt.Errorf("decode remote MCP response: %w", err)
	}
	if rpc.Error != nil {
		return model.NextReport{}, model.NewAppError(model.ErrCodeGeneral, rpc.Error.Message, "")
	}
	if rpc.Result == nil || len(rpc.Result.Content) == 0 {
		return model.NextReport{}, model.NewAppError(model.ErrCodeGeneral, "empty result from remote ptm_next", "")
	}
	text := rpc.Result.Content[0].Text
	if rpc.Result.IsError {
		return model.NextReport{}, model.NewAppError(model.ErrCodeGeneral, text, "")
	}
	var report model.NextReport
	if err := json.Unmarshal([]byte(text), &report); err != nil {
		return model.NextReport{}, fmt.Errorf("decode remote NextReport: %w", err)
	}
	return report, nil
}

func truncateOneLine(s string, max int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if max <= 3 || len(s) <= max {
		return s
	}
	return s[:max-1] + "…"
}

func formatPrimeReport(r model.NextReport, readyLimit int) string {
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

	lines = append(lines, "Workflow: ptm_start {task} -> work -> ptm_done {task, resolution, file_refs} (ptm_ask for user decisions).")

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
		Long:  "Idempotently configures Claude Code or Codex to use ptm (MCP server, SessionStart/PreCompact prime hooks, skill, and marked AGENTS.md section).",
	}
	cmd.AddCommand(a.newSetupClaudeCmd(), a.newSetupCodexCmd())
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

func (f *setupFlags) primeCommand(projKey string) string {
	parts := []string{"ptm", "prime"}
	if strings.TrimSpace(projKey) != "" {
		parts = append(parts, "-p", strings.TrimSpace(projKey))
	}
	if strings.TrimSpace(f.remote) != "" {
		parts = append(parts, "--remote", strings.TrimSpace(f.remote))
	}
	return strings.Join(parts, " ")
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
			dir := sf.dir
			if strings.TrimSpace(dir) == "" {
				dir = "."
			}
			mcpPath := filepath.Join(dir, ".mcp.json")
			settingsPath := filepath.Join(dir, ".claude", "settings.json")
			agentsPath := filepath.Join(dir, "AGENTS.md")

			if err := upsertClaudeMCP(mcpPath, strings.TrimSpace(sf.remote), strings.TrimSpace(sf.token)); err != nil {
				return err
			}
			primeCmd := sf.primeCommand(a.ProjectFlag)
			if err := upsertClaudeHooks(settingsPath, primeCmd); err != nil {
				return err
			}
			if err := upsertMarkedSection(agentsPath, agentsStartMarker, agentsEndMarker, strings.TrimSpace(docs.AgentsSnippet)); err != nil {
				return err
			}

			files := []string{mcpPath, settingsPath, agentsPath}
			if a.JSONOutput {
				return a.printJSON(map[string]any{
					"tool":          "claude",
					"dir":           dir,
					"prime_command": primeCmd,
					"files":         files,
				})
			}
			fmt.Fprintf(a.Out, "Configured Claude Code for ptm:\n")
			for _, p := range files {
				fmt.Fprintf(a.Out, "  %s\n", p)
			}
			return nil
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
			dir := sf.dir
			if strings.TrimSpace(dir) == "" {
				dir = "."
			}
			skillPath := filepath.Join(dir, ".codex", "skills", "ptm", "SKILL.md")
			configPath := filepath.Join(dir, ".codex", "config.toml")
			agentsPath := filepath.Join(dir, "AGENTS.md")

			if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
				return err
			}
			skillBody := strings.TrimSpace(docs.SkillMD) + "\n"
			if err := os.WriteFile(skillPath, []byte(skillBody), 0o644); err != nil {
				return err
			}

			tomlBlock := codexMCPBlock(strings.TrimSpace(sf.remote), strings.TrimSpace(sf.token))
			if err := upsertMarkedSection(configPath, tomlStartMarker, tomlEndMarker, tomlBlock); err != nil {
				return err
			}
			if err := upsertMarkedSection(agentsPath, agentsStartMarker, agentsEndMarker, strings.TrimSpace(docs.AgentsSnippet)); err != nil {
				return err
			}

			files := []string{skillPath, configPath, agentsPath}
			if a.JSONOutput {
				return a.printJSON(map[string]any{
					"tool":  "codex",
					"dir":   dir,
					"files": files,
				})
			}
			fmt.Fprintf(a.Out, "Configured Codex for ptm:\n")
			for _, p := range files {
				fmt.Fprintf(a.Out, "  %s\n", p)
			}
			return nil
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

func upsertClaudeMCP(path, remoteURL, token string) error {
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
		servers["ptm"] = map[string]any{
			"type": "http",
			"url":  mcpEndpointURL(remoteURL),
			"headers": map[string]any{
				"Authorization": authVal,
			},
		}
	} else {
		servers["ptm"] = map[string]any{
			"command": "ptm",
			"args":    []string{"mcp"},
		}
	}
	root["mcpServers"] = servers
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
