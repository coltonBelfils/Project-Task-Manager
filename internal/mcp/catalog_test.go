package mcp

import (
	"encoding/json"
	"slices"
	"testing"
)

// An HTTP host makes a server per request, so servers share the tool definitions instead of
// building them, and what one server's options leave out must not show in another.
func TestServersShareOneCatalog(t *testing.T) {
	st := newTestStore(t)
	hosted, stdio := NewServer(st, hostedOptions("a")), NewServer(st, Options{})
	if hosted.catalog != stdio.catalog {
		t.Error("two servers built two catalogs")
	}
	if worker := NewServer(st, Options{WorkerTask: "A-1"}); worker.catalog == stdio.catalog {
		t.Error("a worker server offers the full catalog")
	}
	encode := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	defs, long := encode(hosted.AllTools()), encode(hosted.listedTools())
	short := encode(stdio.listedTools())
	if long == short {
		t.Error("a server without accounts or feedback lists what a hosted one lists")
	}
	if encode(hosted.listedTools()) != long || encode(NewServer(st, Options{}).listedTools()) != short {
		t.Error("a server's listing changed after another server listed its tools")
	}
	if encode(hosted.AllTools()) != defs {
		t.Error("listing tools changed the shared definitions")
	}
}

func TestEveryAliasNamesACoreTool(t *testing.T) {
	c := fullCatalog()
	if len(c.core) != len(coreTools) || len(c.tools) != len(c.core)+len(c.hidden) {
		t.Fatalf("%d core tools and %d aliases, but %d names", len(c.core), len(c.hidden), len(c.tools))
	}
	for _, a := range c.hidden {
		if repl := c.coreName(a.Name); !slices.Contains(coreTools, repl) {
			t.Errorf("%s is replaced by %q, which is not a core tool", a.Name, repl)
		}
	}
}

func BenchmarkNewServer(b *testing.B) {
	st := newTestStore(b)
	b.ReportAllocs()
	for b.Loop() {
		NewServer(st, hostedOptions("x"))
	}
}
