package main

import (
	"context"
	"os"

	"ptm/internal/api"
	"ptm/internal/cli"
	"ptm/internal/store"
	"ptm/web"
)

func main() {
	serveFn := func(ctx context.Context, st *store.Store, host string, port int, webDir string, openBrowser bool) error {
		return api.Serve(ctx, st, web.Assets, host, port, webDir, openBrowser)
	}
	code := cli.Execute(os.Args[1:], os.Stdout, os.Stderr, serveFn)
	os.Exit(code)
}
