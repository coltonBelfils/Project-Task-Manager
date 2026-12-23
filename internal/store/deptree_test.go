package store

import (
	"fmt"
	"testing"

	"ptm/internal/model"
)

// PTM-896: a prerequisite reached over many paths is expanded once.
func TestDependencyTreeExpandsEachTaskOnce(t *testing.T) {
	s, ctx := setupProject(t)
	var prev []string
	var last model.Task
	for l := range 20 {
		var layer []string
		for i := range 3 {
			last = add(t, s, ctx, CreateTaskInput{Title: fmt.Sprintf("t%d.%d", l, i), DependsOn: prev})
			layer = append(layer, last.Key)
		}
		prev = layer
	}
	for _, dir := range []string{"up", "down"} {
		start := last.Key
		if dir == "down" {
			start = "RV-1"
		}
		root, err := s.GetDependencyTree(ctx, "", start, dir)
		if err != nil {
			t.Fatal(err)
		}
		full, repeated := map[string]int{}, 0
		var walk func(n *model.DepTreeNode)
		walk = func(n *model.DepTreeNode) {
			if n.Repeated {
				repeated++
				if len(n.Children) != 0 {
					t.Errorf("%s: repeated node %s has children", dir, n.Key)
				}
			} else {
				full[n.Key]++
			}
			for _, c := range n.Children {
				walk(c)
			}
		}
		walk(root)
		if len(full) != 58 || repeated != 18*6 {
			t.Errorf("%s: %d tasks and %d repeats, want 58 and 108", dir, len(full), repeated)
		}
		for k, n := range full {
			if n != 1 {
				t.Errorf("%s: %s is expanded %d times", dir, k, n)
			}
		}
	}
}

// A very wide graph is cut, and each node says how many of its children are left out.
func TestDependencyTreeIsCapped(t *testing.T) {
	g := &graphSnapshot{byID: map[int64]lightTask{}, dependentsOf: map[int64][]int64{}}
	for id := int64(1); id <= 20; id++ {
		g.byID[id] = lightTask{id: id, key: fmt.Sprintf("RV-%d", id)}
		if id > 1 {
			g.dependentsOf[1] = append(g.dependentsOf[1], id)
		}
	}
	g.byID[21] = lightTask{id: 21, key: "RV-21"}
	g.dependentsOf[2] = []int64{21}
	root := g.depTree(1, g.dependentsOf, 10)
	if len(root.Children) != 9 || root.Omitted != 10 || root.Children[0].Omitted != 1 {
		t.Fatalf("%d children, %d omitted, first child omits %d", len(root.Children), root.Omitted, root.Children[0].Omitted)
	}
}

// A task is shown in full where it is nearest to the one asked about.
func TestDependencyTreeExpandsATaskNearTheRoot(t *testing.T) {
	s, ctx := setupProject(t)
	base := add(t, s, ctx, CreateTaskInput{Title: "base"})
	shared := add(t, s, ctx, CreateTaskInput{Title: "shared", DependsOn: []string{base.Key}})
	mid := add(t, s, ctx, CreateTaskInput{Title: "mid", DependsOn: []string{shared.Key}})
	first := add(t, s, ctx, CreateTaskInput{Title: "first", DependsOn: []string{mid.Key}})
	last := add(t, s, ctx, CreateTaskInput{Title: "last", DependsOn: []string{shared.Key}})
	for _, order := range [][]string{{first.Key, last.Key}, {last.Key, first.Key}} {
		top := add(t, s, ctx, CreateTaskInput{Title: "top", DependsOn: order})
		root, err := s.GetDependencyTree(ctx, "", top.Key, "up")
		if err != nil || len(root.Children) != 2 {
			t.Fatalf("%+v %v", root, err)
		}
		for _, c := range root.Children {
			at := c.Children[0]
			if c.Key == first.Key {
				at = at.Children[0]
			}
			if at.Key != shared.Key || at.Repeated != (c.Key == first.Key) {
				t.Errorf("order %v, under %s: %+v", order, c.Key, at)
			}
		}
	}
}
