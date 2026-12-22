package model

import (
	"reflect"
	"testing"
)

func TestResolveBranchChain(t *testing.T) {
	two := []Task{{Key: "PTM-2", CreatedAt: "b"}, {Key: "PTM-1", CreatedAt: "a"}} // nearest first
	full := []BranchAncestor{{"PTM-2", "ptm-2", "b"}, {"PTM-1", "ptm-1", "a"}}
	cases := []struct {
		name     string
		parents  []Task
		explicit string
		want     BranchChain
	}{
		{"top level, no parent", nil, "", BranchChain{}},
		{"top level, explicit", nil, "release/v1", BranchChain{ParentBranch: "release/v1"}},
		{"child, default", two, "", BranchChain{ParentBranch: "ptm-2", Ancestors: full}},
		{"child, explicit nearest", two, "ptm-2", BranchChain{ParentBranch: "ptm-2", Ancestors: full}},
		{"child, explicit outer ancestor", two, "ptm-1", BranchChain{ParentBranch: "ptm-1", Ancestors: full[1:]}},
		{"child, explicit base", two, "develop", BranchChain{ParentBranch: "ptm-2", Ancestors: full, BaseBranch: "develop"}},
	}
	for _, c := range cases {
		if got := ResolveBranchChain(BranchAncestors(c.parents), c.explicit); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
	if TaskBranchName("PTM-271") != "ptm-271" {
		t.Fatalf("TaskBranchName = %q", TaskBranchName("PTM-271"))
	}
}
