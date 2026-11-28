package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"ptm/internal/config"
	"ptm/internal/model"
)

func (a *App) newServeCmd() *cobra.Command {
	var host, webDir string
	var port int
	var openBrowser bool

	cmd := &cobra.Command{
		Use:     "serve",
		Short:   "Start the local Web UI and REST/SSE server",
		Long:    "Serves the local pure-HTML/CSS/JS web interface and /api/v1 REST + SSE endpoints against the SQLite backend.",
		Example: `  ptm serve
  ptm serve --port 9000 --open`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if a.ServeFn == nil {
				return model.NewAppError(model.ErrCodeGeneral, "web server handler is not wired", "")
			}
			st, err := a.ensureStore()
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "Starting ptm web server at http://%s:%d\n", host, port)
			return a.ServeFn(cmd.Context(), st, host, port, webDir, openBrowser)
		},
	}

	cmd.Flags().StringVar(&host, "host", config.DefaultHost, "Host address to bind")
	cmd.Flags().IntVar(&port, "port", config.DefaultPort, "Port to listen on")
	cmd.Flags().StringVar(&webDir, "web-dir", "", "Optional directory to serve frontend files from disk instead of embedded assets")
	cmd.Flags().BoolVar(&openBrowser, "open", false, "Open the local Web UI in your default browser")
	return cmd
}
