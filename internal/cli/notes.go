package cli

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"ptm/internal/model"
	"ptm/internal/store"
)

func (a *App) newNoteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "note",
		Short: "Project notes: durable memory that is not a task (conventions, gotchas, how-tos)",
		Long: `Notes hold what an agent or person should know when working on the project but that is not
work to do: conventions, gotchas, architecture facts, how to test or release. Pinned notes show
in ptm next; notes that share a tag or file with a task show when that task is started.`,
	}
	cmd.AddCommand(a.newNoteAddCmd(), a.newNoteListCmd(), a.newNoteShowCmd(), a.newNoteEditCmd(), a.newNoteArchiveCmd())
	return cmd
}

func parseNoteID(arg string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(arg), "#"), 10, 64)
	if err != nil || id <= 0 {
		return 0, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid note id %q", arg), "Note ids are numbers; see `ptm note list`.")
	}
	return id, nil
}

func (a *App) printNote(n model.Note) error {
	if a.JSONOutput {
		return a.printJSON(n)
	}
	if a.Quiet {
		fmt.Fprintln(a.Out, n.ID)
		return nil
	}
	pin := ""
	if n.Pinned {
		pin = " [pinned]"
	}
	if n.Archived {
		pin += " [archived]"
	}
	fmt.Fprintf(a.Out, "#%d %s%s\n", n.ID, n.Title, pin)
	if n.Summary != "" {
		fmt.Fprintf(a.Out, "Summary: %s\n", n.Summary)
	}
	if len(n.Tags) > 0 {
		fmt.Fprintf(a.Out, "Tags: %s\n", strings.Join(n.Tags, ", "))
	}
	if len(n.FileRefs) > 0 {
		fmt.Fprintf(a.Out, "Files: %s\n", strings.Join(n.FileRefs, ", "))
	}
	if n.Body != "" {
		fmt.Fprintf(a.Out, "\n%s\n", n.Body)
	}
	return nil
}

// noteFlags registers the editable note fields on cmd and returns a function that builds a
// NoteInput holding only the flags that were set.
func noteFlags(cmd *cobra.Command) func() store.NoteInput {
	var title, summary, body string
	var tags, files []string
	var pin, unpin bool
	cmd.Flags().StringVar(&title, "title", "", "Note title")
	cmd.Flags().StringVar(&summary, "summary", "", "One-line summary, at most 160 characters (what a worker sees for notes off its task)")
	cmd.Flags().StringVar(&body, "body", "", "Note text (Markdown)")
	cmd.Flags().StringArrayVar(&tags, "tag", nil, "Tag (repeatable)")
	cmd.Flags().StringArrayVar(&files, "file", nil, "File or directory the note is about (repeatable)")
	cmd.Flags().BoolVar(&pin, "pin", false, "Pin: show in every ptm next")
	cmd.Flags().BoolVar(&unpin, "unpin", false, "Unpin")
	return func() store.NoteInput {
		var in store.NoteInput
		f := cmd.Flags()
		if f.Changed("title") {
			in.Title = &title
		}
		if f.Changed("summary") {
			in.Summary = &summary
		}
		if f.Changed("body") {
			in.Body = &body
		}
		if f.Changed("tag") {
			in.Tags = &tags
		}
		if f.Changed("file") {
			in.FileRefs = &files
		}
		if pin || unpin {
			v := pin
			in.Pinned = &v
		}
		return in
	}
}

func (a *App) newNoteAddCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "add <title>",
		Short:   "Add a note to the current project",
		Example: `  ptm note add "Tests use t.TempDir()" --body "Never point tests at the real DB." --tag testing --pin`,
		Args:    cobra.ExactArgs(1),
	}
	input := noteFlags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		st, err := a.ensureStore()
		if err != nil {
			return err
		}
		role, name, err := a.actor()
		if err != nil {
			return err
		}
		projKey, err := a.resolveProjectKey(cmd.Context())
		if err != nil {
			return err
		}
		in := input()
		in.ProjectKey = projKey
		in.Title = &args[0]
		n, err := st.AddNote(cmd.Context(), in, role, name)
		if err != nil {
			return err
		}
		return a.printNote(n)
	}
	return cmd
}

func (a *App) newNoteListCmd() *cobra.Command {
	var query, tag string
	var pinned, archived bool
	var limit int
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the current project's notes (pinned first)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projKey, err := a.resolveProjectKey(cmd.Context())
			if err != nil {
				return err
			}
			notes, err := st.ListNotes(cmd.Context(), store.NoteFilter{ProjectKey: projKey, Query: query, Tag: tag,
				PinnedOnly: pinned, IncludeArchived: archived, Limit: limit})
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(notes)
			}
			if len(notes) == 0 && !a.Quiet {
				fmt.Fprintln(a.Out, "No notes.")
			}
			for _, n := range notes {
				if a.Quiet {
					fmt.Fprintln(a.Out, n.ID)
					continue
				}
				pin := ""
				if n.Pinned {
					pin = " [pinned]"
				}
				fmt.Fprintf(a.Out, "#%-4d %s%s\n", n.ID, n.Title, pin)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&query, "query", "", "Text to look for in title, body or tags")
	cmd.Flags().StringVar(&tag, "tag", "", "Only notes with this tag")
	cmd.Flags().BoolVar(&pinned, "pinned", false, "Only pinned notes")
	cmd.Flags().BoolVar(&archived, "archived", false, "Include archived notes")
	cmd.Flags().IntVar(&limit, "limit", 0, "Maximum notes (0 = all)")
	return cmd
}

func (a *App) newNoteShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <id>",
		Short: "Show a note",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseNoteID(args[0])
			if err != nil {
				return err
			}
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			n, err := st.GetNote(cmd.Context(), a.optionalProjectKey(cmd.Context()), id)
			if err != nil {
				return err
			}
			return a.printNote(n)
		},
	}
}

func (a *App) newNoteEditCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "edit <id>",
		Short:   "Change a note's title, summary, body, tags, files or pin",
		Example: `  ptm note edit 3 --body "Updated after the v2 release." --unpin`,
		Args:    cobra.ExactArgs(1),
	}
	input := noteFlags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		id, err := parseNoteID(args[0])
		if err != nil {
			return err
		}
		st, err := a.ensureStore()
		if err != nil {
			return err
		}
		role, name, err := a.actor()
		if err != nil {
			return err
		}
		n, err := st.UpdateNote(cmd.Context(), a.optionalProjectKey(cmd.Context()), id, input(), role, name)
		if err != nil {
			return err
		}
		return a.printNote(n)
	}
	return cmd
}

func (a *App) newNoteArchiveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "archive <id>",
		Short: "Archive a note that is no longer true (hidden from lists and context)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseNoteID(args[0])
			if err != nil {
				return err
			}
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			n, err := st.ArchiveNote(cmd.Context(), a.optionalProjectKey(cmd.Context()), id, role, name)
			if err != nil {
				return err
			}
			return a.printNote(n)
		},
	}
}
