package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"ptm/internal/model"
)

func (a *App) newDepCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dep",
		Short: "Manage blocking task dependencies",
		Long:  "Add, remove, and visualize blocking DAG dependencies between tasks (with cycle & deadlock detection).",
	}
	cmd.AddCommand(
		a.newDepAddCmd(),
		a.newDepRmCmd(),
		a.newDepTreeCmd(),
	)
	return cmd
}

func (a *App) newDepAddCmd() *cobra.Command {
	var onRef string
	cmd := &cobra.Command{
		Use:     "add <task-id> --on <prereq-id>",
		Short:   "Make <task-id> depend on <prereq-id>",
		Example: `  ptm dep add LOW-45 --on LOW-42`,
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
			projKey := a.optionalProjectKey(cmd.Context())
			taskKey, depKey, err := st.AddDependency(cmd.Context(), projKey, args[0], onRef, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(map[string]any{"task": taskKey, "depends_on": depKey})
			}
			if a.Quiet {
				fmt.Fprintf(a.Out, "%s %s\n", taskKey, depKey)
				return nil
			}
			fmt.Fprintf(a.Out, "Added dependency: %s depends on %s\n", taskKey, depKey)
			return nil
		},
	}
	cmd.Flags().StringVar(&onRef, "on", "", "Prerequisite task key (required)")
	_ = cmd.MarkFlagRequired("on")
	return cmd
}

func (a *App) newDepRmCmd() *cobra.Command {
	var onRef string
	cmd := &cobra.Command{
		Use:     "rm <task-id> --on <prereq-id>",
		Short:   "Remove a blocking dependency",
		Example: `  ptm dep rm LOW-45 --on LOW-42`,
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
			projKey := a.optionalProjectKey(cmd.Context())
			taskKey, depKey, err := st.RemoveDependency(cmd.Context(), projKey, args[0], onRef, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(map[string]any{"removed": true, "task": taskKey, "depends_on": depKey})
			}
			if a.Quiet {
				fmt.Fprintf(a.Out, "%s %s\n", taskKey, depKey)
				return nil
			}
			fmt.Fprintf(a.Out, "Removed dependency: %s no longer depends on %s\n", taskKey, depKey)
			return nil
		},
	}
	cmd.Flags().StringVar(&onRef, "on", "", "Prerequisite task key (required)")
	_ = cmd.MarkFlagRequired("on")
	return cmd
}

func (a *App) newDepTreeCmd() *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   "tree <task-id>",
		Short: "Visualize upstream prerequisites or downstream dependents",
		Example: `  ptm dep tree LOW-45 --direction up
  ptm dep tree LOW-42 --direction down`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			node, err := st.GetDependencyTree(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], dir)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(node)
			}
			a.renderDepTree(node, dir)
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "direction", "up", "Direction: up (prerequisites) or down (dependents)")
	return cmd
}

func (a *App) newRefCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ref",
		Short: "Manage non-blocking references between tasks",
	}
	cmd.AddCommand(
		a.newRefAddCmd(),
		a.newRefRmCmd(),
	)
	return cmd
}

func (a *App) newRefAddCmd() *cobra.Command {
	var relType, note string
	cmd := &cobra.Command{
		Use:     "add <from-id> <to-id>",
		Short:   "Link two tasks with a typed non-blocking reference",
		Example: `  ptm ref add LOW-42 LOW-18 --type related --note "Shares MIR lowering path"`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			fromKey, toKey, normType, err := st.AddReference(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], args[1], model.RelationType(relType), note, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(map[string]any{
					"from":          fromKey,
					"to":            toKey,
					"relation_type": normType,
					"type":          normType, // older name, kept for existing scripts
					"note":          strings.TrimSpace(note),
				})
			}
			if a.Quiet {
				fmt.Fprintf(a.Out, "%s %s\n", fromKey, toKey)
				return nil
			}
			fmt.Fprintf(a.Out, "Added reference: %s -[%s]-> %s\n", fromKey, normType, toKey)
			return nil
		},
	}
	cmd.Flags().StringVar(&relType, "type", "related", "Relation type: related|see_also|supersedes|informed_by|duplicates|discovered_from")
	cmd.Flags().StringVar(&note, "note", "", "Optional note describing the link")
	return cmd
}

func (a *App) newRefRmCmd() *cobra.Command {
	var relType string
	cmd := &cobra.Command{
		Use:   "rm <from-id> <to-id>",
		Short: "Remove a reference between two tasks",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			fromKey, toKey, err := st.RemoveReference(cmd.Context(), a.optionalProjectKey(cmd.Context()), args[0], args[1], model.RelationType(relType), role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(map[string]any{"removed": true, "from": fromKey, "to": toKey})
			}
			if a.Quiet {
				fmt.Fprintf(a.Out, "%s %s\n", fromKey, toKey)
				return nil
			}
			fmt.Fprintf(a.Out, "Removed reference %s -> %s\n", fromKey, toKey)
			return nil
		},
	}
	cmd.Flags().StringVar(&relType, "type", "", "Specific relation type to remove (all if omitted)")
	return cmd
}
