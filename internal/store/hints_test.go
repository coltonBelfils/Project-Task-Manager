package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Agents read these hints over MCP and may have no ptm command at all, so a hint names tools
// and their parameters. Read from the source so that a new hint cannot be missed.
func TestHintsNameToolsNotCommands(t *testing.T) {
	cli := regexp.MustCompile("`ptm |\\bptm (next|show|update|resolve|done|start)\\b|(^|[\\s(])--[a-z]")
	seen := 0
	for _, dir := range []string{".", "../model"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no sources in %s: %v", dir, err)
		}
		for _, f := range files {
			// Export and import are commands of the ptm CLI; waits.go has arguments for gh.
			if base := filepath.Base(f); strings.HasSuffix(f, "_test.go") || strings.HasPrefix(base, "export_") || base == "waits.go" {
				continue
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(parsed, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				s, _ := strconv.Unquote(lit.Value)
				if strings.Contains(s, "ptm_") {
					seen++
				}
				if cli.MatchString(s) && !strings.Contains(s, "SELECT") {
					t.Errorf("%s names a command: %s", f, s)
				}
				return true
			})
		}
	}
	if seen < 20 {
		t.Errorf("found only %d strings that name a tool; the scan is broken", seen)
	}
}
