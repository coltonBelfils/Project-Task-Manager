package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
)

// toolHandler runs a call on the server that received it.
type toolHandler func(s *Server, ctx context.Context, rawArgs json.RawMessage) (any, error)

type toolEntry struct {
	def     Tool
	handler toolHandler
	// replacedBy is set on a hidden alias: the core tool to use instead.
	replacedBy string
}

// toolCatalog holds the definition and handler of every tool. Building the schemas is the
// expensive part of a server and an HTTP host makes a server per request, so the catalogs are
// built once and shared. Nothing may change one after that.
type toolCatalog struct {
	tools map[string]toolEntry
	// core are the tools of tools/list in full, in display order; hidden are the aliases, which
	// stay callable.
	core, hidden []Tool
	// lists caches what tools/list shows, by listing.
	lists sync.Map
}

// coreTools is the listed MCP surface, in display order.
var coreTools = []string{
	"ptm_next", "ptm_show", "ptm_find", "ptm_add", "ptm_ask", "ptm_start", "ptm_done",
	"ptm_update", "ptm_resolve", "ptm_note", "ptm_delete", "ptm_project", "ptm_audit", "ptm_guide",
	"ptm_team", "ptm_dispatch", "ptm_feedback",
}

// fullCatalog is what an agent's server offers.
var fullCatalog = sync.OnceValue(func() *toolCatalog {
	c := &toolCatalog{tools: map[string]toolEntry{}}
	c.addCoreReadTools()
	c.addCoreWriteTools()
	c.addTeamTool()
	c.addDispatchTool()
	c.addFeedbackTool()
	for _, t := range c.core {
		t.InputSchema["properties"].(map[string]any)["agent"] = strProp("Your team agent name, if any.")
	}
	slices.SortFunc(c.core, func(a, b Tool) int { return slices.Index(coreTools, a.Name) - slices.Index(coreTools, b.Name) })
	for _, a := range legacyAliases() {
		c.tools[a.def.Name] = a
		c.hidden = append(c.hidden, a.def)
	}
	return c
})

// workerCatalog is what a worker connection offers (worker.go).
var workerCatalog = sync.OnceValue(func() *toolCatalog {
	c := &toolCatalog{tools: map[string]toolEntry{}}
	c.addWorkerTools()
	return c
})

func (c *toolCatalog) add(def Tool, handler toolHandler) {
	c.core = append(c.core, def)
	c.tools[def.Name] = toolEntry{def: def, handler: handler}
}

// coreName is the core tool a call to name amounts to: name itself, or what replaced it.
func (c *toolCatalog) coreName(name string) string {
	if repl := c.tools[name].replacedBy; repl != "" {
		return repl
	}
	return name
}

// decoded makes a handler of a method that takes typed arguments.
func decoded[In, Out any](fn func(*Server, context.Context, In) (Out, error)) toolHandler {
	return func(s *Server, ctx context.Context, raw json.RawMessage) (any, error) {
		var in In
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		return fn(s, ctx, in)
	}
}
