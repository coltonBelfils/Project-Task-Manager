package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"ptm/docs"
	"ptm/internal/model"
)

// Every byte here is prompt overhead an agent pays, so growth must be deliberate. If a change
// needs more room, raise the budget in the same change and say why; when you shrink a payload,
// lower its budget to keep the gain. `go test -run TokenBudget -v ./internal/mcp` prints the
// current sizes. Tokens are roughly bytes / 4.
//
// PTM-245 cut tools/list plus initialize from 54039 to about 39200 bytes (27%).
func TestTokenBudget(t *testing.T) {
	check := func(name string, got, budget int) {
		t.Helper()
		t.Logf("%-22s %6d bytes (budget %d)", name, got, budget)
		if got > budget {
			t.Errorf("%s is %d bytes, over its budget of %d by %d", name, got, budget, got-budget)
		}
	}

	// No root_path and no feedback project: temp paths and nudges would vary the sizes.
	srv := NewServer(newTestStore(t), Options{ActorRole: model.OwnerAgent, ActorName: "budget-agent"})
	mustToolJSON(t, srv, "ptm_project_create", map[string]any{"key": "FB", "name": "Budget"}, nil)

	result := func(s *Server, method string) []byte {
		t.Helper()
		res, rpcErr := request(t, s, method)
		if rpcErr != nil {
			t.Fatalf("%s: %+v", method, rpcErr)
		}
		b, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	hosted := NewServer(newTestStore(t), hostedOptions("budget-agent"))
	check("initialize", len(result(hosted, "initialize")), 1350)
	check("tools/list", len(result(hosted, "tools/list")), 32260) // PTM-871: 31800; PTM-1010: global notes (+244); PTM-1023: ptm_guide.skill (+241)
	check("serverInstructions", len(serverInstructions), 1070)
	check("AGENTS_SNIPPET.md", len(docs.AgentsSnippet), 1500) // PTM-1008 added the compact engineering craft & ownership anchor (+339)
	check("SKILL.md", len(docs.SkillMD), 1050)
	// PTM-247 raised core 5600→6150; PTM-1012 added `craft` topic (+9).
	check("ptm_guide core", len(docs.GuideCore()), 6250)
	// PTM-1023: compact progressive-disclosure index of bundled craft playbooks.
	check("ptm_guide craft", len(docs.CraftGuide()), 1500)
	// PTM-873 cut the whole guide from 59033. PTM-1004 added dispatch (+2298). PTM-1012 added global notes & craft docs (+755).
	check("ptm_guide all", len(docs.AgentGuide), 33700)
	prompt, rpcErr := srv.getPrompt("ptm_session_start", map[string]string{"project": "FB"})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	check("session_start prompt", len(prompt.Messages[0].Content.Text), 1000)

	// A small but typical project: a pinned note, a finished prerequisite, a claimable leaf
	// under an epic, a few more ready tasks and a decision waiting on the user.
	desc := strings.Repeat("Parse the config file and reject unknown keys. ", 6)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add", "pinned": true,
		"title": "Testing conventions", "body": strings.Repeat("Tests use temp databases. ", 10)}, nil)
	epic := addTask(t, srv, map[string]any{"title": "Config loading", "kind": "epic"})
	leaf := func(title string, deps ...string) writeReply {
		t.Helper()
		return addTask(t, srv, map[string]any{"title": title, "parent": epic.Key, "description": desc,
			"acceptance_criteria": "make test passes", "file_refs": []string{"internal/config/load.go"},
			"depends_on": deps})
	}
	first := leaf("Define the config schema")
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": first.Key,
		"resolution": "Added the schema in internal/config/schema.go; covered by schema_test.go."}, nil)
	next := leaf("Load the config file", first.Key)
	for _, title := range []string{"Validate the config", "Document the config", "Add a config flag"} {
		leaf(title)
	}
	mustToolJSON(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "TOML or YAML?",
		"context": "The loader needs one format.", "options": []string{"TOML", "YAML"}}, nil)

	// reply is the size of everything the call puts in the agent's context. want proves the
	// fixture really is in the reply, so an empty reply cannot pass the budget.
	reply := func(tool string, args map[string]any, want ...string) int {
		t.Helper()
		_, ctr := callTool(t, srv, 1, tool, args)
		if ctr.IsError {
			t.Fatalf("%s failed: %+v", tool, ctr)
		}
		var text strings.Builder
		for _, c := range ctr.Content {
			text.WriteString(c.Text)
		}
		for _, w := range want {
			if !strings.Contains(text.String(), w) {
				t.Fatalf("%s reply lacks %q: %s", tool, w, text.String())
			}
		}
		return text.Len()
	}
	check("ptm_next reply", reply("ptm_next", map[string]any{"project": "FB"},
		"Testing conventions", "TOML or YAML?", "Load the config file"), 2400)
	check("ptm_start reply", reply("ptm_start", map[string]any{"project": "FB", "task": next.Key},
		"Tests use temp databases", "Added the schema"), 3000)

	worker := workerFor(t, srv, next.Key, "budget-agent")
	check("worker instructions", len(workerInstructions), 150)
	check("worker tools/list", len(result(worker, "tools/list")), 800)

	// Fresh server with built-in global notes seeded: ptm_next carries the craft note once,
	// and ptm_start collapses it to a title via SeenNotes instead of repeating its body.
	seeded := NewServer(newTestStore(t), Options{ActorRole: model.OwnerAgent, ActorName: "budget-agent"})
	if err := seeded.store.EnsureBuiltinNotes(t.Context()); err != nil {
		t.Fatal(err)
	}
	mustToolJSON(t, seeded, "ptm_project_create", map[string]any{"key": "GB", "name": "Global Budget"}, nil)
	mustToolJSON(t, seeded, "ptm_team", map[string]any{"project": "GB", "action": "join", "name": "budget-agent"}, nil)
	var gtask writeReply
	mustToolJSON(t, seeded, "ptm_add", map[string]any{"project": "GB", "title": "Seeded task", "description": desc,
		"acceptance_criteria": "make test passes", "file_refs": []string{"internal/config/load.go"}}, &gtask)
	seededReply := func(tool string, args map[string]any, want []string, omit []string) int {
		t.Helper()
		_, ctr := callTool(t, seeded, 1, tool, args)
		if ctr.IsError {
			t.Fatalf("%s failed: %+v", tool, ctr)
		}
		var text strings.Builder
		for _, c := range ctr.Content {
			text.WriteString(c.Text)
		}
		for _, w := range want {
			if !strings.Contains(text.String(), w) {
				t.Fatalf("%s reply lacks %q: %s", tool, w, text.String())
			}
		}
		for _, o := range omit {
			if strings.Contains(text.String(), o) {
				t.Fatalf("%s reply should omit %q: %s", tool, o, text.String())
			}
		}
		return text.Len()
	}
	check("ptm_next (seeded)", seededReply("ptm_next", map[string]any{"project": "GB", "agent": "budget-agent"},
		[]string{"engineering-craft", "Durable design over quick hacks"}, []string{"Worker Craft Standard", "Review Craft Rubric"}), 3800)
	check("ptm_start (seeded)", seededReply("ptm_start", map[string]any{"project": "GB", "task": gtask.Key, "agent": "budget-agent"},
		[]string{"Engineering Craft", "shown earlier this session"}, []string{"Durable design over quick hacks", "Worker Craft Standard", "Review Craft Rubric"}), 1900)
}
