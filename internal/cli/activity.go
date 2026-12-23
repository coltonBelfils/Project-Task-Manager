package cli

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"ptm/internal/model"
)

func (a *App) newActivityCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "activity",
		Short: "Show the activity log, newest first",
		Example: `  ptm activity
  ptm activity --limit 100 --json
  ptm --all-projects activity`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if limit < 1 || limit > 200 {
				return model.NewAppError(model.ErrCodeValidation, "--limit must be between 1 and 200", "")
			}
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			var projKey string
			if !a.AllProjects {
				if projKey, err = a.resolveProjectKey(cmd.Context()); err != nil {
					return err
				}
			}
			events, err := st.ListActivity(cmd.Context(), projKey, a.AllProjects, limit)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(events)
			}
			if len(events) == 0 && !a.Quiet {
				fmt.Fprintln(a.Out, "No activity.")
			}
			for _, ev := range events {
				subject := ev.TaskKey
				if subject == "" {
					subject = ev.ProjectKey
				}
				if a.Quiet {
					fmt.Fprintln(a.Out, subject)
					continue
				}
				actor := ev.ActorRole
				if ev.ActorName != "" {
					actor += ":" + ev.ActorName
				}
				line := fmt.Sprintf("%s  %-10s %-22s %s", ev.CreatedAt, subject, ev.Action, actor)
				if b, err := json.Marshal(ev.Payload); err == nil && len(b) > 2 && string(b) != "null" {
					line += "  " + truncateOneLine(string(b), 100)
				}
				fmt.Fprintln(a.Out, strings.TrimRight(line, " "))
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum entries (1-200)")
	return cmd
}

func truncateOneLine(s string, max int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if max <= 3 || len(s) <= max {
		return s
	}
	return s[:max-1] + "…"
}
