package store

import (
	"testing"

	"ptm/internal/model"
)

func TestGetProjectGraphIncludesCrossProjectEndpoints(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "EXT", Name: "External"}); err != nil {
		t.Fatal(err)
	}
	parent := add(t, s, ctx, CreateTaskInput{Title: "Parent", Kind: model.KindEpic})
	child := add(t, s, ctx, CreateTaskInput{Title: "Child", ParentRef: parent.Key})
	extDep := add(t, s, ctx, CreateTaskInput{ProjectKey: "EXT", Title: "External prerequisite"})
	extRef := add(t, s, ctx, CreateTaskInput{ProjectKey: "EXT", Title: "External related"})

	if _, _, err := s.AddDependency(ctx, "RV", child.Key, extDep.Key, agent, ""); err != nil {
		t.Fatalf("AddDependency: %v", err)
	}
	if _, _, _, err := s.AddReference(ctx, "RV", child.Key, extRef.Key, model.RelRelated, "see also", agent, ""); err != nil {
		t.Fatalf("AddReference: %v", err)
	}

	g, err := s.GetProjectGraph(ctx, "RV")
	if err != nil {
		t.Fatal(err)
	}
	nodes := map[string]model.GraphNode{}
	for _, n := range g.Nodes {
		nodes[n.Key] = n
	}
	for _, k := range []string{parent.Key, child.Key} {
		n, ok := nodes[k]
		if !ok || n.External || n.ProjectKey != "RV" {
			t.Errorf("local node %s = %+v (present %v), want local RV node", k, n, ok)
		}
	}
	for _, k := range []string{extDep.Key, extRef.Key} {
		n, ok := nodes[k]
		if !ok || !n.External || n.ProjectKey != "EXT" {
			t.Errorf("external node %s = %+v (present %v), want External EXT node", k, n, ok)
		}
		if n.Effective == "" {
			t.Errorf("external node %s has no effective state", k)
		}
	}
	if len(g.Nodes) != 4 {
		t.Errorf("got %d nodes, want 4", len(g.Nodes))
	}

	want := map[model.GraphEdge]bool{
		{From: parent.Key, To: child.Key, Type: "parent"}:                               false,
		{From: extDep.Key, To: child.Key, Type: "depends_on"}:                           false,
		{From: child.Key, To: extRef.Key, Type: "reference", Note: "related: see also"}: false,
	}
	for _, e := range g.Edges {
		if _, ok := want[e]; ok {
			want[e] = true
		}
		if _, ok := nodes[e.From]; !ok {
			t.Errorf("edge %+v has no From node", e)
		}
		if _, ok := nodes[e.To]; !ok {
			t.Errorf("edge %+v has no To node", e)
		}
	}
	for e, seen := range want {
		if !seen {
			t.Errorf("missing edge %+v (got %+v)", e, g.Edges)
		}
	}
}
