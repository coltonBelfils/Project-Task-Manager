package api

import (
	"strings"
	"testing"
)

// The web Notes page works as the user: it lists, adds, edits and archives notes, and its edits
// to pinned notes raise no review task for the user.
func TestNotesAPI(t *testing.T) {
	_, ts := webServer(t, nil)
	call := func(method, path string, body map[string]any, want int) map[string]any {
		t.Helper()
		var in any
		if body != nil {
			in = body
		}
		resp, out := doJSON(t, ts.Client(), method, ts.URL+"/api/v1"+path, in)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: want %d, got %d %v", method, path, want, resp.StatusCode, out)
		}
		return out
	}
	list := func(query string) []any {
		t.Helper()
		return call("GET", "/projects/NT/notes"+query, nil, 200)["data"].([]any)
	}
	call("POST", "/projects", map[string]any{"key": "NT", "name": "Notes"}, 201)
	call("POST", "/projects", map[string]any{"key": "OTH", "name": "Other"}, 201)
	if got := list(""); len(got) != 0 {
		t.Fatalf("want no notes, got %v", got)
	}

	n := call("POST", "/projects/NT/notes", map[string]any{"title": "Release", "summary": "How to ship", "body": "make install",
		"tags": []string{"Ops"}, "file_refs": []string{"Makefile"}, "pinned": true}, 201)["data"].(map[string]any)
	if n["author_role"] != "user" || n["pinned"] != true || n["tags"].([]any)[0] != "ops" {
		t.Fatalf("unexpected note: %v", n)
	}
	// A partial edit leaves the other fields alone.
	up := call("PATCH", "/projects/NT/notes/1", map[string]any{"body": "make deploy", "expected_updated_at": n["updated_at"]}, 200)["data"].(map[string]any)
	if up["body"] != "make deploy" || up["summary"] != "How to ship" || up["pinned"] != true {
		t.Fatalf("partial edit: %v", up)
	}
	call("PATCH", "/projects/OTH/notes/1", map[string]any{"body": "x"}, 404)
	call("POST", "/projects/NT/notes/1/archive", map[string]any{"expected_updated_at": up["updated_at"]}, 200)
	if live, all := list(""), list("?archived=1"); len(live) != 0 || len(all) != 1 {
		t.Fatalf("after archive: %d live, %d in all", len(live), len(all))
	}
	for _, task := range call("GET", "/projects/NT/tasks", nil, 200)["data"].([]any) {
		if title := task.(map[string]any)["title"].(string); strings.Contains(title, "Review agent change") {
			t.Errorf("the user's own edit asked for review: %s", title)
		}
	}

	call("PATCH", "/projects/NT", map[string]any{"archived": true}, 200)
	call("POST", "/projects/NT/notes", map[string]any{"title": "Late"}, 422)
}
