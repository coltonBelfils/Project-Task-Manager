package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"ptm/docs"
	"ptm/internal/model"
)

func (a *App) newGuideCmd() *cobra.Command {
	var topic string
	cmd := &cobra.Command{
		Use:     "guide",
		Aliases: []string{"agent-guide"},
		Short:   "Print comprehensive AI agent documentation for using ptm",
		Long:    "Outputs the full operational manual for AI agents, or a focused section via --topic.",
		Example: `  ptm guide
  ptm guide --topic user-tasks
  ptm guide --topic needs-update --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			content, err := selectGuideTopic(topic)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(map[string]any{
					"topic":   topic,
					"content": content,
				})
			}
			fmt.Fprintln(a.Out, content)
			return nil
		},
	}
	cmd.Flags().StringVar(&topic, "topic", "", "Focused topic: workflow|user-tasks|needs-update|relations|atomicity|json|projects|mcp")
	return cmd
}

func selectGuideTopic(topic string) (string, error) {
	content, ok := docs.SelectGuideTopic(topic)
	if !ok {
		return "", model.NewAppError(
			model.ErrCodeValidation,
			fmt.Sprintf("unknown guide topic %q", topic),
			fmt.Sprintf("Valid topics: %s.", strings.Join(docs.GuideTopics, ", ")),
		)
	}
	return content, nil
}

func (a *App) newSchemaCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "schema",
		Short:   "Emit machine-readable JSON schema of ptm commands, fields, enums, and exit codes",
		Example: `  ptm schema`,
		RunE: func(cmd *cobra.Command, args []string) error {
			root := a.NewRootCmd()
			type cmdSchema struct {
				Use     string   `json:"use"`
				Aliases []string `json:"aliases,omitempty"`
				Short   string   `json:"short"`
			}
			var cmds []cmdSchema
			var walk func(c *cobra.Command, prefix string)
			walk = func(c *cobra.Command, prefix string) {
				for _, sub := range c.Commands() {
					if sub.Hidden {
						continue
					}
					use := sub.Use
					if prefix != "" {
						use = prefix + " " + use
					}
					cmds = append(cmds, cmdSchema{
						Use:     use,
						Aliases: sub.Aliases,
						Short:   sub.Short,
					})
					if sub.HasSubCommands() {
						name := sub.Name()
						if prefix != "" {
							name = prefix + " " + name
						}
						walk(sub, name)
					}
				}
			}
			walk(root, "")

			schema := map[string]any{
				"cli":      "ptm",
				"commands": cmds,
				"enums": map[string]any{
					"kind":          model.ValidKinds,
					"status":        model.ValidStatuses,
					"owner_role":    []model.OwnerRole{model.OwnerAgent, model.OwnerUser},
					"priority":      []int{0, 1, 2, 3},
					"difficulty":    model.ValidDifficulties,
					"relation_type": model.ValidRelationTypes,
					"stale_source":  []model.StaleSource{model.StaleDirect, model.StalePropagated},
				},
				"exit_codes": map[int]string{
					model.ExitOK:         "success",
					model.ExitGeneral:    "internal/general error",
					model.ExitValidation: "invalid arguments or validation error",
					model.ExitNotFound:   "project or task not found",
					model.ExitConflict:   "dependency cycle, duplicate key, or version conflict",
					model.ExitGuardrail:  "workflow guardrail (user task, needs_update, composite parent, or blocked)",
					model.ExitPermission: "authentication or permission (UNAUTHORIZED, ACCESS_DENIED)",
				},
			}
			return a.printJSON(schema)
		},
	}
}

func (a *App) newInitAgentDocsCmd() *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "init-agent-docs",
		Short: "Generate drop-in AGENTS.md snippet or SKILL.md for a repository",
		Example: `  ptm init-agent-docs --format agents-md
  ptm init-agent-docs --format skill`,
		RunE: func(cmd *cobra.Command, args []string) error {
			f := strings.ToLower(strings.TrimSpace(format))
			var content string
			switch f {
			case "", "agents-md", "agents":
				content = agentsMDSnippet
			case "skill", "skill-md":
				content = skillMDSnippet
			default:
				return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown format %q", format), "Use --format agents-md or --format skill.")
			}
			if a.JSONOutput {
				return a.printJSON(map[string]any{"format": f, "content": content})
			}
			fmt.Fprintln(a.Out, content)
			return nil
		},
	}
	cmd.Flags().StringVar(&format, "format", "agents-md", "Output format: agents-md|skill")
	return cmd
}

const agentsMDSnippet = `## Project Task Tracking (ptm)

This repository uses ` + "`ptm`" + ` as its task & dependency source of truth.
- **Always use the ` + "`ptm`" + ` MCP server (` + "`ptm_*`" + ` tools)** instead of running ` + "`ptm`" + ` in the shell (workspace sandboxes block direct CLI access to ` + "`~/.local/share/ptm/ptm.db`" + `). Pass ` + "`project`" + ` or ` + "`cwd`" + ` on project-scoped calls, and fall back to the ` + "`ptm`" + ` CLI (` + "`--json`" + `) only if no MCP server is configured.
- Call ` + "`ptm_guide`" + ` for the full manual and ` + "`ptm_next`" + ` at the start of each session.
- Always load ` + "`ptm_context`" + ` before working on a task, call ` + "`ptm_start`" + ` when starting, and ` + "`ptm_done`" + ` when finished.
- Never execute or close ` + "`for: user`" + ` tasks yourself: present them clearly to the user and record answers via ` + "`ptm_resolve`" + ` (` + "`by_user: true`" + `, ` + "`resolution: \"...\"`" + `; ` + "`ptm_user_queue`" + ` lists them).
- When code changes invalidate planned tasks, call ` + "`ptm_flag_update`" + ` with ` + "`reason`" + ` (recursively flags all subtasks).`

const skillMDSnippet = `---
name: ptm-task-manager
description: Use the ptm MCP server (ptm_* tools) to read, plan, decompose, and update atomic tasks, dependencies, user decisions, and needs_update flags in this project.
---

# ptm Task Management Skill

Use the ` + "`ptm`" + ` MCP server (` + "`ptm_*`" + ` tools, passing ` + "`project`" + ` or ` + "`cwd`" + `) rather than running ` + "`ptm`" + ` in the shell (fall back to the CLI with ` + "`--json`" + ` only if MCP is unavailable).

1. Orient at session start: call ` + "`ptm_status`" + ` and ` + "`ptm_next`" + `.
2. If ` + "`blocking_user`" + ` items exist, present them to the user and record answers with ` + "`ptm_resolve`" + ` (` + "`by_user: true`" + `, ` + "`resolution: \"...\"`" + `).
3. Before coding a task, call ` + "`ptm_context`" + ` and ` + "`ptm_start`" + `.
4. Keep tasks atomic (` + "`ptm_split`" + ` with ` + "`chain: true`" + `).
5. When code changes invalidate planned tasks, call ` + "`ptm_flag_update`" + ` with ` + "`reason`" + `.
6. When finished, call ` + "`ptm_done`" + ` with ` + "`resolution`" + `.
`
