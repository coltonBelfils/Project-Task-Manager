package cli

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"ptm/internal/config"
	"ptm/internal/mcp"
	"ptm/internal/model"
	"ptm/internal/remote"
)

func (a *App) newMCPCmd() *cobra.Command {
	var cwdFlag, httpAddr, tokenFile string
	var allowOrigins []string
	var noAuth bool

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Start the MCP (Model Context Protocol) server (stdio, or HTTP with --http)",
		Long: `Runs a JSON-RPC 2.0 Model Context Protocol (MCP) server over stdin/stdout so AI coding agents
running inside workspace sandboxes can access ptm without direct SQLite file permissions.

Respects global --db ($PTM_DB), -p/--project, --actor ($PTM_ACTOR), --actor-name ($PTM_ACTOR_NAME),
and --cwd for default project auto-detection. Writes strictly JSON-RPC frames to stdout.

With --http ADDR it serves the MCP Streamable HTTP transport at POST /mcp instead (stateless,
JSON responses), plus GET /healthz and the GET/PUT /admin/db backup and restore endpoints. Clients
authenticate with "Authorization: Bearer <token>"; tokens come from $PTM_MCP_TOKENS or --token-file
(comma or newline separated, at least 16 characters each). --no-auth is only allowed on a loopback
address. $PTM_JOURNAL_MODE=delete is required when the database lives on a network filesystem.`,
		Example: `  ptm mcp
  ptm mcp --cwd ~/Developer/Lowlight
  ptm --db ~/.local/share/ptm/ptm.db mcp -p LOW
  PTM_MCP_TOKENS=$(cat ~/.config/ptm/token) ptm mcp --http 127.0.0.1:8788
  ptm mcp --http 127.0.0.1:8788 --no-auth`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			role, name, err := a.actor()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			opts := mcp.Options{
				DefaultProject: a.ProjectFlag,
				DefaultCWD:     cwdFlag,
				ActorRole:      role,
				ActorName:      name,
			}

			if httpAddr == "" {
				if noAuth || tokenFile != "" || len(allowOrigins) > 0 {
					return model.NewAppError(model.ErrCodeValidation, "--no-auth, --token-file and --allow-origin require --http", "")
				}
				st, err := a.ensureStore()
				if err != nil {
					return err
				}
				in := a.In
				if in == nil {
					in = os.Stdin
				}
				return mcp.NewServer(st, opts).Serve(ctx, in, a.Out)
			}

			tokens := remote.ParseTokens(os.Getenv("PTM_MCP_TOKENS"))
			if tokenFile != "" {
				b, err := os.ReadFile(tokenFile)
				if err != nil {
					return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("read --token-file: %v", err), "")
				}
				tokens = append(tokens, remote.ParseTokens(string(b))...)
			}
			if noAuth {
				if len(tokens) > 0 {
					return model.NewAppError(model.ErrCodeValidation, "--no-auth conflicts with configured tokens", "Unset $PTM_MCP_TOKENS or drop --token-file.")
				}
				if !remote.IsLoopbackAddr(httpAddr) {
					return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("--no-auth is only allowed on a loopback address, not %q", httpAddr), "Bind 127.0.0.1:<port>, or configure a bearer token.")
				}
			} else if len(tokens) == 0 {
				return model.NewAppError(model.ErrCodeValidation, "--http requires a bearer token", "Set $PTM_MCP_TOKENS or --token-file (generate one with `openssl rand -hex 32`), or pass --no-auth on a loopback address.")
			}

			dbPath, err := config.ResolveDBPath(a.DBPathFlag)
			if err != nil {
				return err
			}
			app, err := remote.New(remote.Config{
				DBPath:         dbPath,
				JournalMode:    config.ResolveJournalMode(),
				Tokens:         tokens,
				AllowNoAuth:    noAuth,
				AllowedOrigins: allowOrigins,
				MCP:            opts,
				Logger:         log.New(a.ErrOut, "ptm mcp: ", log.LstdFlags),
			})
			if err != nil {
				return model.NewAppError(model.ErrCodeValidation, err.Error(), "")
			}
			defer app.Close()

			ln, err := net.Listen("tcp", httpAddr)
			if err != nil {
				return model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("listen on %s: %v", httpAddr, err), "")
			}
			authNote := "bearer token required"
			if noAuth {
				authNote = "NO AUTH (loopback only)"
			}
			fmt.Fprintf(a.ErrOut, "ptm MCP server listening on http://%s/mcp (%s, db %s)\n", displayAddr(ln.Addr()), authNote, dbPath)
			return remote.Serve(ctx, ln, app.Handler())
		},
	}

	cmd.Flags().StringVar(&cwdFlag, "cwd", "", "Default workspace directory for project auto-detection")
	cmd.Flags().StringVar(&httpAddr, "http", "", "Serve MCP over HTTP on this address (e.g. 127.0.0.1:8788) instead of stdio")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "File with accepted bearer tokens (adds to $PTM_MCP_TOKENS)")
	cmd.Flags().StringSliceVar(&allowOrigins, "allow-origin", nil, "Browser Origin allowed to call the HTTP server (repeatable)")
	cmd.Flags().BoolVar(&noAuth, "no-auth", false, "Disable bearer auth for --http (loopback addresses only)")
	return cmd
}

func displayAddr(addr net.Addr) string {
	s := addr.String()
	if strings.HasPrefix(s, "[::]:") || strings.HasPrefix(s, "0.0.0.0:") {
		_, port, _ := net.SplitHostPort(s)
		return "0.0.0.0:" + port
	}
	return s
}
