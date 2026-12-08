package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"ptm/internal/model"
	"ptm/internal/store"
)

func (a *App) newStaleRuleCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "stale-rule",
		Short: "Flag a task needs_update automatically when another task is done",
		Long: `A rule says: when one task is completed, flag another (and its open subtasks) needs_update.
Use it when finishing the first task will change the plan of the second. Rules stay in place, so
they fire again if the first task is reopened and completed again.`,
	}
	cmd.AddCommand(a.newStaleRuleAddCmd(), a.newStaleRuleRmCmd(), a.newStaleRuleListCmd())
	return cmd
}

func (a *App) newStaleRuleAddCmd() *cobra.Command {
	var in store.RuleInput
	cmd := &cobra.Command{
		Use:     "add <task-id> --when <other-id>",
		Short:   "Flag <task-id> needs_update when <other-id> is done",
		Example: `  ptm stale-rule add LOW-45 --when LOW-42 --reason "Parser API will change"`,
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
			r, err := st.AddInvalidationRule(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], in, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(r)
			}
			if a.Quiet {
				fmt.Fprintf(a.Out, "%s %s\n", r.TargetKey, r.WhenKey)
				return nil
			}
			fmt.Fprintf(a.Out, "Added rule: %s goes stale when %s is done\n", r.TargetKey, r.WhenKey)
			return nil
		},
	}
	cmd.Flags().StringVar(&in.WhenRef, "when", "", "Task whose completion triggers the flag (required)")
	cmd.Flags().StringVar(&in.Reason, "reason", "", "Why the plan will be out of date")
	cmd.Flags().BoolVar(&in.IncludeDone, "include-done", false, "Also flag tasks that are already done")
	cmd.Flags().BoolVar(&in.CascadeDependents, "cascade-dependents", false, "Also flag transitive downstream dependents")
	_ = cmd.MarkFlagRequired("when")
	return cmd
}

func (a *App) newStaleRuleRmCmd() *cobra.Command {
	var when string
	cmd := &cobra.Command{
		Use:     "rm <task-id> --when <other-id>",
		Short:   "Remove a staleness rule",
		Example: `  ptm stale-rule rm LOW-45 --when LOW-42`,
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
			target, whenKey, err := st.RemoveInvalidationRule(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], when, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(map[string]any{"removed": true, "target": target, "when": whenKey})
			}
			if a.Quiet {
				fmt.Fprintf(a.Out, "%s %s\n", target, whenKey)
				return nil
			}
			fmt.Fprintf(a.Out, "Removed rule: %s no longer goes stale when %s is done\n", target, whenKey)
			return nil
		},
	}
	cmd.Flags().StringVar(&when, "when", "", "Task whose completion triggers the flag (required)")
	_ = cmd.MarkFlagRequired("when")
	return cmd
}

func (a *App) newStaleRuleListCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "list [task-id]",
		Short:   "List staleness rules for the project, or those that touch one task",
		Example: `  ptm stale-rule list --json`,
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			var rules []model.InvalidationRule
			if len(args) == 1 {
				d, err := st.GetTask(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0])
				if err != nil {
					return err
				}
				rules = append(d.StaleWhen, d.MakesStale...)
			} else {
				projKey := ""
				if !a.AllProjects {
					if projKey, err = a.resolveProjectKey(cmd.Context()); err != nil {
						return err
					}
				}
				if rules, err = st.ListInvalidationRules(cmd.Context(), projKey, a.AllProjects); err != nil {
					return err
				}
			}
			if a.JSONOutput {
				return a.printJSON(rules)
			}
			if len(rules) == 0 && !a.Quiet {
				fmt.Fprintln(a.Out, "No staleness rules.")
			}
			for _, r := range rules {
				fmt.Fprintf(a.Out, "%s done -> %s needs_update", r.WhenKey, r.TargetKey)
				if r.Reason != "" {
					fmt.Fprintf(a.Out, " — %s", r.Reason)
				}
				fmt.Fprintln(a.Out)
			}
			return nil
		},
	}
}
