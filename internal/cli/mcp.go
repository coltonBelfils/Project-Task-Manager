package cli

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"ptm/internal/mcp"
)

func (a *App) newMCPCmd() *cobra.Command {
	var cwdFlag string

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Start the MCP (Model Context Protocol) stdio server",
		Long: `Runs a JSON-RPC 2.0 Model Context Protocol (MCP) server over stdin/stdout so AI coding agents
running inside workspace sandboxes can access ptm without direct SQLite file permissions.

Respects global --db ($PTM_DB), -p/--project, --actor ($PTM_ACTOR), --actor-name ($PTM_ACTOR_NAME),
and --cwd for default project auto-detection. Writes strictly JSON-RPC frames to stdout.`,
		Example: `  ptm mcp
  ptm mcp --cwd ~/Developer/Lowlight
  ptm --db ~/.local/share/ptm/ptm.db mcp -p LOW`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			in := a.In
			if in == nil {
				in = os.Stdin
			}
			srv := mcp.NewServer(st, mcp.Options{
				DefaultProject: a.ProjectFlag,
				DefaultCWD:     cwdFlag,
				ActorRole:      role,
				ActorName:      name,
			})
			return srv.Serve(ctx, in, a.Out)
		},
	}

	cmd.Flags().StringVar(&cwdFlag, "cwd", "", "Default workspace directory for project auto-detection")
	return cmd
}
