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
		Short:   "Create and list projects",
		Long:    "Creates and lists projects. Everything else, such as renaming, archiving or deleting one, is an action of the ptm_project MCP tool.",
	}
	cmd.AddCommand(
		a.newProjectCreateCmd(),
		a.newProjectListCmd(),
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

func (a *App) renderProjectSummaries(projects []model.ProjectSummary) {
	if len(projects) == 0 {
		if !a.Quiet {
			fmt.Fprintln(a.Out, "No projects found. Create one with: ptm project create \"My App\" --key APP --path .")
		}
		return
	}
	for _, p := range projects {
		if a.Quiet {
			fmt.Fprintln(a.Out, p.Key)
			continue
		}
		arch := ""
		if p.Archived {
			arch = " [ARCHIVED]"
		}
		fmt.Fprintf(a.Out, "%-8s %-24s open:%d leaves:%d/%d(ready:%d) ready(agent):%d user:%d(blk:%d) stale:%d wip:%d done:%d%s\n",
			p.Key, p.Name, p.OpenTasks, p.OpenLeaves, p.TotalLeaves, p.ReadyLeaves, p.ReadyAgent, p.ReadyUser, p.UserBlocking, p.NeedsUpdateCount, p.InProgressCount, p.DoneCount, arch)
		if p.RootPath != "" {
			fmt.Fprintf(a.Out, "         path: %s\n", p.RootPath)
		}
	}
}
