package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

func (a *App) newFlagUpdateCmd() *cobra.Command {
	var reason string
	var includeDone, cascadeDeps bool

	cmd := &cobra.Command{
		Use:     "flag-update <id> --reason \"...\"",
		Aliases: []string{"mark-stale", "needs-update"},
		Short:   "Mark a task and all its children recursively as needs_update",
		Long: `Flags <id> as needs_update (direct) and recursively flags all non-terminal child subtasks
(propagated, preserving any pre-existing direct flags). Use when code changes invalidate planned implementations.`,
		Example: `  ptm flag-update LOW-30 --reason "Arena moved to std/core/arena.ll"
  ptm flag-update LOW-30 --reason "ABI changed" --cascade-dependents`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			res, err := st.FlagNeedsUpdate(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], reason, includeDone, cascadeDeps, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(res)
			}
			if a.Quiet {
				for _, k := range res.FlaggedKeys {
					fmt.Fprintln(a.Out, k)
				}
				return nil
			}
			fmt.Fprintf(a.Out, "Flagged %d task(s) as needs_update (origin %s): %s\n",
				len(res.FlaggedKeys), res.RootKey, strings.Join(res.FlaggedKeys, ", "))
			if len(res.AlreadyDirectKeys) > 0 {
				fmt.Fprintf(a.Out, "Preserved existing direct flags on: %s\n", strings.Join(res.AlreadyDirectKeys, ", "))
			}
			if len(res.ImpactedDependents) > 0 {
				var keys []string
				for _, d := range res.ImpactedDependents {
					keys = append(keys, d.Key)
				}
				fmt.Fprintf(a.Out, "Downstream dependents potentially affected: %s\n", strings.Join(keys, ", "))
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&reason, "reason", "", "Why code changes require updating this task tree (required)")
	cmd.Flags().BoolVar(&includeDone, "include-done", false, "Also flag already-completed descendants")
	cmd.Flags().BoolVar(&cascadeDeps, "cascade-dependents", false, "Also flag transitive downstream dependents")
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}

func (a *App) newClearUpdateCmd() *cobra.Command {
	var recursive, forceAll bool
	var note string

	cmd := &cobra.Command{
		Use:   "clear-update <id>",
		Short: "Clear needs_update after refreshing a task's implementation plan",
		Long: `Clears the needs_update flag on <id>. With --recursive, also clears descendants whose flag
originated from <id> (preserving independent direct flags on children unless --force-all is set).`,
		Example: `  ptm clear-update LOW-30 --recursive --note "Updated specs for new Arena API"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			res, err := st.ClearNeedsUpdate(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], recursive, forceAll, note, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(res)
			}
			if a.Quiet {
				for _, k := range res.ClearedKeys {
					fmt.Fprintln(a.Out, k)
				}
				return nil
			}
			fmt.Fprintf(a.Out, "Cleared needs_update on %d task(s): %s\n", len(res.ClearedKeys), strings.Join(res.ClearedKeys, ", "))
			if len(res.SkippedDirect) > 0 {
				fmt.Fprintf(a.Out, "Skipped children with separate staleness origins: %s\n", strings.Join(res.SkippedDirect, ", "))
			}
			if len(res.AutoCompleted) > 0 {
				fmt.Fprintf(a.Out, "Auto-completed: %s\n", strings.Join(res.AutoCompleted, ", "))
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&recursive, "recursive", false, "Also clear descendants flagged by <id>")
	cmd.Flags().BoolVar(&forceAll, "force-all", false, "With --recursive, clear all descendant flags regardless of origin")
	cmd.Flags().StringVar(&note, "note", "", "Optional comment explaining the spec update")
	return cmd
}

func (a *App) newStaleCmd() *cobra.Command {
	var directOnly bool
	cmd := &cobra.Command{
		Use:     "stale",
		Short:   "List all tasks marked needs_update grouped by originating root",
		Example: `  ptm stale --json`,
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
			groups, err := st.ListStale(cmd.Context(), projKey, a.AllProjects, directOnly)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(groups)
			}
			a.renderStaleGroups(groups)
			return nil
		},
	}
	cmd.Flags().BoolVar(&directOnly, "direct-only", false, "Only show directly flagged root tasks")
	return cmd
}
