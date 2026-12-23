package mcp

import (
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
		for _, want := range []string{"<!-- ptm:start -->\n## Project Task Tracking", "passing `project: \"LOW\"`", strings.TrimSpace(docs.SkillMD), "This ptm server is hosted"} {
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
	// Old ptm prime hooks go everywhere; a local stdio server's own MCP entry stays.
	if text := setup(NewServer(st, Options{}), map[string]any{"project": "LOW"}); !strings.Contains(text, "ptm prime") || strings.Contains(text, "server is hosted") {
		t.Error("local setup must remove ptm prime hooks and keep its MCP entry")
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
