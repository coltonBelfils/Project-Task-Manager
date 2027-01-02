package cli

import (
	"cmp"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"ptm/internal/config"
	"ptm/internal/httpcore"
	"ptm/internal/listen"
	"ptm/internal/mcp"
	"ptm/internal/model"
	"ptm/internal/remote"
)

func (a *App) newMCPCmd() *cobra.Command {
	var cwdFlag, httpAddr, worker, publicURL, webURL string
	var allowOrigins []string
	var noAuth, trustProxy bool

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Start the MCP (Model Context Protocol) server (stdio, or HTTP with --http)",
		Long: `Runs a JSON-RPC 2.0 Model Context Protocol (MCP) server over stdin/stdout so AI coding agents
running inside workspace sandboxes can access ptm without direct SQLite file permissions.

Respects global --db ($PTM_DB), -p/--project, --actor ($PTM_ACTOR), --actor-name ($PTM_ACTOR_NAME),
and --cwd for default project auto-detection. Writes strictly JSON-RPC frames to stdout.

With --http ADDR it serves the MCP Streamable HTTP transport at POST /mcp instead (stateless,
JSON responses), plus GET /healthz, the /v1 account API and the admin-only GET /v1/admin/db
backup endpoint. Every request authenticates with "Authorization: Bearer <token>"
using a per-user API token from the database (create one with ` + "`ptm token create`" + `) and runs
as that user, seeing only that user's projects. $PTM_BOOTSTRAP_TOKEN_SHA256 (and optionally
$PTM_BOOTSTRAP_ADMIN, default "admin") creates a first admin holding the token with that SHA-256
digest. --no-auth runs every request as the local user and is only allowed on a loopback address.
--public-url ($PTM_PUBLIC_URL) sets the canonical base URL embedded in install scripts and worker
URLs; without it, X-Forwarded-Host/Proto/For headers are trusted only from loopback proxies unless
--trust-proxy ($PTM_TRUST_PROXY=1) is set. The database must be on a local filesystem (SQLite WAL).`,
		Example: `  ptm mcp
  ptm mcp --cwd ~/Developer/Lowlight
  ptm --db ~/.local/share/ptm/ptm.db mcp -p LOW
  ptm token create --name laptop && ptm mcp --http 127.0.0.1:8788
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
				DefaultProject:  a.ProjectFlag,
				DefaultCWD:      cwdFlag,
				ActorRole:       role,
				ActorName:       name,
				FeedbackProject: config.FeedbackProject(),
			}

			if httpAddr == "" {
				if noAuth || len(allowOrigins) > 0 || publicURL != "" || webURL != "" || trustProxy {
					return model.NewAppError(model.ErrCodeValidation, "--no-auth, --allow-origin, --public-url, --web-url and --trust-proxy require --http", "")
				}
				st, err := a.serverStore(ctx)
				if err != nil {
					return err
				}
				in := a.In
				if in == nil {
					in = os.Stdin
				}
				if worker != "" {
					opts.WorkerTask = worker
					opts.WorkerAgent = cmp.Or(config.WorkerAgent(), a.ActorName)
				}
				// stdout carries the protocol; notes go to stderr.
				opts.Logf = func(format string, args ...any) { fmt.Fprintf(os.Stderr, "ptm mcp: "+format+"\n", args...) }
				return mcp.NewServer(st, opts).Serve(ctx, in, a.Out)
			}

			if worker != "" {
				return model.NewAppError(model.ErrCodeValidation, "--worker is for stdio", "Over HTTP, add ?worker=KEY&agent=NAME to the /mcp URL.")
			}

			server, err := config.LoadServerConfig()
			if err != nil {
				return err
			}
			var bootstrap *remote.Bootstrap
			if server.BootstrapTokenSHA256 != "" {
				bootstrap = &remote.Bootstrap{Handle: server.BootstrapAdmin, TokenSHA256: server.BootstrapTokenSHA256}
			}
			if noAuth {
				if bootstrap != nil {
					return model.NewAppError(model.ErrCodeValidation, "--no-auth conflicts with $PTM_BOOTSTRAP_TOKEN_SHA256", "")
				}
				if !httpcore.IsLoopbackAddr(httpAddr) {
					return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("--no-auth is only allowed on a loopback address, not %q", httpAddr), "Bind 127.0.0.1:<port>, or use API tokens.")
				}
			}

			pubURL := cmp.Or(strings.TrimSpace(publicURL), server.PublicURL)
			wURL := cmp.Or(strings.TrimSpace(webURL), server.WebURL)
			if !cmd.Flags().Changed("trust-proxy") {
				trustProxy = server.TrustProxy
			}

			dbPath, err := config.ResolveDBPath(a.DBPathFlag)
			if err != nil {
				return err
			}
			app, err := remote.New(remote.Config{
				DBPath:           dbPath,
				AllowNewerSchema: config.AllowNewerSchema(),
				Bootstrap:        bootstrap,
				AllowNoAuth:      noAuth,
				AllowedOrigins:   allowOrigins,
				MCP:              opts,
				LinkDir:          filepath.Join(filepath.Dir(dbPath), "link"),
				PublicURL:        pubURL,
				WebURL:           wURL,
				TrustProxy:       trustProxy,
				Logger:           log.New(a.ErrOut, "ptm mcp: ", log.LstdFlags),
			})
			if err != nil {
				return model.NewAppError(model.ErrCodeValidation, err.Error(), "")
			}
			defer app.Close()

			ln, err := listen.TCP(ctx, httpAddr, func(format string, args ...any) { fmt.Fprintf(a.ErrOut, "ptm mcp: "+format+"\n", args...) })
			if err != nil {
				return model.NewAppError(model.ErrCodeGeneral, fmt.Sprintf("listen on %s: %v", httpAddr, err), "")
			}
			authNote := "per-user API tokens"
			if noAuth {
				authNote = "NO AUTH: every request runs as the local user (loopback only)"
			} else if n, err := app.ActiveTokenCount(ctx); err == nil && n == 0 {
				fmt.Fprintln(a.ErrOut, "ptm mcp: warning: no active API tokens yet, so every request will be rejected; create one with `ptm token create`")
			}
			fmt.Fprintf(a.ErrOut, "ptm MCP server listening on http://%s/mcp (%s, db %s)\n", displayAddr(ln.Addr()), authNote, dbPath)
			// This server also serves the ptm-link stream, so it drives dispatch runs.
			go app.RunDispatch(ctx)
			return remote.Serve(ctx, ln, app.Handler())
		},
	}

	cmd.Flags().StringVar(&cwdFlag, "cwd", "", "Default workspace directory for project auto-detection")
	cmd.Flags().StringVar(&httpAddr, "http", "", "Serve MCP over HTTP on this address (e.g. 127.0.0.1:8788) instead of stdio")
	cmd.Flags().StringSliceVar(&allowOrigins, "allow-origin", nil, "Browser Origin allowed to call the HTTP server (repeatable)")
	cmd.Flags().StringVar(&worker, "worker", "", "Serve worker mode for one task: only ptm_task and ptm_finish (agent name: $PTM_WORKER_AGENT or --actor-name)")
	cmd.Flags().BoolVar(&noAuth, "no-auth", false, "Skip auth for --http and act as the local user (loopback addresses only)")
	cmd.Flags().StringVar(&publicURL, "public-url", "", "Canonical public base URL for install scripts and worker URLs (or $PTM_PUBLIC_URL; e.g. https://ptm.example.com:8443)")
	cmd.Flags().StringVar(&webURL, "web-url", "", "Optional Web UI base URL for device-code enrollment approval links (or $PTM_WEB_URL; e.g. https://ptm.example.com)")
	cmd.Flags().BoolVar(&trustProxy, "trust-proxy", false, "Trust X-Forwarded-Host/Proto/For headers from non-loopback proxies (or $PTM_TRUST_PROXY=1)")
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
