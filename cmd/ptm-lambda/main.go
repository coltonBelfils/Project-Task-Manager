// Command ptm-lambda serves ptm's MCP tools from AWS Lambda behind a Function URL.
// Build it for linux/arm64 as the file "bootstrap" and run it on the provided.al2023 runtime;
// deploy/aws holds the CloudFormation template and scripts.
//
// Environment:
//
//	PTM_DB                   database path (default /mnt/ptm/ptm.db, the EFS mount)
//	PTM_JOURNAL_MODE         SQLite journal mode (default delete: WAL does not work on EFS)
//	PTM_MCP_TOKENS           accepted bearer tokens, comma separated (required)
//	PTM_MCP_ALLOWED_ORIGINS  browser Origins allowed to call the server, comma separated
//	PTM_PROJECT              default project key for tools called without project/cwd
//	PTM_ACTOR, PTM_ACTOR_NAME  actor role (default agent) and display name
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
	tokens := remote.ParseTokens(getenv("PTM_MCP_TOKENS"))
	if len(tokens) == 0 {
		return remote.Config{}, errors.New("PTM_MCP_TOKENS is not set: refusing to serve without authentication")
	}
	role, err := config.ParseActorRole(firstNonEmpty(getenv("PTM_ACTOR"), "agent"))
	if err != nil {
		return remote.Config{}, err
	}
	return remote.Config{
		DBPath:         dbPath,
		JournalMode:    journal,
		Tokens:         tokens,
		AllowedOrigins: remote.ParseTokens(getenv("PTM_MCP_ALLOWED_ORIGINS")),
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
