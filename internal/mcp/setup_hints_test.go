package mcp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"ptm/docs"
)

func TestSetupOverMCP(t *testing.T) {
	st := newTestStore(t)
	hosted := NewServer(st, Options{NoWorkingDirFallback: true})
	mustToolJSON(t, hosted, "ptm_project", map[string]any{"action": "create", "key": "LOW", "name": "Lowlight", "slug": "lowlight"}, nil)
	setup := func(s *Server, args map[string]any) string {
		args["topic"] = "setup"
		var out struct {
			Content string `json:"content"`
		}
		mustToolJSON(t, s, "ptm_guide", args, &out)
		return out.Content
	}
	prompt, rpcErr := hosted.getPrompt("ptm_setup", map[string]string{"project": "low"})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	for label, text := range map[string]string{
		"tool":   setup(hosted, map[string]any{"project": "lowlight"}),
		"prompt": prompt.Messages[0].Content.Text,
	} {
		for _, want := range []string{"<!-- ptm:start -->\n## Project Task Tracking", "passing `project: \"LOW\"`", strings.TrimSpace(docs.SkillMD), "Remove what needs a local ptm"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", label, want)
			}
		}
		if strings.Contains(text, "{{") || strings.Contains(text, "remote:") {
			t.Errorf("%s has unrendered template text", label)
		}
	}
	if text := setup(hosted, map[string]any{}); !strings.Contains(text, "passing `project: \"<KEY>\"`") {
		t.Error("setup without a project should leave <KEY>")
	}
	// A local stdio server's hooks work, so it must not ask for their removal.
	if text := setup(NewServer(st, Options{}), map[string]any{"project": "LOW"}); strings.Contains(text, "ptm prime") {
		t.Error("local setup asks to remove ptm prime hooks")
	}
}

// Every store hint must reach MCP clients without CLI commands or flags. Reads the hints from
// the source so a new one cannot be missed.
func TestStoreHintsAreRewrittenForMCP(t *testing.T) {
	files, err := filepath.Glob("../store/*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no store sources: %v", err)
	}
	verb := regexp.MustCompile(`%[sqdv]`)
	var text func(e ast.Expr) string
	text = func(e ast.Expr) string {
		switch e := e.(type) {
		case *ast.BasicLit:
			if e.Kind == token.STRING {
				s, _ := strconv.Unquote(e.Value)
				return verb.ReplaceAllString(s, "LOW-1")
			}
		case *ast.BinaryExpr:
			return text(e.X) + text(e.Y)
		}
		return "LOW-1"
	}
	cli := regexp.MustCompile("`ptm |--[a-z]")
	seen := 0
	for _, f := range files {
		switch filepath.Base(f) {
		case "export_import.go", "waits.go": // CLI-only commands; arguments for gh
			continue
		}
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			e, ok := n.(ast.Expr)
			if !ok {
				return true
			}
			_, lit := e.(*ast.BasicLit)
			_, bin := e.(*ast.BinaryExpr)
			if !lit && !bin {
				return true
			}
			s := text(e)
			if cli.MatchString(s) {
				seen++
				if got := mcpHint(s); cli.MatchString(got) {
					t.Errorf("%s: hint still names the CLI: %s", filepath.Base(f), got)
				}
			}
			return false
		})
	}
	if seen < 30 {
		t.Fatalf("found only %d CLI hints; the scan is broken", seen)
	}
}

func TestErrorsAndAuditUseToolHints(t *testing.T) {
	srv, _ := feedbackServer(t)
	_, res := callTool(t, srv, 1, "ptm_next", map[string]any{"project": "NOPE"})
	if txt := res.Content[0].Text; !res.IsError || strings.Contains(txt, "`ptm ") || !strings.Contains(txt, "ptm_project") {
		t.Errorf("unexpected error hint: %s", txt)
	}
	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "FB", "title": "Pick a colour", "kind": "decision", "owner_role": "user"}, nil)
	if txt := rawTool(t, srv, "ptm_audit", map[string]any{"project": "FB"}); strings.Contains(txt, "`ptm ") || !strings.Contains(txt, "ptm_update {task:") {
		t.Errorf("unexpected audit hints: %s", txt)
	}
}
