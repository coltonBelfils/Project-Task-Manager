package mcp

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// PTM-978: ptm_find took every filter in every mode and dropped the ones the mode did not use,
// so the caller believed in a filter that was not applied.
func TestFindFiltersInEveryMode(t *testing.T) {
	srv, _ := feedbackServer(t)
	add := func(args map[string]any) string {
		args["title"] = "Widget " + fmt.Sprint(args["title"])
		return addTask(t, srv, args).Key
	}
	prereq := add(map[string]any{"title": "plain"})
	epic := add(map[string]any{"title": "epic"})
	child := add(map[string]any{"title": "child", "parent": epic})
	blocked := add(map[string]any{"title": "blocked", "depends_on": []string{prereq}})
	chore := add(map[string]any{"title": "chore", "kind": "chore"})
	urgent := add(map[string]any{"title": "urgent", "priority": 0})
	hard := add(map[string]any{"title": "hard", "difficulty": "hard"})
	tagged := add(map[string]any{"title": "tagged", "tags": []string{"red"}})
	users := add(map[string]any{"title": "for the user", "owner_role": "user"})
	started := add(map[string]any{"title": "started"})
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": started, "brief": true}, nil)

	all := []string{prereq, epic, child, blocked, chore, urgent, hard, tagged, users, started}
	ready := []string{prereq, child, chore, urgent, hard, tagged, users}
	without := func(from []string, drop ...string) []string {
		return slices.DeleteFunc(slices.Clone(from), func(k string) bool { return slices.Contains(drop, k) })
	}
	for _, c := range []struct {
		filter      string
		value       any
		query, list []string
		ready       []string // nil: refused
	}{
		{"status", "in_progress", []string{started}, []string{started}, nil},
		{"status", "todo", without(all, started), without(all, started), ready},
		{"owner_role", "user", []string{users}, []string{users}, []string{users}},
		{"kind", "chore", []string{chore}, []string{chore}, []string{chore}},
		{"priority", 0, []string{urgent}, []string{urgent}, []string{urgent}},
		{"difficulty", "hard", []string{hard}, []string{hard}, []string{hard}},
		{"tag", "red", []string{tagged}, []string{tagged}, []string{tagged}},
		{"parent", epic, []string{child}, []string{child}, []string{child}},
		{"leaves_only", true, without(all, epic), without(all, epic), ready},
		{"top_level", true, without(all, child), without(all, child), without(ready, child)},
		{"blocked_only", true, []string{blocked}, []string{blocked}, nil},
	} {
		find := func(mode string, extra map[string]any, want []string) {
			t.Helper()
			args := map[string]any{"project": "FB", c.filter: c.value}
			for k, v := range extra {
				args[k] = v
			}
			if want == nil {
				if out, isErr := fbCall(t, srv, "ptm_find", args); !isErr || !strings.Contains(out, c.filter) {
					t.Errorf("%s with %s %v should be refused by name: %s", mode, c.filter, c.value, out)
				}
				return
			}
			var page compactPage
			mustToolJSON(t, srv, "ptm_find", args, &page)
			var got []string
			for _, task := range page.Tasks {
				got = append(got, task.Key)
			}
			slices.Sort(got)
			want = slices.Sorted(slices.Values(want))
			if !slices.Equal(got, want) || page.Total != len(want) || page.Truncated {
				t.Errorf("%s with %s %v = %v (total %d), want %v", mode, c.filter, c.value, got, page.Total, want)
			}
		}
		find("list", nil, c.list)
		find("query", map[string]any{"query": "widget"}, c.query)
		find("ready", map[string]any{"ready": true}, c.ready)
	}

	// The total counts what is left after filtering, not the page or the unfiltered matches.
	var page compactPage
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB", "query": "widget", "status": "todo", "limit": 2}, &page)
	if page.Total != 9 || page.Returned != 2 || !page.Truncated {
		t.Errorf("filtered page = %+v", page)
	}
}

func TestFindRefusesParametersItsModeCannotUse(t *testing.T) {
	srv, _ := feedbackServer(t)
	task := addTask(t, srv, map[string]any{"title": "Widget"}).Key
	values := map[string]any{
		"match": "prefix", "parent": task, "status": "todo", "owner_role": "agent", "kind": "task", "priority": 0,
		"difficulty": "hard", "tag": "red", "leaves_only": true, "top_level": true, "blocked_only": true,
		"include_rolled_up": true, "max_depth": 0, "limit": 5, "offset": 1, "fields": []string{"title"},
		"compact": false, "all_projects": true,
	}
	modes := []struct {
		name   string
		args   map[string]any
		unused []string
	}{
		{"list", nil, []string{"match", "max_depth"}},
		{"query", map[string]any{"query": "widget"}, []string{"max_depth"}},
		{"ready", map[string]any{"ready": true}, []string{"match", "max_depth", "blocked_only", "include_rolled_up"}},
		{"stale", map[string]any{"stale": true}, []string{"match", "parent", "status", "owner_role", "kind", "priority", "difficulty", "tag",
			"leaves_only", "top_level", "blocked_only", "include_rolled_up", "max_depth", "limit", "offset", "fields"}},
		{"tree", map[string]any{"view": "tree"}, []string{"match", "owner_role", "kind", "priority", "difficulty", "tag",
			"leaves_only", "top_level", "blocked_only", "limit", "offset", "fields", "all_projects"}},
	}
	for _, m := range modes {
		for param, v := range values {
			args := map[string]any{"project": "FB", param: v}
			for k, v := range m.args {
				args[k] = v
			}
			out, isErr := fbCall(t, srv, "ptm_find", args)
			if want := slices.Contains(m.unused, param); isErr != want || want && !strings.Contains(out, param) {
				t.Errorf("%s with %s: refused %v, want %v: %s", m.name, param, isErr, want, out)
			}
		}
		// Some clients send every parameter; an empty one asks for nothing.
		args := map[string]any{"project": "FB", "tag": "", "leaves_only": false, "offset": 0, "fields": []string{}}
		for k, v := range m.args {
			args[k] = v
		}
		if out, isErr := fbCall(t, srv, "ptm_find", args); isErr {
			t.Errorf("%s refused empty parameters: %s", m.name, out)
		}
	}
}
