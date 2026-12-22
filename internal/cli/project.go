package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"ptm/internal/model"
	"ptm/internal/store"
)

func (a *App) newProjectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "project",
		Aliases: []string{"proj"},
		Short:   "Manage tracked projects",
		Long:    "Register, inspect, update, rename, merge, archive, reset, and delete projects stored in the ptm SQLite database.",
	}
	cmd.AddCommand(
		a.newProjectCreateCmd(),
		a.newProjectListCmd(),
		a.newProjectShowCmd(),
		a.newProjectUpdateCmd(),
		a.newProjectArchiveCmd(),
		a.newProjectRenameCmd(),
		a.newProjectMergeCmd(),
		a.newProjectResetCmd(),
		a.newProjectRemovalsCmd(),
		a.newProjectDeleteCmd(),
	)
	return cmd
}

func (a *App) newProjectCreateCmd() *cobra.Command {
	var key, slug, desc, path string
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Register a new project",
		Long:  "Creates a new project with a unique uppercase key (e.g. LOW) and optional filesystem root path for cwd auto-detection.\n\n" + model.ProjectKeyRule,
		Example: `  ptm project create "Lowlight" --key LOW --path ~/Developer/Lowlight
  ptm project create "Todo Manager" --key PTM --path .`,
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
			p, err := st.CreateProject(cmd.Context(), store.CreateProjectInput{
				Key:         key,
				Name:        args[0],
				Slug:        slug,
				Description: desc,
				RootPath:    path,
				ActorRole:   role,
				ActorName:   name,
			})
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(p)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, p.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Created project %s (%s)", p.Key, p.Name)
			if p.RootPath != "" {
				fmt.Fprintf(a.Out, " at %s", p.RootPath)
			}
			fmt.Fprintln(a.Out)
			return nil
		},
	}
	cmd.Flags().StringVarP(&key, "key", "k", "", "Uppercase key: 2-10 letters/digits starting with a letter, no - or _ (e.g. LOW) (required)")
	cmd.Flags().StringVar(&slug, "slug", "", "URL/CLI slug (derived from name if omitted)")
	cmd.Flags().StringVar(&desc, "desc", "", "Project description")
	cmd.Flags().StringVar(&path, "path", "", "Filesystem root path for automatic cwd project detection")
	_ = cmd.MarkFlagRequired("key")
	return cmd
}

func (a *App) newProjectListCmd() *cobra.Command {
	var includeArchived bool
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List projects with health counters",
		Example: `  ptm project list
  ptm project list --archived --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			projects, err := st.ListProjects(cmd.Context(), includeArchived)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(projects)
			}
			a.renderProjectSummaries(projects)
			return nil
		},
	}
	cmd.Flags().BoolVar(&includeArchived, "archived", false, "Include archived projects")
	return cmd
}

func (a *App) newProjectShowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show [key]",
		Short: "Show project details and task counters",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			key := ""
			if len(args) > 0 {
				key = args[0]
			} else {
				key, err = a.resolveProjectKey(cmd.Context())
				if err != nil {
					return err
				}
			}
			sum, err := st.GetProject(cmd.Context(), key)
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
	return cmd
}

func (a *App) newProjectUpdateCmd() *cobra.Command {
	var name, slug, desc, path string
	cmd := &cobra.Command{
		Use:   "update <key>",
		Short: "Update project metadata",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, actorName, err := a.actor()
			if err != nil {
				return err
			}
			in := store.UpdateProjectInput{
				ActorRole: role,
				ActorName: actorName,
			}
			if cmd.Flags().Changed("name") {
				in.Name = &name
			}
			if cmd.Flags().Changed("slug") {
				in.Slug = &slug
			}
			if cmd.Flags().Changed("desc") {
				in.Description = &desc
			}
			if cmd.Flags().Changed("path") {
				in.RootPath = &path
			}
			p, err := st.UpdateProject(cmd.Context(), args[0], in)
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(p)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, p.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Updated project %s (%s)\n", p.Key, p.Name)
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "New project name")
	cmd.Flags().StringVar(&slug, "slug", "", "New project slug")
	cmd.Flags().StringVar(&desc, "desc", "", "New description")
	cmd.Flags().StringVar(&path, "path", "", "New root path (pass \"\" to clear)")
	return cmd
}

func (a *App) newProjectArchiveCmd() *cobra.Command {
	var unarchive, byUser bool
	cmd := &cobra.Command{
		Use:   "archive <key>",
		Short: "Archive (or unarchive) a project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, actorName, err := a.actor()
			if err != nil {
				return err
			}
			archived := !unarchive
			p, err := st.UpdateProject(cmd.Context(), args[0], store.UpdateProjectInput{
				Archived:  &archived,
				ByUser:    byUser,
				ActorRole: role,
				ActorName: actorName,
			})
			if err != nil {
				return err
			}
			if a.JSONOutput {
				return a.printJSON(p)
			}
			if a.Quiet {
				fmt.Fprintln(a.Out, p.Key)
				return nil
			}
			fmt.Fprintf(a.Out, "Project %s archived=%v\n", p.Key, p.Archived)
			for _, w := range p.Warnings {
				fmt.Fprintf(a.Out, "Warning: %s\n", w)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&unarchive, "unarchive", false, "Restore an archived project")
	cmd.Flags().BoolVar(&byUser, "by-user", false, "The user told you to (needed by an agent while for:user tasks are open)")
	return cmd
}
