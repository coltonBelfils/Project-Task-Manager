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
	cmd.Flags().StringVar(&topic, "topic", "", "Focused topic: workflow|user-tasks|needs-update|relations|atomicity|json|projects")
	return cmd
}

func selectGuideTopic(topic string) (string, error) {
	t := strings.ToLower(strings.TrimSpace(topic))
	if t == "" {
		return docs.AgentGuide, nil
	}
	sectionMap := map[string]string{
		"projects":     "## 1. Mental Model",
		"relations":    "## 1. Mental Model",
		"workflow":     "## 2. Recommended Agent Session Loop",
		"user-tasks":   "## 3. Handling `for: user` Tasks & Decisions",
		"needs-update": "## 4. Handling `needs_update` Staleness",
		"atomicity":    "## 5. Atomicity Best Practices",
		"json":         "## 6. JSON Envelope & Exit Codes",
	}
	header, ok := sectionMap[t]
	if !ok {
		return "", model.NewAppError(
			model.ErrCodeValidation,
			fmt.Sprintf("unknown guide topic %q", topic),
			"Valid topics: workflow, user-tasks, needs-update, relations, atomicity, json, projects.",
		)
	}
	idx := strings.Index(docs.AgentGuide, header)
	if idx < 0 {
		return docs.AgentGuide, nil
	}
	rest := docs.AgentGuide[idx:]
	// Slice until next top-level `## ` heading.
	if next := strings.Index(rest[len(header):], "\n## "); next >= 0 {
		rest = rest[:len(header)+next]
	}
	return strings.TrimSpace(rest), nil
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
- Run ` + "`ptm guide`" + ` for the full CLI manual and ` + "`ptm next --json`" + ` at the start of each session.
- Always load ` + "`ptm context <KEY> --json`" + ` before working on a task.
- Never execute or close ` + "`for: user`" + ` tasks yourself: present them clearly to the user and record answers via ` + "`ptm resolve <KEY> --by-user --resolution \"...\"`" + `.
- When code changes invalidate planned tasks, run ` + "`ptm flag-update <KEY> --reason \"...\"`" + ` (recursively flags all subtasks).`

const skillMDSnippet = `---
name: ptm-task-manager
description: Use ptm CLI to read, plan, decompose, and update atomic tasks, dependencies, user decisions, and needs_update flags in this project.
---

# ptm Task Management Skill

1. Orient at session start: ` + "`ptm status --json && ptm next --json`" + `
2. If ` + "`blocking_user`" + ` items exist, present them to the user and record answers with ` + "`ptm resolve <KEY> --by-user --resolution \"...\"`" + `.
3. Before coding a task, load ` + "`ptm context <KEY> --json`" + ` and run ` + "`ptm start <KEY>`" + `.
4. Keep tasks atomic (` + "`ptm split <KEY> --into ... --chain`" + `).
5. When code changes invalidate planned tasks, run ` + "`ptm flag-update <KEY> --reason \"...\"`" + `.
6. When finished, run ` + "`ptm done <KEY> --resolution \"...\"`" + `.
`
