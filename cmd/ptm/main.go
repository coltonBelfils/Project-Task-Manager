package main

import (
	"context"
	"os"

	"ptm/internal/api"
	"ptm/internal/cli"
	"ptm/internal/feedback"
	"ptm/internal/store"
	"ptm/web"
)

func main() {
	serveFn := func(ctx context.Context, st *store.Store, fb feedback.Opener, host string, port int, webDir string, openBrowser bool) error {
		return api.Serve(ctx, st, fb, web.Assets, host, port, webDir, openBrowser)
	}
	code := cli.Execute(os.Args[1:], os.Stdout, os.Stderr, serveFn)
	os.Exit(code)
}
