package main

import (
	"os"

	"ptm/internal/cli"
)

func main() {
	code := cli.Execute(os.Args[1:], os.Stdout, os.Stderr, nil)
	os.Exit(code)
}
