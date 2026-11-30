package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"ptm/internal/model"
	"ptm/internal/store"
)

func (a *App) newNextCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "next",
		Short: "Recommended next actions for an AI agent (ready work, blocking user questions, stale tasks)",
		Long: `Primary entry point for AI agent sessions. Surfaces:
  1. Blocking user tasks/decisions (present these to the user!)
  2. Tasks flagged needs_update (refresh before implementing)
  3. In-progress tasks
  4. Top ready atomic agent tasks sorted by critical-path impact and priority`,
		Example: `  ptm next --json
  ptm next --all-projects`,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projKey := ""
			if !a.AllProjects {
				projKey, err = a.resolveProjectKey(cmd.Context())
				if err != nil {
					return err
				}
			}
			report, err := st.GetNext(cmd.Context(), projKey, a.AllProjects, limit)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(report)
			}
			a.renderNextReport(report)
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 10, "Maximum tasks per section")
	return cmd
}

func (a *App) newReadyCmd() *cobra.Command {
	var ownerStr, underRef, diffStr string
	var includeStale, includeComposite bool

	cmd := &cobra.Command{
		Use:   "ready",
		Short: "List unblocked actionable leaf tasks",
		Example: `  ptm ready --for agent
  ptm ready --under LOW-10 --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projKey := a.optionalProjectKey(cmd.Context())
			if !a.AllProjects && projKey == "" && strings.TrimSpace(underRef) == "" {
				projKey, err = a.resolveProjectKey(cmd.Context())
				if err != nil {
					return err
				}
			}
			if a.AllProjects {
				projKey = ""
			}
			opts := store.ReadyOptions{
				ProjectKey:       projKey,
				AllProjects:      a.AllProjects,
				UnderRef:         underRef,
				IncludeStale:     includeStale,
				IncludeComposite: includeComposite,
			}
			if cmd.Flags().Changed("for") {
				o := model.OwnerRole(ownerStr)
				if !o.Valid() {
					return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid owner %q", ownerStr), "Valid: agent, user.")
				}
				opts.OwnerRole = &o
			}
			if cmd.Flags().Changed("difficulty") {
				d, err := model.NormalizeDifficulty(diffStr)
				if err != nil {
					return err
				}
				opts.Difficulty = &d
			}
			tasks, err := st.GetReady(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(tasks)
			}
			a.renderTaskList(tasks)
			return nil
		},
	}
	cmd.Flags().StringVar(&ownerStr, "for", "", "Filter by owner: agent|user")
	cmd.Flags().StringVar(&diffStr, "difficulty", "", "Filter by difficulty: trivial|easy|medium|hard|expert|none")
	cmd.Flags().StringVar(&underRef, "under", "", "Restrict to descendants under a parent task key")
	cmd.Flags().BoolVar(&includeStale, "include-stale", false, "Include tasks flagged needs_update")
	cmd.Flags().BoolVar(&includeComposite, "include-parents", false, "Include composite parent tasks")
	return cmd
}

func (a *App) newUserQueueCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "user-queue",
		Aliases: []string{"inbox"},
		Short:   "List open unblocked for:user tasks & decisions sorted by downstream impact",
		Long:    "Shows all tasks assigned to the user that are ready for input/action, ranked by how many downstream tasks they unblock.",
		Example: `  ptm user-queue --json
  ptm inbox --all-projects`,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projKey := ""
			if !a.AllProjects {
				projKey, err = a.resolveProjectKey(cmd.Context())
				if err != nil {
					return err
				}
			}
			items, err := st.GetUserQueue(cmd.Context(), projKey, a.AllProjects)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(items)
			}
			if len(items) == 0 {
				fmt.Fprintln(a.Out, "User queue is empty.")
				return nil
			}
			for _, u := range items {
				var waitKeys []string
				for _, w := range u.WaitingTasks {
					waitKeys = append(waitKeys, w.Key)
				}
				fmt.Fprintf(a.Out, "[%s] %-8s %s (P%d, unblocks:%d", strings.ToUpper(string(u.Kind)), u.Key, u.Title, u.Priority, len(waitKeys))
				if len(waitKeys) > 0 {
					fmt.Fprintf(a.Out, " -> %s", strings.Join(waitKeys, ","))
				}
				fmt.Fprintln(a.Out, ")")
				if u.Description != "" {
					fmt.Fprintf(a.Out, "    %s\n", u.Description)
				}
			}
			return nil
		},
	}
}

func (a *App) newSearchCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "search <query>",
		Short: "Full-text search across task titles, descriptions, resolutions, and keys",
		Example: `  ptm search "arena" --json
  ptm search LOW-42`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projKey := ""
			if !a.AllProjects {
				projKey, err = a.resolveProjectKey(cmd.Context())
				if err != nil {
					return err
				}
			}
			tasks, err := st.Search(cmd.Context(), projKey, a.AllProjects, args[0])
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(tasks)
			}
			a.renderTaskList(tasks)
			return nil
		},
	}
}

func (a *App) newStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show compact project health summary",
		Example: `  ptm status
  ptm status --all-projects --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			if a.AllProjects {
				projs, err := st.ListProjects(cmd.Context(), false)
				if err != nil {
					return err
				}
				if a.JSONOutput {
					return a.printJSON(projs)
				}
				a.renderProjectSummaries(projs)
				return nil
			}
			projKey, err := a.resolveProjectKey(cmd.Context())
			if err != nil {
				return err
			}
			sum, err := st.GetProject(cmd.Context(), projKey)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(sum)
			}
			a.renderProjectSummaries([]model.ProjectSummary{sum})
			return nil
		},
	}
}

func (a *App) newLintCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "lint",
		Short:   "Audit task graph for non-atomic tasks, cancelled deps, stale items, and missing user context",
		Example: `  ptm lint --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projKey := ""
			if !a.AllProjects {
				projKey, err = a.resolveProjectKey(cmd.Context())
				if err != nil {
					return err
				}
			}
			issues, err := st.Lint(cmd.Context(), projKey, a.AllProjects)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(issues)
			}
			if len(issues) == 0 {
				fmt.Fprintln(a.Out, "Lint passed: no issues found.")
				return nil
			}
			for _, is := range issues {
				fmt.Fprintf(a.Out, "[%s] %s (%s): %s\n", strings.ToUpper(is.Severity), is.TaskKey, is.Code, is.Message)
				if is.Hint != "" {
					fmt.Fprintf(a.Out, "  Hint: %s\n", is.Hint)
				}
			}
			return nil
		},
	}
}
