package internal_test

import (
	"go/build"
	"strings"
	"testing"
)

// TestPackageBoundaries keeps the dependency graph pointing one way (PTM-858): shared contracts
// live in model and the small leaf packages, so the server's store and MCP layers do not depend
// on the dispatch engine, and neither side of the wire depends on the other's code.
func TestPackageBoundaries(t *testing.T) {
	leaf := []string{"dispatch", "store", "link", "mcp", "api", "remote", "cli", "landing", "orchstore"}
	servers := []string{"api", "remote", "mcp", "cli", "accounts"}
	noMCP := []string{"mcp"}
	for pkg, banned := range map[string][]string{
		"model":     {""}, // nothing of ptm
		"risk":      leaf,
		"calibrate": leaf,
		"projpath":  leaf,
		"ghcli":     {""},
		"redact":    {""},
		"store":     {"dispatch", "link", "config", "mcp", "orchstore"},
		"dossier":   append([]string{"config", "risk", "calibrate", "projpath"}, leaf...),
		"httpcore":  servers,
		"api":       append([]string{"remote"}, noMCP...),
		"remote":    {"api"},
		"dispatch":  {"link", "store", "orchstore", "mcp"},
		"harness":   append([]string{"risk", "model"}, leaf...),
		"link":      {"dispatch", "store"},
		"mcp":       {"dispatch", "link", "orchstore"},
	} {
		p, err := build.ImportDir(pkg, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range p.Imports {
			rel, ok := strings.CutPrefix(imp, "ptm/internal/")
			if !ok {
				continue
			}
			for _, b := range banned {
				if b == "" || rel == b || strings.HasPrefix(rel, b+"/") {
					t.Errorf("internal/%s imports %s", pkg, imp)
				}
			}
		}
	}
}
