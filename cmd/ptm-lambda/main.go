// Command ptm-lambda serves ptm's MCP tools from AWS Lambda behind a Function URL.
// Build it for linux/arm64 as the file "bootstrap" and run it on the provided.al2023 runtime;
// deploy/aws holds the CloudFormation template and scripts.
//
// Environment:
//
//	PTM_DB                   database path (default /mnt/ptm/ptm.db, the EFS mount)
//	PTM_JOURNAL_MODE         SQLite journal mode (default delete: WAL does not work on EFS)
//	PTM_BOOTSTRAP_TOKEN_SHA256  SHA-256 hex digest of the first admin's API token; the admin
//	                         and token are created on start if missing (see remote.Bootstrap)
//	PTM_BOOTSTRAP_ADMIN      handle of that admin (default "admin")
//	PTM_MCP_ALLOWED_ORIGINS  browser Origins allowed to call the server, comma separated
//	PTM_PUBLIC_URL           canonical public base URL (http(s)://host[:port]) for install scripts and worker URLs
//	PTM_TRUST_PROXY          set to 1/true to honor X-Forwarded-Host/Proto/For from non-loopback proxies
//	PTM_PROJECT              default project key for tools called without project/cwd
//	PTM_ACTOR, PTM_ACTOR_NAME  actor role (default agent) and display name (default: the
//	                         authenticated user's handle)
//
// Every request authenticates with a per-user API token stored (hashed) in the database.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"ptm/internal/config"
	"ptm/internal/lambdart"
	"ptm/internal/mcp"
	"ptm/internal/remote"
)

const defaultDBPath = "/mnt/ptm/ptm.db"

func loadConfig(getenv func(string) string) (remote.Config, error) {
	dbPath := strings.TrimSpace(getenv("PTM_DB"))
	if dbPath == "" {
		dbPath = defaultDBPath
	}
	journal := strings.TrimSpace(getenv("PTM_JOURNAL_MODE"))
	if journal == "" {
		journal = "delete"
	}
	if getenv("PTM_MCP_TOKENS") != "" {
		return remote.Config{}, errors.New("PTM_MCP_TOKENS is no longer supported: tokens are per user and stored in the database; set PTM_BOOTSTRAP_TOKEN_SHA256 instead")
	}
	bootstrap, err := remote.BootstrapFromEnv(getenv)
	if err != nil {
		return remote.Config{}, err
	}
	role, err := config.ParseActorRole(firstNonEmpty(getenv("PTM_ACTOR"), "agent"))
	if err != nil {
		return remote.Config{}, err
	}
	trustProxy, err := remote.TrustProxyFromEnv(getenv)
	if err != nil {
		return remote.Config{}, err
	}
	return remote.Config{
		DBPath:         dbPath,
		JournalMode:    journal,
		Bootstrap:      bootstrap,
		AllowedOrigins: remote.SplitList(getenv("PTM_MCP_ALLOWED_ORIGINS")),
		PublicURL:      remote.PublicURLFromEnv(getenv),
		TrustProxy:     trustProxy,
		MCP: mcp.Options{
			DefaultProject: strings.TrimSpace(getenv("PTM_PROJECT")),
			ActorRole:      role,
			ActorName:      strings.TrimSpace(getenv("PTM_ACTOR_NAME")),
		},
	}, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func main() {
	logger := log.New(os.Stderr, "", 0) // Lambda adds timestamps and request IDs in CloudWatch.
	api := os.Getenv("AWS_LAMBDA_RUNTIME_API")
	if api == "" {
		fmt.Fprintln(os.Stderr, "ptm-lambda: AWS_LAMBDA_RUNTIME_API is not set; this binary only runs inside AWS Lambda (use `ptm mcp --http` locally)")
		os.Exit(2)
	}
	rt := lambdart.NewRuntime(api, logger)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	cfg, err := loadConfig(os.Getenv)
	if err == nil {
		cfg.Logger = logger
		var app *remote.App
		app, err = remote.New(cfg)
		if err == nil {
			defer app.Close()
			if runErr := rt.Run(ctx, app.Handler()); runErr != nil {
				logger.Printf("ptm-lambda: runtime loop failed: %v", runErr)
				os.Exit(1)
			}
			return
		}
	}
	logger.Printf("ptm-lambda: init failed: %v", err)
	_ = rt.InitError(ctx, err)
	os.Exit(1)
}
