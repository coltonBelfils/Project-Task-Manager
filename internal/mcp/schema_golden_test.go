package mcp

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ptm/internal/model"
)

var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/tools.golden.json")

// TestToolSchemasGolden pins every tool's name, description, schema and annotations, the
// listed core tools and the hidden aliases alike. Refactors of how tools are registered
// must not change what clients see; an intended change regenerates the file with
// go test ./internal/mcp -run TestToolSchemasGolden -update-golden.
func TestToolSchemasGolden(t *testing.T) {
	srv := NewServer(newTestStore(t), hostedOptions("golden"))
	got, err := json.MarshalIndent(slices.Concat(srv.listedTools(), srv.catalog.hidden), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "tools.golden.json")
	if *updateGolden {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (generate it with -update-golden)", err)
	}
	if string(got) != string(want) {
		t.Fatalf("tool schemas changed; if intended, rerun with -update-golden and review the diff of %s", path)
	}
}

// Calls to hidden aliases are logged (with the core tool that replaced them), so unused
// aliases can be retired on evidence; core tools are not.
func TestHiddenAliasCallsAreLogged(t *testing.T) {
	var logged []string
	srv := NewServer(newTestStore(t), Options{ActorRole: model.OwnerAgent, ActorName: "aliaser",
		Logf: func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }})
	if _, isErr := fbCall(t, srv, "ptm_status", map[string]any{"all_projects": true}); isErr {
		t.Fatal("ptm_status failed")
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "hidden tool ptm_status") || !strings.Contains(logged[0], "ptm_next") {
		t.Fatalf("logged %q", logged)
	}
	if _, isErr := fbCall(t, srv, "ptm_next", map[string]any{"all_projects": true}); isErr {
		t.Fatal("ptm_next failed")
	}
	if len(logged) != 1 {
		t.Fatalf("a core tool call was logged: %q", logged)
	}
}
