package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"ptm/docs"
	"ptm/internal/model"
)

func (a *App) newGuideCmd() *cobra.Command {
	var topic string
	cmd := &cobra.Command{
		Use:     "guide",
		Aliases: []string{"agent-guide"},
		Short:   "Print the AI agent guide for using ptm",
		Long:    "Outputs the core agent guide, a focused topic via --topic, or the whole manual with --topic all.",
		Example: `  ptm guide
  ptm guide --topic user
  ptm guide --topic staleness --json
  ptm guide --topic all`,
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
	cmd.Flags().StringVar(&topic, "topic", "", "Topic: "+strings.Join(docs.GuideTopics, "|"))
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

type flagSchema struct {
	Name      string `json:"name"`
	Shorthand string `json:"shorthand,omitempty"`
	Type      string `json:"type"`
	Default   string `json:"default,omitempty"`
	Usage     string `json:"usage"`
}

func flagSchemas(fs *pflag.FlagSet) []flagSchema {
	var out []flagSchema
	fs.VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Name == "help" {
			return
		}
		def := f.DefValue
		if def == "false" || def == "[]" {
			def = ""
		}
		out = append(out, flagSchema{Name: f.Name, Shorthand: f.Shorthand, Type: f.Value.Type(), Default: def, Usage: f.Usage})
	})
	return out
}

func (a *App) newSchemaCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "schema",
		Short:   "Emit machine-readable JSON schema of ptm commands, fields, enums, and exit codes",
		Example: `  ptm schema`,
		RunE: func(cmd *cobra.Command, args []string) error {
			root := a.NewRootCmd()
			type cmdSchema struct {
				Use     string       `json:"use"`
				Aliases []string     `json:"aliases,omitempty"`
				Short   string       `json:"short"`
				Flags   []flagSchema `json:"flags,omitempty"`
			}
			errorCodes := map[string]int{}
			for _, code := range model.ErrorCodes {
				errorCodes[code] = model.ExitCodeFor(model.NewAppError(code, "", ""))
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
						Flags:   flagSchemas(sub.LocalNonPersistentFlags()),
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
				"cli":          "ptm",
				"commands":     cmds,
				"global_flags": flagSchemas(root.PersistentFlags()),
				"error_codes":  errorCodes, // code -> exit code
				"enums": map[string]any{
					"kind":              model.ValidKinds,
					"status":            model.ValidStatuses,
					"effective_state":   model.ValidEffectiveStates,
					"owner_role":        []model.OwnerRole{model.OwnerAgent, model.OwnerUser},
					"priority":          []int{0, 1, 2, 3},
					"difficulty":        model.ValidDifficulties,
					"file_scope_policy": model.ValidFileScopePolicies,
					"relation_type":     model.ValidRelationTypes,
					"stale_source":      []model.StaleSource{model.StaleDirect, model.StalePropagated},
					"wait_kind":         model.ValidWaitKinds,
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
				content = strings.TrimSpace(docs.AgentsSnippet)
			case "skill", "skill-md":
				content = strings.TrimSpace(docs.SkillMD)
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
