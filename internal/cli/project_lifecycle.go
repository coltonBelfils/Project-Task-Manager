package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"ptm/internal/model"
	"ptm/internal/store"
)

type projectRemover func(st *store.Store, ctx context.Context, key string, opts store.ProjectRemovalOptions, role model.OwnerRole, name string) (model.ProjectRemoval, error)

func (a *App) newProjectDeleteCmd() *cobra.Command {
	return a.newProjectRemovalCmd("delete", "Permanently delete a project and everything in it",
		`Deletes the project with its tasks, notes, comments and activity log. Archive it instead to keep them.`,
		"Deleted", (*store.Store).DeleteProject)
}

func (a *App) newProjectResetCmd() *cobra.Command {
	return a.newProjectRemovalCmd("reset", "Delete a project's tasks and notes, keeping the project",
		`Deletes every task and note and restarts numbering at 1. The key, name, path and activity log stay.`,
		"Reset", (*store.Store).ResetProject)
}

func (a *App) newProjectRemovalCmd(verb, short, long, done string, remove projectRemover) *cobra.Command {
	var yes, dryRun, byUser bool
	cmd := &cobra.Command{
		Use:   verb + " <key>",
		Short: short,
		Long: long + `
Asks for confirmation after showing what will go; pass --yes to skip the question, or --dry-run to
only look. An agent needs the user's word for it: --by-user, or the typed confirmation. It is refused
while a dispatch run or, for an agent, another agent works in the project. ptm project removals lists
what was deleted and by whom.`,
		Example: fmt.Sprintf("  ptm project %s LOWTEMP --dry-run\n  ptm project %s LOWTEMP --yes", verb, verb),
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
			if !yes || dryRun {
				preview, err := remove(st, cmd.Context(), args[0], store.ProjectRemovalOptions{DryRun: true, ByUser: byUser}, role, name)
				if err != nil {
					return err
				}
				if dryRun {
					if a.JSONOutput {
						return a.printJSON(preview)
					}
					fmt.Fprintf(a.Out, "Would delete %s\n", describeRemoval(preview))
					if preview.Refused != "" {
						fmt.Fprintf(a.Out, "Refused now: %s\n", preview.Refused)
					}
					return nil
				}
				if a.JSONOutput || !a.confirm(fmt.Sprintf("This deletes %s.\nType %s to continue: ", describeRemoval(preview), preview.Key), preview.Key) {
					return model.NewAppError(model.ErrCodeValidation,
						fmt.Sprintf("not confirmed: this deletes %s", describeRemoval(preview)), "Pass --yes to go ahead.")
				}
				byUser = true // whoever typed the key is a person
			}
			res, err := remove(st, cmd.Context(), args[0], store.ProjectRemovalOptions{ByUser: byUser}, role, name)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(res)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, res.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "%s project %s: removed %s\n%s\n", done, res.Key, describeRemoval(res), model.StaleSummaryReminder)
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Skip the confirmation question")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be deleted; write nothing")
	cmd.Flags().BoolVar(&byUser, "by-user", false, "The user told you to (required for an agent)")
	return cmd
}

func (a *App) newProjectRemovalsCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "removals",
		Short: "List deleted, reset and replaced projects, and who did it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			got, err := st.ListProjectRemovals(cmd.Context(), limit)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(got)
			}
			if len(got) == 0 && !a.Quiet {
				fmt.Fprintln(a.Out, "No project was deleted, reset or replaced.")
			}
			for _, r := range got {
				if a.Quiet {
					fmt.Fprintln(a.Out, r.Key)
					continue
				}
				who := strings.TrimSpace(r.ActorRole + " " + r.ActorName)
				if r.ByUser {
					who += " (for the user)"
				}
				fmt.Fprintf(a.Out, "%s  %-7s  %s (%s): %d tasks (%d open), %d notes, by %s\n", r.At, r.Action, r.Key, r.Name, r.Tasks, r.OpenTasks, r.Notes, who)
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum entries")
	return cmd
}

func describeRemoval(r model.ProjectRemoval) string {
	s := fmt.Sprintf("%d tasks (%d open), %d notes and %d comments from %s (%s)", r.Counts.Tasks, r.OpenTasks, r.Counts.Notes, r.Counts.Comments, r.Key, r.Name)
	if len(r.ImpactedDependents) > 0 {
		keys := make([]string, 0, len(r.ImpactedDependents))
		for _, d := range r.ImpactedDependents {
			keys = append(keys, d.Key)
		}
		s += "; tasks elsewhere lose a dependency: " + strings.Join(keys, ", ")
	}
	return s
}

// confirm asks on an interactive terminal (or injected input) and reports whether the answer
// matches. Without a terminal there is nobody to ask, so the answer is no.
func (a *App) confirm(question, want string) bool {
	in := a.In
	if in == nil || in == io.Reader(os.Stdin) {
		info, err := os.Stdin.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return false
		}
		in = os.Stdin
	}
	fmt.Fprint(a.ErrOut, question)
	line, _ := bufio.NewReader(in).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), want)
}

func (a *App) printRekey(res model.RekeyResult, headline string) error {
	if a.JSONOutput {
		return a.printJSON(res)
	}
	if a.Quiet {
		fmt.Fprintln(a.Out, res.Project.Key)
		return nil
	}
	fmt.Fprintln(a.Out, headline)
	if res.TextsUpdated > 0 {
		fmt.Fprintf(a.Out, "Updated old task keys mentioned in %d text field(s).\n", res.TextsUpdated)
	}
	return nil
}

func (a *App) newProjectRenameCmd() *cobra.Command {
	var renumber bool
	cmd := &cobra.Command{
		Use:   "rename <old-key> <new-key>",
		Short: "Change a project's key and all its task keys",
		Long: `Renames the project key, so OLD-12 becomes NEW-12. Mentions of the old keys in task text, comments
and notes are rewritten; file and branch names, and the activity log, are not. --renumber also
numbers the tasks from 1 without gaps.`,
		Example: `  ptm project rename LOWTEMP LOW --renumber`,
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
			res, err := st.RenameProject(cmd.Context(), args[0], args[1], renumber, role, name)
			if err != nil {
				return err
			}
			return a.printRekey(res, fmt.Sprintf("Renamed project to %s (%d tasks). Hooks pinned with -p need `ptm setup <tool> -p %s`.\n%s",
				res.Project.Key, len(res.Keys), res.Project.Key, model.StaleSummaryReminder))
		},
	}
	cmd.Flags().BoolVar(&renumber, "renumber", false, "Also number the tasks from 1 without gaps")
	return cmd
}

func (a *App) newProjectMergeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "merge <source-key> <dest-key>",
		Short: "Move all tasks and notes of one project into another",
		Long: `Moves every task and note into the destination, where tasks get new keys. Links between tasks are
kept. The emptied source project stays; remove it with ptm project delete.`,
		Example: `  ptm project merge LOWTEMP LOW`,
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
			res, err := st.MergeProject(cmd.Context(), args[0], args[1], role, name)
			if err != nil {
				return err
			}
			return a.printRekey(res, fmt.Sprintf("Moved %d task(s) and %d note(s) into %s\n%s", len(res.Keys), res.NotesMoved, res.Project.Key, model.StaleSummaryReminder))
		},
	}
}
